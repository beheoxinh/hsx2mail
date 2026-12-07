package sync

import (
	"strings"
	"testing"
)

func TestGenerateSnippet(t *testing.T) {
	longText := "This is a long text that should be truncated when it exceeds the maximum length specified by the caller of the generateSnippet function."
	maxLen := 30

	result := generateSnippet(longText, maxLen)

	// The result should be truncated to maxLen + "..."
	if len(result) > maxLen+3 {
		t.Errorf("snippet length = %d, want at most %d (maxLen + '...')", len(result), maxLen+3)
	}
	if !strings.HasSuffix(result, "...") {
		t.Errorf("expected truncated snippet to end with '...', got %q", result)
	}
}

func TestGenerateSnippet_Empty(t *testing.T) {
	result := generateSnippet("", 100)

	if result != "" {
		t.Errorf("generateSnippet('', 100) = %q, want empty string", result)
	}
}

func TestGenerateSnippet_QuotedLines(t *testing.T) {
	text := "Hello there\n> This is a quoted line\n> Another quoted line\nActual content here"
	result := generateSnippet(text, 200)

	if strings.Contains(result, "quoted line") {
		t.Errorf("snippet should skip quoted lines, got %q", result)
	}
	if !strings.Contains(result, "Hello there") {
		t.Errorf("snippet should contain non-quoted content 'Hello there', got %q", result)
	}
	if !strings.Contains(result, "Actual content here") {
		t.Errorf("snippet should contain non-quoted content 'Actual content here', got %q", result)
	}
}

func TestStripHTMLTags(t *testing.T) {
	result := stripHTMLTags("<b>bold</b> text")

	if result != "bold text" {
		t.Errorf("stripHTMLTags('<b>bold</b> text') = %q, want 'bold text'", result)
	}
}

func TestStripHTMLTags_Empty(t *testing.T) {
	result := stripHTMLTags("")

	if result != "" {
		t.Errorf("stripHTMLTags('') = %q, want empty string", result)
	}
}

func TestExtractPlainTextFallback_CRLFAndLF(t *testing.T) {
	e := &Engine{}

	// LF separator (\n\n) must advance by 2 bytes, preserving "Hi" at start of body.
	if got := e.extractPlainTextFallback([]byte("Subject: Test\n\nHi there")); got != "Hi there" {
		t.Errorf("LF fallback = %q, want %q", got, "Hi there")
	}
	// CRLF separator (\r\n\r\n) must advance by 4 bytes.
	if got := e.extractPlainTextFallback([]byte("Subject: Test\r\n\r\nHello world")); got != "Hello world" {
		t.Errorf("CRLF fallback = %q, want %q", got, "Hello world")
	}
	// Trailing \n\n with empty body must return "" without slice panic.
	if got := e.extractPlainTextFallback([]byte("Subject: Empty\n\n")); got != "" {
		t.Errorf("empty LF body = %q, want empty", got)
	}
	// No separator returns "".
	if got := e.extractPlainTextFallback([]byte("NoSeparatorHeaderOnly")); got != "" {
		t.Errorf("no separator = %q, want empty", got)
	}
}
