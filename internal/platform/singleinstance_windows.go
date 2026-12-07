package platform

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/beheoxinh/hsx2mail/internal/logging"
	"golang.org/x/sys/windows"
)

// windowsSingleInstanceLock uses a kernel named mutex (Local\Hsx2Mail-SingleInstance)
// for atomic single-instance exclusion, paired with a token-authenticated localhost
// TCP listener whose address and token are persisted in %APPDATA%\Hsx2Mail\instance.lock.
const (
	winLockRetryAttempts = 12
	winLockRetryDelay    = 150 * time.Millisecond
	winMaxPendingCmds    = 16
	winMutexName         = `Local\Hsx2Mail-SingleInstance`
)

type windowsSingleInstanceLock struct {
	mutexHandle windows.Handle
	listener    net.Listener
	lockFile    string
	token       string
	onShow      func(data string)
	pendingCmds []string
	mu          sync.Mutex
	done        chan struct{}
	unlockOnce  sync.Once
}

// NewSingleInstanceLock creates a new single-instance lock.
func NewSingleInstanceLock() SingleInstanceLock {
	return &windowsSingleInstanceLock{
		done: make(chan struct{}),
	}
}

// TryLock attempts to acquire the single-instance lock.
// activateMsg is the command to send to an existing instance (e.g. "show" or "mailto:...").
// Always fails closed on lock acquisition errors.
func (l *windowsSingleInstanceLock) TryLock(activateMsg string) (bool, error) {
	log := logging.WithComponent("singleinstance")

	lockFile, err := l.buildLockFilePath()
	if err != nil {
		return false, fmt.Errorf("failed to build lock file path: %w", err)
	}
	l.lockFile = lockFile

	mutexNamePtr, err := windows.UTF16PtrFromString(winMutexName)
	if err != nil {
		return false, fmt.Errorf("invalid mutex name: %w", err)
	}

	handle, createErr := windows.CreateMutex(nil, false, mutexNamePtr)
	if handle == 0 {
		return false, fmt.Errorf("CreateMutex failed: %w", createErr)
	}

	if errors.Is(createErr, windows.ERROR_ALREADY_EXISTS) {
		_ = windows.CloseHandle(handle)
		if actErr := l.activateExisting(lockFile, activateMsg); actErr != nil {
			return false, fmt.Errorf("another instance of Hsx2Mail is already running (%w)", actErr)
		}
		log.Info().Str("command", activateMsg).Msg("Activated existing instance")
		return false, nil
	}

	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		_ = windows.CloseHandle(handle)
		return false, fmt.Errorf("failed to generate instance token: %w", err)
	}
	l.token = hex.EncodeToString(tokenBytes)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = windows.CloseHandle(handle)
		return false, fmt.Errorf("failed to listen for single-instance detection: %w", err)
	}

	addr := listener.Addr().String()
	payload := fmt.Sprintf("%s %s\n", addr, l.token)
	if err := os.WriteFile(lockFile, []byte(payload), 0600); err != nil {
		_ = listener.Close()
		_ = windows.CloseHandle(handle)
		return false, fmt.Errorf("failed to write lock file: %w", err)
	}

	l.mutexHandle = handle
	l.listener = listener
	go l.acceptLoop()
	log.Info().Str("addr", addr).Msg("Single-instance lock acquired")
	return true, nil
}

func (l *windowsSingleInstanceLock) activateExisting(lockFile, activateMsg string) error {
	var lastErr error
	for attempt := 0; attempt < winLockRetryAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(winLockRetryDelay):
			case <-l.done:
				return fmt.Errorf("cancelled")
			}
		}

		data, err := os.ReadFile(lockFile)
		if err != nil {
			lastErr = err
			continue
		}
		fields := strings.Fields(strings.TrimSpace(string(data)))
		if len(fields) == 0 {
			lastErr = fmt.Errorf("empty lock file")
			continue
		}
		addr := fields[0]
		token := ""
		if len(fields) >= 2 {
			token = fields[1]
		}

		conn, dialErr := net.DialTimeout("tcp", addr, 2*time.Second)
		if dialErr == nil {
			_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			msg := activateMsg + "\n"
			if token != "" {
				msg = token + " " + activateMsg + "\n"
			}
			_, writeErr := conn.Write([]byte(msg))
			_ = conn.Close()
			if writeErr != nil {
				lastErr = writeErr
				continue
			}
			return nil
		}
		lastErr = dialErr
	}
	return fmt.Errorf("could not reach running instance: %w", lastErr)
}

// SetOnShow sets the callback invoked when a second instance sends a command.
func (l *windowsSingleInstanceLock) SetOnShow(fn func(data string)) {
	l.mu.Lock()
	l.onShow = fn
	pending := l.pendingCmds
	l.pendingCmds = nil
	l.mu.Unlock()

	if fn != nil && len(pending) > 0 {
		go func() {
			for _, cmd := range pending {
				fn(cmd)
			}
		}()
	}
}

// Unlock releases the lock and cleans up resources.
func (l *windowsSingleInstanceLock) Unlock() {
	l.unlockOnce.Do(func() {
		close(l.done)
		if l.listener != nil {
			_ = l.listener.Close()
		}
		if l.lockFile != "" {
			_ = os.Remove(l.lockFile)
		}
		if l.mutexHandle != 0 {
			_ = windows.CloseHandle(l.mutexHandle)
			l.mutexHandle = 0
		}
	})
}

// acceptLoop handles incoming connections from second instances.
func (l *windowsSingleInstanceLock) acceptLoop() {
	log := logging.WithComponent("singleinstance")

	for {
		conn, err := l.listener.Accept()
		if err != nil {
			select {
			case <-l.done:
				return
			default:
				log.Debug().Err(err).Msg("Accept error")
				return
			}
		}

		// Only accept connections from localhost
		remoteAddr := conn.RemoteAddr().String()
		host, _, _ := net.SplitHostPort(remoteAddr)
		if host != "127.0.0.1" && host != "::1" {
			_ = conn.Close()
			continue
		}

		go l.handleConnection(conn)
	}
}

// handleConnection reads the token-authenticated command from a second instance.
func (l *windowsSingleInstanceLock) handleConnection(conn net.Conn) {
	defer conn.Close()
	log := logging.WithComponent("singleinstance")

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	scanner := bufio.NewScanner(conn)
	// Limit scanner buffer to 2KB — no legitimate command exceeds this
	scanner.Buffer(make([]byte, 2048), 2048)
	if !scanner.Scan() {
		return
	}

	line := scanner.Text()
	token, cmd, ok := strings.Cut(line, " ")
	if !ok || token != l.token {
		log.Warn().Msg("Rejected unauthenticated single-instance command")
		return
	}

	// Command allowlist: only accept "show" or "mailto:..." — reject everything else
	if cmd != "show" && !strings.HasPrefix(cmd, "mailto:") {
		log.Warn().Str("cmd", cmd).Msg("Rejected unknown command from second instance")
		return
	}

	l.mu.Lock()
	fn := l.onShow
	if fn == nil {
		if len(l.pendingCmds) < winMaxPendingCmds {
			l.pendingCmds = append(l.pendingCmds, cmd)
		}
		l.mu.Unlock()
		log.Info().Str("command", cmd).Msg("Queued activation command during startup")
		return
	}
	l.mu.Unlock()

	log.Info().Str("command", cmd).Msg("Command received from second instance")
	fn(cmd)
}

// buildLockFilePath returns the path for the instance lock file.
func (l *windowsSingleInstanceLock) buildLockFilePath() (string, error) {
	appData := os.Getenv("APPDATA")
	if appData == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("failed to get home directory: %w", err)
		}
		appData = filepath.Join(home, "AppData", "Roaming")
	}

	lockDir := filepath.Join(appData, "Hsx2Mail")
	if err := os.MkdirAll(lockDir, 0700); err != nil {
		return "", fmt.Errorf("failed to create lock directory: %w", err)
	}

	return filepath.Join(lockDir, "instance.lock"), nil
}
