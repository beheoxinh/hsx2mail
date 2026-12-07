//go:build linux

package platform

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/beheoxinh/hsx2mail/internal/logging"
	"github.com/godbus/dbus/v5"
)

const (
	login1Dest       = "org.freedesktop.login1"
	login1Path       = "/org/freedesktop/login1"
	login1Iface      = "org.freedesktop.login1.Manager"
	screenSaverDest  = "org.gnome.ScreenSaver"
	screenSaverPath  = "/org/gnome/ScreenSaver"
	screenSaverIface = "org.gnome.ScreenSaver"
)

// linuxSessionLockMonitor tracks the session lock state over D-Bus.
//
// Preferred source is systemd-logind on the system bus (LockSignal / UnlockSignal,
// plus LockedHint), because it is the only one present on KDE and on GNOME sessions
// without the screensaver extension. org.gnome.ScreenSaver ActiveChanged on the
// session bus is subscribed as a fallback.
type linuxSessionLockMonitor struct {
	sysConn  *dbus.Conn
	sessConn *dbus.Conn
	locked   atomic.Bool
	mu       sync.Mutex
	stopped  bool
	stopChan chan struct{}
	stopOnce sync.Once
	signals  chan *dbus.Signal
	listened bool
}

// NewSessionLockMonitor creates a monitor for the running platform.
func NewSessionLockMonitor() SessionLockMonitor {
	return &linuxSessionLockMonitor{
		signals:  make(chan *dbus.Signal, 16),
		stopChan: make(chan struct{}),
	}
}

func (m *linuxSessionLockMonitor) Start(ctx context.Context) error {
	log := logging.WithComponent("session-lock")

	sysConn, sysErr := dbus.ConnectSystemBus()
	sessConn, sessErr := dbus.ConnectSessionBus()
	if sysErr != nil && sessErr != nil {
		return sysErr
	}

	m.mu.Lock()
	m.sysConn = sysConn
	m.sessConn = sessConn
	m.stopChan = make(chan struct{})
	m.stopOnce = sync.Once{}
	m.stopped = false
	stopCh := m.stopChan
	m.mu.Unlock()

	// Seed with the current state so a notification fired while the user
	// locks the screen in the same instant is still suppressed.
	m.locked.Store(m.queryLockedHint(sysConn) || m.queryScreenSaverActive(sessConn))

	var sysMatches []string
	if sysConn != nil {
		loginRule := "type='signal',interface='" + login1Iface + "',member='LockSignal'"
		if call := sysConn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0, loginRule); call.Err != nil {
			log.Warn().Err(call.Err).Msg("Cannot subscribe to logind LockSignal")
		} else {
			sysMatches = append(sysMatches, loginRule)
			loginUnlock := "type='signal',interface='" + login1Iface + "',member='UnlockSignal'"
			if call := sysConn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0, loginUnlock); call.Err != nil {
				log.Warn().Err(call.Err).Msg("Cannot subscribe to logind UnlockSignal")
			} else {
				sysMatches = append(sysMatches, loginUnlock)
			}
			log.Info().Msg("Monitoring session lock via systemd-logind signals")
		}
		sysConn.Signal(m.signals)
	}

	var sessMatches []string
	if sessConn != nil {
		ssRule := "type='signal',interface='" + screenSaverIface + "',member='ActiveChanged'"
		if call := sessConn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0, ssRule); call.Err != nil {
			log.Debug().Err(call.Err).Msg("Cannot subscribe to GNOME ScreenSaver ActiveChanged")
		} else {
			sessMatches = append(sessMatches, ssRule)
		}
		sessConn.Signal(m.signals)
	}

	m.mu.Lock()
	m.listened = true
	m.mu.Unlock()

	go m.listen(ctx, sysConn, sysMatches, sessConn, sessMatches, stopCh)

	log.Info().Bool("locked", m.locked.Load()).Msg("Session lock monitor started")
	return nil
}

// queryLockedHint reads the logind LockedHint property.
func (m *linuxSessionLockMonitor) queryLockedHint(conn *dbus.Conn) bool {
	if conn == nil {
		return false
	}
	v, err := conn.Object(login1Dest, dbus.ObjectPath(login1Path)).GetProperty(login1Iface + ".LockedHint")
	if err != nil {
		return false
	}
	locked, ok := v.Value().(bool)
	return ok && locked
}

func (m *linuxSessionLockMonitor) queryScreenSaverActive(conn *dbus.Conn) bool {
	if conn == nil {
		return false
	}
	v, err := conn.Object(screenSaverDest, dbus.ObjectPath(screenSaverPath)).GetProperty(screenSaverIface + ".Active")
	if err != nil {
		return false
	}
	active, ok := v.Value().(bool)
	return ok && active
}

func (m *linuxSessionLockMonitor) listen(ctx context.Context, sysConn *dbus.Conn, sysMatches []string, sessConn *dbus.Conn, sessMatches []string, stopCh <-chan struct{}) {
	log := logging.WithComponent("session-lock")
	defer func() {
		if sysConn != nil {
			sysConn.RemoveSignal(m.signals)
			for _, rule := range sysMatches {
				_ = sysConn.BusObject().Call("org.freedesktop.DBus.RemoveMatch", 0, rule).Err
			}
		}
		if sessConn != nil {
			sessConn.RemoveSignal(m.signals)
			for _, rule := range sessMatches {
				_ = sessConn.BusObject().Call("org.freedesktop.DBus.RemoveMatch", 0, rule).Err
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-stopCh:
			return
		case sig := <-m.signals:
			if sig == nil {
				continue
			}
			switch sig.Name {
			case login1Iface + ".LockSignal":
				m.setLocked(true)
			case login1Iface + ".UnlockSignal":
				m.setLocked(false)
			case screenSaverIface + ".ActiveChanged":
				// ActiveChanged carries (b, active).
				if len(sig.Body) >= 2 {
					if active, ok := sig.Body[1].(bool); ok {
						m.setLocked(active)
					}
				}
			default:
				continue
			}
			log.Debug().Str("signal", sig.Name).Bool("locked", m.locked.Load()).Msg("Session lock signal")
		}
	}
}

func (m *linuxSessionLockMonitor) setLocked(v bool) {
	m.locked.Store(v)
}

func (m *linuxSessionLockMonitor) Locked() bool { return m.locked.Load() }

func (m *linuxSessionLockMonitor) Stop() error {
	m.mu.Lock()
	if m.stopped || !m.listened {
		m.mu.Unlock()
		return nil
	}
	m.stopped = true
	m.stopOnce.Do(func() { close(m.stopChan) })
	sysConn := m.sysConn
	sessConn := m.sessConn
	m.sysConn = nil
	m.sessConn = nil
	m.mu.Unlock()

	var firstErr error
	if sysConn != nil {
		if err := sysConn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if sessConn != nil {
		if err := sessConn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
