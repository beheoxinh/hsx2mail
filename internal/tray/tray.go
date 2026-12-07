// Package tray exposes a system-tray icon so a background (window-less)
// instance stays reachable. Wails v2 exposes no tray API, so this is a thin
// wrapper around fyne.io/systray running on its own goroutine.
//
// On Linux the icon is a StatusNotifierItem on the session bus. Desktops that
// do not host a StatusNotifierItem watcher (stock GNOME without the
// AppIndicator / KStatusNotifierItem extension) will not render it; the
// notification click path stays the fallback there.
package tray

import (
	_ "embed"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"fyne.io/systray"
)

// Two mail states crossed with the two OS colour schemes. A tray icon has no
// window behind it, so black artwork vanishes into a dark panel; the envelope
// strokes are therefore drawn white for a dark desktop, while the tick and the
// dot keep their colour because those carry meaning, not contrast. Rasterised
// from brand/tray-read.svg and brand/tray-unread.svg by
// build/icons/generate-icons.sh.
//
//go:embed icon-read.png
var iconReadPNG []byte

//go:embed icon-read-dark.png
var iconReadDarkPNG []byte

//go:embed icon-unread.png
var iconUnreadPNG []byte

//go:embed icon-unread-dark.png
var iconUnreadDarkPNG []byte

// Callbacks are invoked on their own goroutine, never on the tray event loop.
type Callbacks struct {
	// Show brings the main window back to the foreground.
	Show func()
	// Sync triggers a full sync of all accounts.
	Sync func()
	// Quit performs an orderly application shutdown.
	Quit func()
}

// The two live states and the live count. Both booleans default to false,
// which is the light-scheme "inbox clear" icon: the safe default before
// anything has been counted, and the one that reads correctly on a light
// desktop.
var (
	unread      atomic.Bool
	dark        atomic.Bool
	unreadCount atomic.Int32
)

// baseIconFor picks the base tray artwork for the mail and colour-scheme states.
func baseIconFor(hasUnread, isDark bool) []byte {
	switch {
	case hasUnread && isDark:
		return iconUnreadDarkPNG
	case hasUnread:
		return iconUnreadPNG
	case isDark:
		return iconReadDarkPNG
	default:
		return iconReadPNG
	}
}

// iconFor returns the icon to paint, baking the unread count into a red badge
// when mail is waiting.
func iconFor(hasUnread, isDark bool) []byte {
	return iconForSnapshot(hasUnread, int(unreadCount.Load()), isDark)
}

func iconForSnapshot(hasUnread bool, count int, isDark bool) []byte {
	base := baseIconFor(hasUnread, isDark)
	if !hasUnread {
		return base
	}
	return badgeIcon(base, count, isDark)
}

// publish pushes the current state to the shell. Safe before Start and from any
// goroutine: fyne systray keeps the payload and does nothing until its event
// loop exists.
//
// setIcon is the single syscall edge of publish; tests swap it to observe
// publishes without a running systray event loop.
var setIcon = systray.SetIcon
var publishMu sync.Mutex

func publish() {
	publishMu.Lock()
	defer publishMu.Unlock()
	hasUnread := unread.Load()
	n := unreadCount.Load()
	isDark := dark.Load()
	setIcon(iconForSnapshot(hasUnread, int(n), isDark))
	updateTooltipFor(n)
}

// updateTooltip sets a helpful hover text on desktops whose tray supports it
// (GNOME with AppIndicator, KDE, Windows).
func updateTooltipFor(n int32) {
	switch {
	case n <= 0:
		systray.SetTooltip("Hsx2Mail — Inbox clear")
	case n == 1:
		systray.SetTooltip("Hsx2Mail — 1 unread message")
	default:
		systray.SetTooltip(fmt.Sprintf("Hsx2Mail — %d unread messages", n))
	}
}

// SetUnread switches the tray icon between the two mail states: a red dot while
// mail is waiting, a green tick once the inbox is clear. Kept for callers who
// only know a boolean.
func SetUnread(hasUnread bool) {
	if hasUnread {
		SetCount(1)
		return
	}
	SetCount(0)
}

// SetCount updates the tray icon and badge with the live unread count.
// A no-op when the count has not changed, safe to call before Start and from
// any goroutine. Passing 0 switches to the "inbox clear" icon.
func SetCount(count int) {
	if count < 0 {
		count = 0
	}
	targetCount := int32(count)
	targetUnread := count > 0

	oldCount := unreadCount.Swap(targetCount)
	oldUnread := unread.Swap(targetUnread)

	// Skip publish only when BOTH the boolean state and the count are
	// identical. A count transition (e.g. 1 -> 2) keeps unread == true, but
	// MUST repaint the badge with the new number.
	if oldCount == targetCount && oldUnread == targetUnread {
		return
	}
	publish()
}

// SetDark switches the tray artwork between the light-scheme (black strokes) and
// dark-scheme (white strokes) renderings. Like SetCount it is a no-op when
// nothing changed, and safe to call before Start.
func SetDark(isDark bool) {
	// Same Swap semantics as SetCount: skip only when the state is
	// unchanged, so dark→light repaints as well as light→dark.
	if dark.Swap(isDark) == isDark {
		return
	}
	publish()
}

var started atomic.Bool

// quitting is set while a Stop is tearing the icon down. It blocks a Start()
// from launching a second systray.Run against the same package-global state
// before the first one has returned.
var quitting atomic.Bool

var (
	lifecycleMu sync.Mutex
	doneCh      chan struct{}
	exitedCh    chan struct{}
)

// Start creates the tray icon. Safe to call repeatedly: only the first call
// has an effect. A nil callback disables the matching menu item.
//
// systray.Run blocks for the icon's whole lifetime and owns its own D-Bus
// event loop, so it must not run on Wails' main thread.
func Start(cb Callbacks) {
	if quitting.Load() {
		return
	}
	if !started.CompareAndSwap(false, true) {
		return
	}

	lifecycleMu.Lock()
	localDone := make(chan struct{})
	localExited := make(chan struct{})
	doneCh = localDone
	exitedCh = localExited
	lifecycleMu.Unlock()

	var exitOnce sync.Once
	finishExit := func() {
		exitOnce.Do(func() {
			close(localDone)
			started.Store(false)
			close(localExited)
		})
	}

	go func() {
		defer finishExit()
		systray.Run(func() {
			publish()
			systray.SetTitle("Hsx2Mail")

			show := addItem("Show Mail Client", "Show the window", cb.Show)
			syncNow := addItem("Sync All Mail Now", "Check all accounts for new mail", cb.Sync)
			systray.AddSeparator()
			quit := addItem("Quit", "Exit Hsx2Mail", cb.Quit)

			go func() {
				// A nil item is a disabled entry: skip it rather than block.
				showC, syncC, quitC := items(show, syncNow, quit)
				for {
					select {
					case <-localDone:
						return
					case <-showC:
						fire(cb.Show)
					case <-syncC:
						fire(cb.Sync)
					case <-quitC:
						fire(cb.Quit)
						return
					}
				}
			}()
		}, func() {
			// onExit runs once the icon is gone, so a later Start can rebuild it.
			finishExit()
		})
	}()
}

// Stop tears the icon down. Used by the shutdown path and whenever background
// mode and autostart are both switched off.
func Stop() {
	if !started.Load() {
		return
	}
	quitting.Store(true)
	lifecycleMu.Lock()
	waitCh := exitedCh
	lifecycleMu.Unlock()

	systray.Quit()

	if waitCh != nil {
		select {
		case <-waitCh:
		case <-time.After(2 * time.Second):
		}
	}
	quitting.Store(false)
}

// Running reports whether this process currently owns a tray icon.
func Running() bool { return started.Load() }

// addItem adds a menu entry, returning nil when there is no handler so the
// entry is rendered greyed-out instead of being a silent no-op.
func addItem(title, tooltip string, fn func()) *systray.MenuItem {
	if fn == nil {
		item := systray.AddMenuItem(title, tooltip)
		item.Disable()
		return nil
	}
	return systray.AddMenuItem(title, tooltip)
}

func items(a, b, c *systray.MenuItem) (chan struct{}, chan struct{}, chan struct{}) {
	return clickCh(a), clickCh(b), clickCh(c)
}

func clickCh(item *systray.MenuItem) chan struct{} {
	if item == nil {
		return nil
	}
	return item.ClickedCh
}

// fire runs the handler on its own goroutine so a slow handler cannot wedge
// the tray event loop.
func fire(fn func()) {
	if fn != nil {
		go fn()
	}
}
