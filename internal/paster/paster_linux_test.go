//go:build linux

package paster

import (
	"os"
	"testing"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// The chord that goes to a terminal has to be Ctrl+Shift+V: in a terminal
// Ctrl+V is the readline/VTE "quoted insert", which puts a literal ^V on the
// line and eats the paste. These pin the decision against the classes the
// emulators on this desktop actually report — konsole answers
// "x-terminal-emulator" as its instance and "konsole" as its class, so both
// halves of WM_CLASS have to be consulted.
func TestTerminalIsRecognisedFromEitherHalfOfWMClass(t *testing.T) {
	cases := []struct {
		name     string
		instance string
		class    string
		want     bool
	}{
		{"konsole", "x-terminal-emulator", "konsole", true},
		{"gnome-terminal", "gnome-terminal-server", "Gnome-terminal", true},
		{"xterm", "xterm", "XTerm", true},
		{"alacritty", "alacritty", "Alacritty", true},
		// VS Code's integrated terminal lives in a window of class "code",
		// where Ctrl+V is an ordinary paste and adding Shift would open the
		// markdown preview instead.
		{"vs code", "code", "Code", false},
		{"chrome", "google-chrome", "Google-chrome", false},
		{"a window with no class at all", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := isTerminalClass(c.instance, c.class)
			if got != c.want {
				t.Fatalf("isTerminalClass(%q, %q) = %v, want %v",
					c.instance, c.class, got, c.want)
			}
		})
	}
}

func TestParseWMClass(t *testing.T) {
	cases := []struct {
		name            string
		raw             string
		instance, class string
	}{
		{"the usual pair", "konsole\x00Konsole\x00", "konsole", "Konsole"},
		{"no trailing NUL", "konsole\x00Konsole", "konsole", "Konsole"},
		{"instance only", "konsole\x00", "konsole", ""},
		{"empty property", "", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			instance, class := parseWMClass([]byte(c.raw))
			if instance != c.instance || class != c.class {
				t.Fatalf("parseWMClass(%q) = (%q, %q), want (%q, %q)",
					c.raw, instance, class, c.instance, c.class)
			}
		})
	}
}

// The property read is the half that silently broke before: the old code
// shelled out to `xdotool getwindowclassname`, which does not exist in the
// xdotool Debian and Ubuntu ship, so every terminal paste got a plain Ctrl+V.
// This does not assert WHICH window is active — that is whatever is on screen
// — only that reading the class off the live X server works at all.
func TestActiveWindowClassReadsTheLiveServer(t *testing.T) {
	if os.Getenv("DISPLAY") == "" {
		t.Skip("no X display")
	}
	instance, class, ok := activeWindowClass()
	if !ok {
		t.Skip("no active window to read (headless session or an unmanaged focus)")
	}
	if instance == "" && class == "" {
		t.Fatal("read the active window but both halves of WM_CLASS were empty")
	}
	t.Logf("active window WM_CLASS = (%q, %q), terminal=%v",
		instance, class, isTerminalClass(instance, class))
}

// The link never asks for events, but the server sends some anyway
// (MappingNotify goes to every client). Undrained, they filled xgb's queue of
// 5000 after hours of uptime, its reader stopped, and QueryKeymap().Reply() in
// waitKeyboardClear never returned — the dictation hung on "transcribing".
// Here another client floods a window the link owns with more events than that
// queue holds, and the link must still answer a round trip in time.
func TestLinkStillAnswersAfterAFloodOfEvents(t *testing.T) {
	if os.Getenv("DISPLAY") == "" {
		t.Skip("no X display")
	}
	link, ok := x11()
	if !ok {
		t.Skip("cannot connect to X")
	}
	win, err := xproto.NewWindowId(link.conn)
	if err != nil {
		t.Fatal(err)
	}
	if err := xproto.CreateWindowChecked(link.conn, 0, win, link.root, 0, 0, 1, 1, 0,
		xproto.WindowClassInputOnly, 0, 0, nil).Check(); err != nil {
		t.Fatal(err)
	}
	// Asynchronously: on a jammed link (the bug this pins) every request
	// blocks, and the test must report the failure rather than hang on it.
	defer func() { go xproto.DestroyWindow(link.conn, win) }()

	sender, err := xgb.NewConn()
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	ev := xproto.ClientMessageEvent{Format: 32, Window: win, Type: xproto.AtomString,
		Data: xproto.ClientMessageDataUnionData32New([]uint32{0, 0, 0, 0, 0})}
	for i := 0; i < 6000; i++ {
		xproto.SendEvent(sender, false, win, 0, string(ev.Bytes()))
	}
	// One round trip on the sender: every SendEvent before it has reached the server.
	if _, err := xproto.GetInputFocus(sender).Reply(); err != nil {
		t.Fatal(err)
	}

	time.Sleep(200 * time.Millisecond)
	reply, err := replyWithin(link, func() (*xproto.QueryKeymapReply, error) {
		return xproto.QueryKeymap(link.conn).Reply()
	})
	if err != nil || reply == nil {
		t.Fatalf("QueryKeymap after the flood: reply=%v err=%v", reply, err)
	}
}
