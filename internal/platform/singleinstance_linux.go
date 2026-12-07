package platform

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beheoxinh/hsx2mail/internal/logging"
	"golang.org/x/sys/unix"
)

// linuxSingleInstanceLock uses a kernel flock(2) lock file paired with a Unix
// domain socket for activation commands ("show" or "mailto:...").
//
// Holding an exclusive flock for the process lifetime eliminates TOCTOU races
// when cleaning up stale sockets and ensures at most one main instance runs
// even across native and Flatpak launches sharing the data directory.
const (
	linuxLockRetryAttempts = 12
	linuxLockRetryDelay    = 150 * time.Millisecond
	maxPendingActivations  = 16
)

type linuxSingleInstanceLock struct {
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
	return &linuxSingleInstanceLock{
		done: make(chan struct{}),
	}
}

func newLinuxSingleInstanceLockWithPaths(lockPath, socketPath string) *linuxSingleInstanceLock {
	return &linuxSingleInstanceLock{
		lockPath:   lockPath,
		socketPath: socketPath,
		done:       make(chan struct{}),
	}
}

// TryLock attempts to acquire the single-instance lock.
// activateMsg is the command to send to an existing instance (e.g. "show" or "mailto:...").
// Always fails closed: returns (false, err) on unexpected lock errors so a second
// instance can never start alongside a live one.
func (l *linuxSingleInstanceLock) TryLock(activateMsg string) (bool, error) {
	log := logging.WithComponent("singleinstance")

	lockPath, socketPath, err := l.resolvePaths()
	if err != nil {
		return false, fmt.Errorf("failed to resolve single-instance paths: %w", err)
	}
	l.lockPath = lockPath
	l.socketPath = socketPath

	lockFile, acquired, err := l.acquireFlock(lockPath)
	if err != nil && isLockUnsupportedErr(err) {
		fallbackLock := filepath.Join(filepath.Dir(socketPath), "instance.lock")
		if fallbackLock != lockPath {
			lockPath = fallbackLock
			l.lockPath = lockPath
			lockFile, acquired, err = l.acquireFlock(lockPath)
		}
	}
	if err != nil {
		return false, err
	}

	if !acquired {
		// Another live process holds the kernel flock. Wait briefly if it is
		// still binding its listener, then send the activation command.
		if actErr := l.activateExisting(lockPath, socketPath, activateMsg); actErr != nil {
			return false, fmt.Errorf("another instance of Hsx2Mail is already running (%w)", actErr)
		}
		log.Info().Str("command", activateMsg).Msg("Activated existing instance")
		return false, nil
	}

	// We own the exclusive kernel flock. Record our socket path, remove any
	// stale socket left behind by a crashed predecessor, and bind the listener.
	if err := writeLockMetadata(lockFile, socketPath); err != nil {
		releaseFlock(lockFile)
		return false, fmt.Errorf("failed to write lock metadata: %w", err)
	}

	_ = os.Remove(socketPath)

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		releaseFlock(lockFile)
		return false, fmt.Errorf("failed to listen on instance socket %s: %w", socketPath, err)
	}
	_ = os.Chmod(socketPath, 0600)

	l.lockFile = lockFile
	l.listener = listener
	go l.acceptLoop()
	log.Info().Str("socket", socketPath).Str("lock", lockPath).Msg("Single-instance lock acquired")
	return true, nil
}

func (l *linuxSingleInstanceLock) acquireFlock(lockPath string) (*os.File, bool, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0700); err != nil {
		return nil, false, fmt.Errorf("failed to create lock directory: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false, fmt.Errorf("failed to open lock file %s: %w", lockPath, err)
	}

	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		return f, true, nil
	}
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		_ = f.Close()
		return nil, false, nil
	}
	_ = f.Close()
	return nil, false, fmt.Errorf("flock failed on %s: %w", lockPath, err)
}

func writeLockMetadata(f *os.File, socketPath string) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Seek(0, 0); err != nil {
		return err
	}
	meta := fmt.Sprintf("pid=%d\nsocket=%s\n", os.Getpid(), socketPath)
	if _, err := f.WriteString(meta); err != nil {
		return err
	}
	return f.Sync()
}

func releaseFlock(f *os.File) {
	if f == nil {
		return
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}

func isLockUnsupportedErr(err error) bool {
	return errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOLCK)
}

func (l *linuxSingleInstanceLock) activateExisting(lockPath, fallbackSocket, activateMsg string) error {
	var lastErr error
	for attempt := 0; attempt < linuxLockRetryAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(linuxLockRetryDelay):
			case <-l.done:
				return fmt.Errorf("cancelled")
			}
		}

		targetSocket := readSocketFromLockFile(lockPath)
		if targetSocket == "" {
			targetSocket = fallbackSocket
		}

		conn, dialErr := net.DialTimeout("unix", targetSocket, 2*time.Second)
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

func readSocketFromLockFile(lockPath string) string {
	data, err := os.ReadFile(lockPath)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "socket=") {
			return strings.TrimSpace(strings.TrimPrefix(line, "socket="))
		}
	}
	return ""
}

// SetOnShow sets the callback invoked when a second instance sends a command.
// Any commands received during early startup before SetOnShow was registered
// are replayed immediately in order.
func (l *linuxSingleInstanceLock) SetOnShow(fn func(data string)) {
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

// Unlock releases the lock and cleans up resources. Safe to call multiple times.
// Intentionally does NOT unlink lockPath: unlinking an flock'd file creates an
// inode race if another process opens a new inode at the same path.
func (l *linuxSingleInstanceLock) Unlock() {
	l.unlockOnce.Do(func() {
		close(l.done)
		if l.listener != nil {
			_ = l.listener.Close()
		}
		if l.socketPath != "" {
			_ = os.Remove(l.socketPath)
		}
		releaseFlock(l.lockFile)
		l.lockFile = nil
	})
}

// acceptLoop handles incoming connections from second instances.
func (l *linuxSingleInstanceLock) acceptLoop() {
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
func (l *linuxSingleInstanceLock) handleConnection(conn net.Conn) {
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
		if len(l.pendingCmds) < maxPendingActivations {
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

func (l *linuxSingleInstanceLock) resolvePaths() (lockPath, socketPath string, err error) {
	if l.lockPath != "" && l.socketPath != "" {
		return l.lockPath, l.socketPath, nil
	}

	socketDir, err := l.buildSocketDir()
	if err != nil {
		return "", "", err
	}
	socketPath = filepath.Join(socketDir, "instance.sock")
	// Unix domain socket paths have a 108-byte sun_path limit on Linux.
	if len(socketPath) > 100 {
		fallbackDir, ferr := ensureOwnedTempSocketDir()
		if ferr != nil {
			return "", "", ferr
		}
		socketPath = filepath.Join(fallbackDir, "instance.sock")
	}

	// Store the flock file in the shared XDG data directory so Flatpak and
	// native builds see the same lock even when /tmp or XDG_RUNTIME_DIR differ.
	paths, perr := GetPaths()
	if perr == nil && paths != nil && paths.Data != "" {
		lockPath = filepath.Join(paths.Data, "instance.lock")
	} else {
		lockPath = filepath.Join(socketDir, "instance.lock")
	}

	return lockPath, socketPath, nil
}

func (l *linuxSingleInstanceLock) buildSocketDir() (string, error) {
	if xdgRuntime := os.Getenv("XDG_RUNTIME_DIR"); xdgRuntime != "" {
		var dir string
		if flatpakID := os.Getenv("FLATPAK_ID"); flatpakID != "" {
			dir = filepath.Join(xdgRuntime, "app", flatpakID)
		} else {
			dir = filepath.Join(xdgRuntime, appName)
		}
		if err := os.MkdirAll(dir, 0700); err == nil {
			return dir, nil
		}
	}
	return ensureOwnedTempSocketDir()
}

func ensureOwnedTempSocketDir() (string, error) {
	uid := os.Getuid()
	socketDir := filepath.Join(os.TempDir(), "hsx2mail-"+strconv.Itoa(uid))

	if info, err := os.Lstat(socketDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("unsafe socket directory %s: not a real directory", socketDir)
		}
		var st unix.Stat_t
		if err := unix.Lstat(socketDir, &st); err != nil {
			return "", fmt.Errorf("failed to stat socket directory %s: %w", socketDir, err)
		}
		if st.Uid != uint32(uid) {
			return "", fmt.Errorf("unsafe socket directory %s: owned by uid %d", socketDir, st.Uid)
		}
		_ = os.Chmod(socketDir, 0700)
		return socketDir, nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("failed to inspect socket directory %s: %w", socketDir, err)
	}

	if err := os.MkdirAll(socketDir, 0700); err != nil {
		return "", fmt.Errorf("failed to create socket directory: %w", err)
	}
	return socketDir, nil
}
