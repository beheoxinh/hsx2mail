package platform

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/beheoxinh/hsx2mail/internal/logging"
	"golang.org/x/sys/unix"
)

// darwinSingleInstanceLock uses a kernel flock(2) lock file paired with a Unix
// socket at ~/Library/Application Support/Hsx2Mail/instance.sock.
const (
	darwinLockRetryAttempts = 12
	darwinLockRetryDelay    = 150 * time.Millisecond
	darwinMaxPendingCmds    = 16
)

type darwinSingleInstanceLock struct {
	listener    net.Listener
	lockFile    *os.File
	lockPath    string
	socketPath  string
	onShow      func(data string)
	pendingCmds []string
	mu          sync.Mutex
	done        chan struct{}
	unlockOnce  sync.Once
}

// NewSingleInstanceLock creates a new single-instance lock.
func NewSingleInstanceLock() SingleInstanceLock {
	return &darwinSingleInstanceLock{
		done: make(chan struct{}),
	}
}

// TryLock attempts to acquire the single-instance lock.
// activateMsg is the command to send to an existing instance (e.g. "show" or "mailto:...").
// Always fails closed on lock acquisition errors.
func (l *darwinSingleInstanceLock) TryLock(activateMsg string) (bool, error) {
	log := logging.WithComponent("singleinstance")

	socketPath, err := l.buildSocketPath()
	if err != nil {
		return false, fmt.Errorf("failed to build socket path: %w", err)
	}
	lockPath := filepath.Join(filepath.Dir(socketPath), "instance.lock")
	l.socketPath = socketPath
	l.lockPath = lockPath

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false, fmt.Errorf("failed to open lock file %s: %w", lockPath, err)
	}

	flockErr := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(flockErr, unix.EWOULDBLOCK) || errors.Is(flockErr, unix.EAGAIN) {
		_ = f.Close()
		if actErr := l.activateExisting(socketPath, activateMsg); actErr != nil {
			return false, fmt.Errorf("another instance of Hsx2Mail is already running (%w)", actErr)
		}
		log.Info().Str("command", activateMsg).Msg("Activated existing instance")
		return false, nil
	}
	if flockErr != nil {
		_ = f.Close()
		return false, fmt.Errorf("flock failed on %s: %w", lockPath, flockErr)
	}

	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = f.WriteString(fmt.Sprintf("pid=%d\n", os.Getpid()))
	_ = f.Sync()

	_ = os.Remove(socketPath)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
		return false, fmt.Errorf("failed to listen on instance socket: %w", err)
	}
	_ = os.Chmod(socketPath, 0600)

	l.lockFile = f
	l.listener = listener
	go l.acceptLoop()
	log.Info().Str("socket", socketPath).Msg("Single-instance lock acquired")
	return true, nil
}

func (l *darwinSingleInstanceLock) activateExisting(socketPath, activateMsg string) error {
	var lastErr error
	for attempt := 0; attempt < darwinLockRetryAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(darwinLockRetryDelay):
			case <-l.done:
				return fmt.Errorf("cancelled")
			}
		}
		conn, dialErr := net.DialTimeout("unix", socketPath, 2*time.Second)
		if dialErr == nil {
			_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_, writeErr := conn.Write([]byte(activateMsg + "\n"))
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
func (l *darwinSingleInstanceLock) SetOnShow(fn func(data string)) {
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
func (l *darwinSingleInstanceLock) Unlock() {
	l.unlockOnce.Do(func() {
		close(l.done)
		if l.listener != nil {
			_ = l.listener.Close()
		}
		if l.socketPath != "" {
			_ = os.Remove(l.socketPath)
		}
		if l.lockFile != nil {
			_ = unix.Flock(int(l.lockFile.Fd()), unix.LOCK_UN)
			_ = l.lockFile.Close()
			l.lockFile = nil
		}
	})
}

// acceptLoop handles incoming connections from second instances.
func (l *darwinSingleInstanceLock) acceptLoop() {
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
		go l.handleConnection(conn)
	}
}

// handleConnection reads the command from a second instance.
func (l *darwinSingleInstanceLock) handleConnection(conn net.Conn) {
	defer conn.Close()
	log := logging.WithComponent("singleinstance")

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	scanner := bufio.NewScanner(conn)
	// Limit scanner buffer to 2KB — no legitimate command exceeds this
	scanner.Buffer(make([]byte, 2048), 2048)
	if !scanner.Scan() {
		return
	}

	cmd := scanner.Text()
	// Command allowlist: only accept "show" or "mailto:..." — reject everything else
	if cmd != "show" && !strings.HasPrefix(cmd, "mailto:") {
		log.Warn().Str("cmd", cmd).Msg("Rejected unknown command from second instance")
		return
	}

	l.mu.Lock()
	fn := l.onShow
	if fn == nil {
		if len(l.pendingCmds) < darwinMaxPendingCmds {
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

// buildSocketPath returns the path for the instance lock socket.
// Uses ~/Library/Application Support/Hsx2Mail/ which is the standard macOS app data location.
func (l *darwinSingleInstanceLock) buildSocketPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}

	socketDir := filepath.Join(home, "Library", "Application Support", "Hsx2Mail")
	if err := os.MkdirAll(socketDir, 0700); err != nil {
		return "", fmt.Errorf("failed to create socket directory: %w", err)
	}

	return filepath.Join(socketDir, "instance.sock"), nil
}
