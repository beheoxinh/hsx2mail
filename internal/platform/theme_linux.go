//go:build linux

package platform

import (
	"context"
	"fmt"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/beheoxinh/hsx2mail/internal/logging"
)

const (
	portalDest      = "org.freedesktop.portal.Desktop"
	portalPath      = "/org/freedesktop/portal/desktop"
	settingsIface   = "org.freedesktop.portal.Settings"
	appearanceNS    = "org.freedesktop.appearance"
	colorSchemeKey  = "color-scheme"
)

// LinuxThemeMonitor monitors system theme changes via the XDG Settings Portal
type LinuxThemeMonitor struct {
	mu       sync.RWMutex
	conn     *dbus.Conn
	events   chan SystemTheme
	stopChan chan struct{}
	stopOnce sync.Once
	running  bool
	current  SystemTheme
}

// NewThemeMonitor creates a new theme monitor for Linux
func NewThemeMonitor() ThemeMonitor {
	return &LinuxThemeMonitor{
		events:   make(chan SystemTheme, 10),
		stopChan: make(chan struct{}),
	}
}

// Start begins monitoring for theme changes via the XDG Settings Portal
func (m *LinuxThemeMonitor) Start(ctx context.Context) error {
	log := logging.WithComponent("theme-monitor")

	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return nil
	}

	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		m.mu.Unlock()
		log.Warn().Err(err).Msg("Failed to connect to session D-Bus for theme monitoring")
		return err
	}
	m.conn = conn

	// Read initial color-scheme value from the portal
	theme, err := m.readColorSchemeLocked()
	if err != nil {
		_ = conn.Close()
		m.conn = nil
		m.mu.Unlock()
		log.Warn().Err(err).Msg("Failed to read color-scheme from Settings Portal")
		return err
	}
	m.current = theme
	log.Info().Str("theme", string(theme)).Msg("Initial system theme from Settings Portal")

	// Subscribe to SettingChanged signal for live updates
	matchRule := fmt.Sprintf(
		"type='signal',sender='%s',interface='%s',member='SettingChanged',path='%s'",
		portalDest, settingsIface, portalPath,
	)
	call := conn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0, matchRule)
	if call.Err != nil {
		_ = conn.Close()
		m.conn = nil
		m.mu.Unlock()
		log.Warn().Err(call.Err).Msg("Failed to subscribe to SettingChanged signal")
		return call.Err
	}

	m.stopChan = make(chan struct{})
	m.stopOnce = sync.Once{}
	m.running = true
	stopCh := m.stopChan
	m.mu.Unlock()

	go m.listenForSignals(ctx, conn, matchRule, stopCh)

	log.Info().Msg("Theme monitor started (XDG Settings Portal)")
	return nil
}

// readColorScheme reads the current color-scheme from the Settings Portal
func (m *LinuxThemeMonitor) readColorSchemeLocked() (SystemTheme, error) {
	obj := m.conn.Object(portalDest, dbus.ObjectPath(portalPath))
	call := obj.Call(settingsIface+".Read", 0, appearanceNS, colorSchemeKey)
	if call.Err != nil {
		return SystemThemeNoPreference, call.Err
	}

	var outerVariant dbus.Variant
	if err := call.Store(&outerVariant); err != nil {
		return SystemThemeNoPreference, err
	}

	return parseColorScheme(outerVariant)
}

// parseColorScheme unwraps a D-Bus variant containing the color-scheme value.
// The Read method returns variant(variant(uint32)), while SettingChanged
// signals return variant(uint32). This handles both cases.
func parseColorScheme(v dbus.Variant) (SystemTheme, error) {
	inner := v.Value()

	// Unwrap nested variant if present (from Read method)
	if innerVariant, ok := inner.(dbus.Variant); ok {
		inner = innerVariant.Value()
	}

	val, ok := inner.(uint32)
	if !ok {
		return SystemThemeNoPreference, fmt.Errorf("unexpected color-scheme type: %T", inner)
	}

	// 0 = no preference, 1 = prefer dark, 2 = prefer light
	switch val {
	case 1:
		return SystemThemeDark, nil
	case 2:
		return SystemThemeLight, nil
	default:
		return SystemThemeLight, nil
	}
}

// listenForSignals listens for SettingChanged D-Bus signals
func (m *LinuxThemeMonitor) listenForSignals(ctx context.Context, conn *dbus.Conn, matchRule string, stopCh <-chan struct{}) {
	log := logging.WithComponent("theme-monitor")

	signals := make(chan *dbus.Signal, 10)
	conn.Signal(signals)
	defer func() {
		conn.RemoveSignal(signals)
		_ = conn.BusObject().Call("org.freedesktop.DBus.RemoveMatch", 0, matchRule).Err
	}()

	for {
		select {
		case <-ctx.Done():
			log.Debug().Msg("Context cancelled, stopping theme monitor listener")
			return

		case <-stopCh:
			log.Debug().Msg("Stop requested, stopping theme monitor listener")
			return

		case signal := <-signals:
			if signal == nil {
				continue
			}

			if signal.Name != settingsIface+".SettingChanged" {
				continue
			}

			// SettingChanged(namespace string, key string, value variant)
			if len(signal.Body) < 3 {
				continue
			}

			ns, ok1 := signal.Body[0].(string)
			key, ok2 := signal.Body[1].(string)
			if !ok1 || !ok2 || ns != appearanceNS || key != colorSchemeKey {
				continue
			}

			val, ok := signal.Body[2].(dbus.Variant)
			if !ok {
				continue
			}

			theme, err := parseColorScheme(val)
			if err != nil {
				log.Warn().Err(err).Msg("Failed to parse SettingChanged color-scheme value")
				continue
			}

			m.mu.Lock()
			if theme == m.current {
				m.mu.Unlock()
				continue
			}
			m.current = theme
			m.mu.Unlock()

			log.Info().Str("theme", string(theme)).Msg("System theme changed via Settings Portal")

			// Non-blocking send to events channel
			select {
			case m.events <- theme:
			default:
				log.Warn().Msg("Theme event channel full, dropping event")
			}
		}
	}
}

// GetTheme returns the current system theme preference
func (m *LinuxThemeMonitor) GetTheme() SystemTheme {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.current
}

// Events returns the channel for receiving theme change events
func (m *LinuxThemeMonitor) Events() <-chan SystemTheme {
	return m.events
}

// Stop stops the monitor and cleans up resources
func (m *LinuxThemeMonitor) Stop() error {
	log := logging.WithComponent("theme-monitor")

	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		return nil
	}
	m.running = false
	m.stopOnce.Do(func() { close(m.stopChan) })
	conn := m.conn
	m.conn = nil
	m.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}

	log.Info().Msg("Theme monitor stopped")
	return nil
}

// ReadSystemTheme performs a one-shot read of the system color-scheme
// from the XDG Settings Portal. Useful for processes that don't need
// live monitoring (e.g., detached composer windows).
func ReadSystemTheme() string {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return string(SystemThemeNoPreference)
	}
	defer conn.Close()

	obj := conn.Object(portalDest, dbus.ObjectPath(portalPath))
	call := obj.Call(settingsIface+".Read", 0, appearanceNS, colorSchemeKey)
	if call.Err != nil {
		return string(SystemThemeNoPreference)
	}

	var outerVariant dbus.Variant
	if err := call.Store(&outerVariant); err != nil {
		return string(SystemThemeNoPreference)
	}

	theme, err := parseColorScheme(outerVariant)
	if err != nil {
		return string(SystemThemeNoPreference)
	}
	return string(theme)
}
