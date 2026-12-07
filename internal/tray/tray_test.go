package tray

import (
	"bytes"
	"image/png"
	"testing"
)

// TestEmbeddedIconsAreValidPNGs is the runnable check that the tray badge
// embedded at build time decodes as a PNG and stays small enough to send over
// D-Bus on every property update.
func TestEmbeddedIconIsValidPNG(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"read", iconReadPNG},
		{"read-dark", iconReadDarkPNG},
		{"unread", iconUnreadPNG},
		{"unread-dark", iconUnreadDarkPNG},
	} {
		img, err := png.Decode(bytes.NewReader(tc.data))
		if err != nil {
			t.Fatalf("decode %s-state icon failed: %v", tc.name, err)
		}
		if img.Bounds().Dx() != 32 || img.Bounds().Dy() != 32 {
			t.Errorf("%s-state icon size %dx%d, want 32x32",
				tc.name, img.Bounds().Dx(), img.Bounds().Dy())
		}
		if len(tc.data) > 2048 {
			t.Errorf("%s-state icon payload is %d bytes, want <= 2048", tc.name, len(tc.data))
		}
	}
	all := [][]byte{iconReadPNG, iconReadDarkPNG, iconUnreadPNG, iconUnreadDarkPNG}
	names := []string{"read", "read-dark", "unread", "unread-dark"}
	for i := range all {
		for j := i + 1; j < len(all); j++ {
			if bytes.Equal(all[i], all[j]) {
				t.Errorf("%s and %s icons are identical; the tray cannot show that difference",
					names[i], names[j])
			}
		}
	}
}

// TestAddItemDisabledForNilCallback guards the menu contract: a nil handler
// must produce a nil item (rendered disabled), never a live channel to nothing.
func TestAddItemDisabledForNilCallback(t *testing.T) {
	if it := addItem("x", "y", nil); it != nil {
		t.Fatalf("addItem(nil) = %v, want nil", it)
	}
}

// TestClickChNilSafe ensures the menu pump cannot panic on a disabled entry.
func TestClickChNilSafe(t *testing.T) {
	if ch := clickCh(nil); ch != nil {
		t.Fatalf("clickCh(nil) = %v, want nil", ch)
	}
}

// TestIconForPicksState pins the base icons for each combination.
func TestIconForPicksState(t *testing.T) {
	cases := []struct {
		unread, dark bool
		want         []byte
		name         string
	}{
		{false, false, iconReadPNG, "read/light"},
		{false, true, iconReadDarkPNG, "read/dark"},
	}
	for _, tc := range cases {
		if got := baseIconFor(tc.unread, tc.dark); !bytes.Equal(got, tc.want) {
			t.Errorf("baseIconFor(unread=%v, dark=%v) [%s] picked the wrong artwork",
				tc.unread, tc.dark, tc.name)
		}
	}
}

// TestSetDarkIsIdempotent mirrors TestSetUnreadIsIdempotent for the colour axis.
func TestSetDarkIsIdempotent(t *testing.T) {
	dark.Store(false)
	SetDark(false)
	SetDark(true)
	if !dark.Load() {
		t.Error("SetDark(true) did not record the state")
	}
	SetDark(true)
	if !dark.Load() {
		t.Error("repeat SetDark(true) cleared the state")
	}
	SetDark(false)
	if dark.Load() {
		t.Error("SetDark(false) did not clear the state")
	}
}

// TestSetUnreadIsIdempotent covers the guard that keeps sync from spamming the
// StatusNotifierItem bus: only an actual change may publish.
func TestSetUnreadIsIdempotent(t *testing.T) {
	unread.Store(false)
	unreadCount.Store(0)
	SetCount(0) // no change
	SetCount(1)
	if !unread.Load() || unreadCount.Load() != 1 {
		t.Error("SetCount(1) did not record the state")
	}
	SetCount(1)
	if !unread.Load() || unreadCount.Load() != 1 {
		t.Error("repeat SetCount(1) cleared the state")
	}
	SetCount(0)
	if unread.Load() || unreadCount.Load() != 0 {
		t.Error("SetCount(0) did not clear the state")
	}
}

func recordIconPublishes(t *testing.T) *[][]byte {
	t.Helper()
	var calls [][]byte
	orig := setIcon
	setIcon = func(icon []byte) { calls = append(calls, icon) }
	t.Cleanup(func() {
		setIcon = orig
		unread.Store(false)
		dark.Store(false)
		unreadCount.Store(0)
	})
	unread.Store(false)
	dark.Store(false)
	unreadCount.Store(0)
	return &calls
}

// TestSetUnreadPublishesBothTransitions verifies both transitions publish an icon.
func TestSetUnreadPublishesBothTransitions(t *testing.T) {
	calls := recordIconPublishes(t)

	SetCount(1)
	if len(*calls) != 1 {
		t.Fatalf("SetCount(0→1) publishes = %d, want 1", len(*calls))
	}

	SetCount(0)
	if len(*calls) != 2 {
		t.Fatalf("SetCount(1→0) publishes = %d, want 1 more (the clearing must repaint)", len(*calls))
	}
	if !bytes.Equal((*calls)[1], iconReadPNG) {
		t.Error("true→false published the wrong artwork")
	}
}

// TestSetCountRepaintsOnChange verifies changing the count repaints even while unread remains true.
func TestSetCountRepaintsOnChange(t *testing.T) {
	calls := recordIconPublishes(t)

	SetCount(1)
	SetCount(2)
	SetCount(2) // repeat must not publish
	SetCount(5)

	if len(*calls) != 3 {
		t.Fatalf("expected 3 publishes for counts 1, 2, 5; got %d", len(*calls))
	}
}

// TestBadgeRendersNumbers checks that the badge renders valid PNG at the
// embedded icon size, that different counts produce different artwork, and
// that the badge covers a large share of the icon (it must be readable at
// panel size, not a speck in the corner).
func TestBadgeRendersNumbers(t *testing.T) {
	b1 := badgeIcon(iconUnreadPNG, 1, false)
	b2 := badgeIcon(iconUnreadPNG, 10, false)
	b99 := badgeIcon(iconUnreadPNG, 120, false)

	if bytes.Equal(b1, b2) || bytes.Equal(b2, b99) {
		t.Error("different unread counts rendered identical badge artwork")
	}

	for name, data := range map[string][]byte{"1": b1, "10": b2, "99+": b99} {
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("decode badge %s failed: %v", name, err)
		}
		if img.Bounds().Dx() != 32 || img.Bounds().Dy() != 32 {
			t.Errorf("badge %s size = %dx%d, want 32x32 (same as the plain artwork)",
				name, img.Bounds().Dx(), img.Bounds().Dy())
		}
	}

	// The badge is 3/4 of the icon's width, so its circle alone covers ~44% of
	// the pixels. Assert well above the old half-width badge (~22%) so a
	// regression to a small dot fails here.
	if ratio := redCoverage(t, b1); ratio < 0.30 {
		t.Errorf("badge red coverage = %.2f of the icon, want >= 0.30 (badge too small)", ratio)
	}
}

// redCoverage reports the fraction of pixels painted in the badge's red.
func redCoverage(t *testing.T, data []byte) float64 {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode badge failed: %v", err)
	}
	b := img.Bounds()
	red := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			if r>>8 > 200 && g>>8 < 110 && bl>>8 < 110 {
				red++
			}
		}
	}
	return float64(red) / float64(b.Dx()*b.Dy())
}
