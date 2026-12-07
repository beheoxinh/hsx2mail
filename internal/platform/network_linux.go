//go:build linux

package platform

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/beheoxinh/hsx2mail/internal/logging"
)

// LinuxNetworkMonitor monitors network connectivity on Linux using
// XDG Desktop Portal NetworkMonitor (primary) or NetworkManager D-Bus (fallback).
// Both are purely event-driven with zero polling.
type LinuxNetworkMonitor struct {
	conn      *dbus.Conn
	events    chan NetworkEvent
	stopChan  chan struct{}
	stopOnce  sync.Once
	notifyCh  chan struct{} // signaled on connectivity change for WaitForConnection
	running   bool
	connected bool
	method    string // "portal", "networkmanager", or "none"
	mu        sync.RWMutex
}

// NewNetworkMonitor creates a new network connectivity monitor for Linux
func NewNetworkMonitor() NetworkMonitor {
	return &LinuxNetworkMonitor{
		events:    make(chan NetworkEvent, 10),
		stopChan:  make(chan struct{}),
		notifyCh:  make(chan struct{}, 1),
		connected: true, // assume connected until proven otherwise
	}
}

// Start begins monitoring for network connectivity changes via D-Bus
func (m *LinuxNetworkMonitor) Start(ctx context.Context) error {
	log := logging.WithComponent("network-monitor")

	m.mu.RLock()
	alreadyRunning := m.running
	m.mu.RUnlock()
	if alreadyRunning {
		return nil
	}

	// Try XDG Desktop Portal first (works in Flatpak without extra permissions)
	if err := m.startPortal(ctx); err == nil {
		return nil
	}

	// Fall back to NetworkManager on system bus
	if err := m.startNetworkManager(ctx); err == nil {
		return nil
	}

	// Neither available — run without connectivity monitoring
	m.mu.Lock()
	m.method = "none"
	m.running = true
	m.mu.Unlock()
	log.Warn().Msg("No network monitor available (portal and NetworkManager both unavailable) — assuming online")
	return nil
}

// startPortal tries to set up the XDG Desktop Portal NetworkMonitor
func (m *LinuxNetworkMonitor) startPortal(ctx context.Context) error {
	log := logging.WithComponent("network-monitor")

	// Open a private session bus connection so Stop() can close it cleanly.
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return err
	}

	// Check if the portal service is actually running before calling it.
	var hasOwner bool
	if err := conn.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, "org.freedesktop.portal.Desktop").Store(&hasOwner); err != nil || !hasOwner {
		_ = conn.Close()
		return fmt.Errorf("portal service not running")
	}

	// Check if the portal NetworkMonitor is available by calling GetAvailable
	obj := conn.Object("org.freedesktop.portal.Desktop", "/org/freedesktop/portal/desktop")
	var available bool
	err = obj.Call("org.freedesktop.portal.NetworkMonitor.GetAvailable", 0).Store(&available)
	if err != nil {
		_ = conn.Close()
		return err
	}

	// Subscribe to the changed signal
	matchRule := "type='signal',interface='org.freedesktop.portal.NetworkMonitor',member='changed',path='/org/freedesktop/portal/desktop'"
	call := conn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0, matchRule)
	if call.Err != nil {
		_ = conn.Close()
		return call.Err
	}

	m.mu.Lock()
	m.conn = conn
	m.method = "portal"
	m.connected = available
	m.stopChan = make(chan struct{})
	m.stopOnce = sync.Once{}
	m.running = true
	stopCh := m.stopChan
	m.mu.Unlock()

	go m.listenPortal(ctx, conn, matchRule, stopCh)

	log.Info().Str("method", "portal").Bool("connected", available).Msg("Network monitor started")
	return nil
}

// startNetworkManager tries to set up NetworkManager D-Bus monitoring
func (m *LinuxNetworkMonitor) startNetworkManager(ctx context.Context) error {
	log := logging.WithComponent("network-monitor")

	// Open a private system bus connection so Stop() can close it cleanly.
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return err
	}

	// Get current state: org.freedesktop.NetworkManager.State() -> uint32
	obj := conn.Object("org.freedesktop.NetworkManager", "/org/freedesktop/NetworkManager")
	var state uint32
	err = obj.Call("org.freedesktop.NetworkManager.state", 0).Store(&state)
	if err != nil {
		_ = conn.Close()
		return err
	}

	// Subscribe to StateChanged signal
	matchRule := "type='signal',interface='org.freedesktop.NetworkManager',member='StateChanged'"
	call := conn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0, matchRule)
	if call.Err != nil {
		_ = conn.Close()
		return call.Err
	}

	m.mu.Lock()
	m.conn = conn
	m.method = "networkmanager"
	m.connected = nmStateConnected(state)
	m.stopChan = make(chan struct{})
	m.stopOnce = sync.Once{}
	m.running = true
	stopCh := m.stopChan
	m.mu.Unlock()

	go m.listenNetworkManager(ctx, conn, matchRule, stopCh)

	log.Info().Str("method", "networkmanager").Bool("connected", nmStateConnected(state)).Msg("Network monitor started")
	return nil
}

// listenPortal listens for XDG Portal NetworkMonitor changed signals
func (m *LinuxNetworkMonitor) listenPortal(ctx context.Context, conn *dbus.Conn, matchRule string, stopCh <-chan struct{}) {
	log := logging.WithComponent("network-monitor")

	signals := make(chan *dbus.Signal, 10)
	conn.Signal(signals)
	defer func() {
		conn.RemoveSignal(signals)
		_ = conn.BusObject().Call("org.freedesktop.DBus.RemoveMatch", 0, matchRule).Err
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-stopCh:
			return
		case signal := <-signals:
			if signal == nil {
				continue
			}
			if signal.Name != "org.freedesktop.portal.NetworkMonitor.changed" {
				continue
			}

			// Portal changed signal has no parameters — query current state
			obj := conn.Object("org.freedesktop.portal.Desktop", "/org/freedesktop/portal/desktop")
			var available bool
			if err := obj.Call("org.freedesktop.portal.NetworkMonitor.GetAvailable", 0).Store(&available); err != nil {
				log.Warn().Err(err).Msg("Failed to get network availability after portal changed signal")
				continue
			}

			m.updateState(available)
		}
	}
}

// listenNetworkManager listens for NetworkManager StateChanged signals
func (m *LinuxNetworkMonitor) listenNetworkManager(ctx context.Context, conn *dbus.Conn, matchRule string, stopCh <-chan struct{}) {
	log := logging.WithComponent("network-monitor")

	signals := make(chan *dbus.Signal, 10)
	conn.Signal(signals)
	defer func() {
		conn.RemoveSignal(signals)
		_ = conn.BusObject().Call("org.freedesktop.DBus.RemoveMatch", 0, matchRule).Err
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-stopCh:
			return
		case signal := <-signals:
			if signal == nil {
				continue
			}
			if signal.Name != "org.freedesktop.NetworkManager.StateChanged" {
				continue
			}
			if len(signal.Body) == 0 {
				continue
			}

			state, ok := signal.Body[0].(uint32)
			if !ok {
				log.Warn().Msg("Unexpected type in NetworkManager StateChanged signal")
				continue
			}

			m.updateState(nmStateConnected(state))
		}
	}
}

// updateState updates the connectivity state and emits an event if it changed
func (m *LinuxNetworkMonitor) updateState(connected bool) {
	log := logging.WithComponent("network-monitor")

	m.mu.Lock()
	changed := m.connected != connected
	m.connected = connected
	m.mu.Unlock()

	if !changed {
		return
	}

	event := NetworkEvent{
		Connected: connected,
		Timestamp: time.Now(),
	}

	if connected {
		log.Info().Msg("Network connectivity restored")
	} else {
		log.Info().Msg("Network connectivity lost")
	}

	// Non-blocking send to events channel
	select {
	case m.events <- event:
	default:
		log.Warn().Msg("Network event channel full, dropping event")
	}

	// Signal WaitForConnection waiters
	select {
	case m.notifyCh <- struct{}{}:
	default:
	}
}

// Events returns the channel for receiving network connectivity events
func (m *LinuxNetworkMonitor) Events() <-chan NetworkEvent {
	return m.events
}

// IsConnected returns the current connectivity state
func (m *LinuxNetworkMonitor) IsConnected() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.connected
}

// Invalidate resets the cached connectivity state to disconnected.
// Call this when connections are known to be dead (e.g. system sleep)
// so that WaitForConnection will wait for a fresh signal.
func (m *LinuxNetworkMonitor) Invalidate() {
	m.mu.Lock()
	m.connected = false
	m.mu.Unlock()
}

// refreshState re-queries the portal or NetworkManager for the current connectivity
// state. This is needed because the OS may not emit a signal if the network state
// didn't actually change (e.g. WiFi stays associated through suspend-to-RAM).
func (m *LinuxNetworkMonitor) refreshState() {
	m.mu.RLock()
	method := m.method
	conn := m.conn
	m.mu.RUnlock()
	if conn == nil {
		return
	}

	switch method {
	case "portal":
		obj := conn.Object("org.freedesktop.portal.Desktop", "/org/freedesktop/portal/desktop")
		var available bool
		if err := obj.Call("org.freedesktop.portal.NetworkMonitor.GetAvailable", 0).Store(&available); err == nil {
			m.mu.Lock()
			m.connected = available
			m.mu.Unlock()
		}
	case "networkmanager":
		obj := conn.Object("org.freedesktop.NetworkManager", "/org/freedesktop/NetworkManager")
		var state uint32
		if err := obj.Call("org.freedesktop.NetworkManager.state", 0).Store(&state); err == nil {
			m.mu.Lock()
			m.connected = nmStateConnected(state)
			m.mu.Unlock()
		}
	}
}

// WaitForConnection blocks until network is available or context is cancelled.
// Returns true if connected, false if context was cancelled.
func (m *LinuxNetworkMonitor) WaitForConnection(ctx context.Context) bool {
	log := logging.WithComponent("network-monitor")

	// Quick check: re-query current state in case we're already connected
	m.refreshState()
	if m.IsConnected() {
		return true
	}

	log.Info().Msg("Network not available, waiting for connectivity signal...")

	m.mu.RLock()
	stopCh := m.stopChan
	m.mu.RUnlock()

	// Wait for a D-Bus signal indicating connectivity change
	for {
		select {
		case <-ctx.Done():
			return false
		case <-stopCh:
			return false
		case <-m.notifyCh:
			if m.IsConnected() {
				return true
			}
		}
	}
}

// Stop stops the monitor and cleans up resources
func (m *LinuxNetworkMonitor) Stop() error {
	log := logging.WithComponent("network-monitor")

	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		return nil
	}
	m.running = false
	m.stopOnce.Do(func() { close(m.stopChan) })
	conn := m.conn
	method := m.method
	m.conn = nil
	m.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}

	log.Info().Str("method", method).Msg("Network monitor stopped")
	return nil
}

// nmStateConnected returns true if the NetworkManager state indicates connectivity.
// NM states: 70 = connected_global, 60 = connected_site, 50 = connected_local
func nmStateConnected(state uint32) bool {
	return state >= 60 // connected_site or connected_global
}
