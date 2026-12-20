//go:build linux

package paster

import (
	"context"
	"encoding/binary"
	"errors"
	"log"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

var capsLockOnRe = regexp.MustCompile(`(?i)Caps Lock:\s*on`)

// pasteSettleDelay waits for the push-to-talk key (F12 / Break) to finish
// releasing before the synthetic Ctrl+V. Without it the modifier race —
// the physical key still going up while we press Ctrl — intermittently
// dropped the Ctrl and typed a literal "v" instead of pasting.
//
// It is a window measured from the key release, not a flat sleep — see
// settleRemaining in paster.go. On a dictation it has always fully elapsed
// during transcription, so the insert pays nothing; raise the window if a
// literal "v" ever reappears on the paths that do paste immediately.
const pasteSettleDelay = 150 * time.Millisecond

// Paste sends Ctrl+V to the currently focused window via xdotool. The
// modifier is held explicitly (keydown ctrl → key v → keyup ctrl) rather
// than via a single `key ctrl+v`, so Ctrl is guaranteed down for the v —
// the one-shot chord sometimes lost the modifier and pasted nothing (just
// "v"). --clearmodifiers on the keydown releases the user's own held
// modifiers first. CapsLock handling: xdotool under --clearmodifiers can
// flip CapsLock off and fail to restore it, so snapshot via `xset q` and
// replay a Caps_Lock toggle if it ended up flipped.
func (p *Paster) Paste(beforeKey func()) error {
	return p.PasteReady(beforeKey, nil)
}

// PasteReady is Paste with a second hook: ready runs with Ctrl already held
// down, immediately before V.
//
// That gap is where the clipboard actually gets read. Measured against a
// live Electron application, its final cache refresh lands ~50 ms before
// the V — after every delay we could put in front of the chord — and on the
// dictations where that refresh did NOT happen, the application pasted its
// stale cache instead of the dictation. Holding Ctrl and waiting for the
// read before releasing V turns that coin flip into a wait for an event we
// can actually see.
func (p *Paster) PasteReady(beforeKey func(), ready func()) error {
	waitKeyboardClear()
	time.Sleep(settleRemaining(pasteSettleDelay))
	shift := focusIsTerminal()
	capsBefore := capsLockOn()
	// Last moment before the target application can fetch the clipboard.
	if beforeKey != nil {
		beforeKey()
	}
	mods := "ctrl"
	if shift {
		mods = "ctrl+shift"
	}
	if err := runTool("xdotool", "keydown", "--clearmodifiers", mods); err != nil {
		return err
	}
	if ready != nil {
		ready()
	}
	_ = runTool("xdotool", "key", "--delay", "30", "v")
	err := runTool("xdotool", "keyup", mods)
	if capsBefore != capsLockOn() {
		_ = runTool("xdotool", "key", "Caps_Lock")
	}
	return err
}

// toolTimeout bounds each xdotool / xset call. They take milliseconds; one
// that hangs (a stuck X server grab, say) is killed so the insert fails with
// an error and the app returns to idle instead of waiting forever.
const toolTimeout = 5 * time.Second

func runTool(name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Run()
}

// keyboardClear* — how waitKeyboardClear polls. The cap is there because the
// user may be genuinely holding something (they started typing over the
// insert); past it we paste anyway rather than hang on their finger.
const (
	keyboardClearPoll = 4 * time.Millisecond
	keyboardClearCap  = 400 * time.Millisecond
)

// waitKeyboardClear blocks until X reports no key physically down.
//
// pasteSettleDelay was built on the assumption that transcription always
// outlasts the key release, so the window would have elapsed by itself. That
// stopped being true when CPU inference got fast: a short phrase now comes
// back while the finger is still on F12, the settle window turns out to be
// shorter than a slow release, and the target sees the V without the Ctrl —
// a literal "v" in the user's text.
//
// A longer blind window would be a longer wait for everyone to cover the
// slowest finger. The keymap is the thing the guess was approximating, so ask
// for it: XQueryKeymap is one round trip, and on a released keyboard the first
// probe already answers and nothing is waited for at all.
func waitKeyboardClear() {
	link, ok := x11()
	if !ok {
		return
	}
	deadline := time.Now().Add(keyboardClearCap)
	for {
		reply, err := replyWithin(link, func() (*xproto.QueryKeymapReply, error) {
			return xproto.QueryKeymap(link.conn).Reply()
		})
		if err != nil || reply == nil {
			return
		}
		down := false
		for _, b := range reply.Keys {
			if b != 0 {
				down = true
				break
			}
		}
		if !down || time.Now().After(deadline) {
			return
		}
		time.Sleep(keyboardClearPoll)
	}
}

// terminalClasses are the window classes where Ctrl+V is not paste.
//
// In a terminal Ctrl+V is the readline/VTE "quoted insert": it takes the next
// keystroke literally, so the synthetic chord puts a visible ^V in the line and
// swallows the v. Those emulators paste on Ctrl+Shift+V instead. The list is by
// window class rather than by heuristic because the exceptions matter both
// ways: VS Code's integrated terminal lives in a window of class "code", where
// Ctrl+V is an ordinary paste, and adding Shift there would open the markdown
// preview instead.
var terminalClasses = map[string]bool{
	"gnome-terminal":        true,
	"gnome-terminal-server": true,
	"mate-terminal":         true,
	"xfce4-terminal":        true,
	"konsole":               true,
	"qterminal":             true,
	"terminator":            true,
	"tilix":                 true,
	"guake":                 true,
	"alacritty":             true,
	"kitty":                 true,
	"wezterm":               true,
	"foot":                  true,
	"st":                    true,
	"xterm":                 true,
	"uxterm":                true,
	"urxvt":                 true,
	"rxvt":                  true,
	"termite":               true,
	"sakura":                true,
	"lxterminal":            true,
	"deepin-terminal":       true,
	"x-terminal-emulator":   true,
}

// focusIsTerminal reports whether the window about to receive the chord is a
// terminal emulator. Any failure answers false, which keeps the plain Ctrl+V.
//
// This used to shell out to `xdotool getactivewindow getwindowclassname`, and
// that silently never worked: getwindowclassname does not exist in xdotool
// 3.20160805.1, which is what Debian and Ubuntu still ship. The command failed
// every time, the error became "not a terminal", and every paste into a
// terminal put a literal ^V on the line. Reading the property ourselves costs
// no fork and cannot go stale against somebody's xdotool version.
//
// _NET_ACTIVE_WINDOW rather than the input focus on purpose: it names the
// top-level window the window manager considers active, which is the one
// carrying WM_CLASS. The input focus is often a child that has no class of
// its own.
func focusIsTerminal() bool {
	instance, class, ok := activeWindowClass()
	if !ok {
		return false
	}
	return isTerminalClass(instance, class)
}

// isTerminalClass decides on an already-read WM_CLASS pair. Both halves count:
// konsole reports "x-terminal-emulator" as its instance and "konsole" as its
// class, and which of the two names an emulator by varies across them.
func isTerminalClass(instance, class string) bool {
	return terminalClasses[strings.ToLower(instance)] || terminalClasses[strings.ToLower(class)]
}

// x11Link is the connection waitKeyboardClear and focusIsTerminal read
// through, with the two values every read needs. It is opened lazily, kept
// while it works and replaced when it does not. Failing to connect is not fatal
// anywhere: every caller treats "unknown" as "no key down" / "not a terminal".
type x11Link struct {
	conn *xgb.Conn
	root xproto.Window
	prop xproto.Atom // _NET_ACTIVE_WINDOW
}

var (
	x11Mu  sync.Mutex
	x11Cur *x11Link
)

// x11ReplyTimeout bounds every round trip on the link. A healthy server
// answers in well under a millisecond; anything near this long means the link
// is wedged, and the paste must go ahead without the answer rather than hold
// the dictation (and the tray icon) hostage.
const x11ReplyTimeout = 300 * time.Millisecond

var errX11Timeout = errors.New("paster: X11 reply timed out")

func x11() (*x11Link, bool) {
	x11Mu.Lock()
	defer x11Mu.Unlock()
	if x11Cur != nil {
		return x11Cur, true
	}
	conn, err := xgb.NewConn()
	if err != nil {
		return nil, false
	}
	setup := xproto.Setup(conn)
	if setup == nil || len(setup.Roots) == 0 {
		conn.Close()
		return nil, false
	}
	link := &x11Link{conn: conn, root: setup.DefaultScreen(conn).Root}
	// The drain must run before the first request: see drainX11Events.
	go drainX11Events(link)
	name := "_NET_ACTIVE_WINDOW"
	atom, err := replyWithin(link, func() (*xproto.InternAtomReply, error) {
		return xproto.InternAtom(conn, true, uint16(len(name)), name).Reply()
	})
	if err != nil || atom == nil {
		conn.Close()
		return nil, false
	}
	link.prop = atom.Atom
	x11Cur = link
	return link, true
}

// drainX11Events consumes everything the server sends on the link that is not
// a reply.
//
// The link never selects any input, yet events still arrive: MappingNotify
// goes to every client whenever the keyboard mapping changes — xdotool typing
// a character missing from the keymap, a layout switch — and errors of
// unchecked requests travel the same way. xgb queues all of it in a channel of
// 5000 and its reader goroutine blocks once that is full; replies queue behind
// it, so every later Reply() waits forever. That is exactly how a dictation
// hung after ten hours of uptime: the transcript was ready, waitKeyboardClear sat
// in QueryKeymap().Reply() and the tray stayed on "transcribing" for good.
//
// WaitForEvent returning (nil, nil) means the connection has closed; the link
// is dropped so the next caller opens a fresh one.
func drainX11Events(link *x11Link) {
	for {
		ev, err := link.conn.WaitForEvent()
		if ev == nil && err == nil {
			dropX11(link)
			return
		}
	}
}

// dropX11 forgets link (if it is still the current one) and closes it. Safe
// to call more than once for the same link.
func dropX11(link *x11Link) {
	x11Mu.Lock()
	if x11Cur == link {
		x11Cur = nil
	}
	x11Mu.Unlock()
	link.conn.Close()
}

// replyWithin waits for get at most x11ReplyTimeout. On timeout the link is
// dropped — a server that does not answer one round trip will not answer the
// next — and the abandoned get finishes on its own once the close lands.
func replyWithin[T any](link *x11Link, get func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := get()
		ch <- result{v, err}
	}()
	timer := time.NewTimer(x11ReplyTimeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-timer.C:
		log.Printf("paster: X11 round trip took over %v, reconnecting", x11ReplyTimeout)
		dropX11(link)
		var zero T
		return zero, errX11Timeout
	}
}

// activeWindowClass returns the WM_CLASS of the active window as its
// (instance, class) pair — konsole, for one, reports the interesting half in
// the instance ("x-terminal-emulator") and its own name in the class.
func activeWindowClass() (instance, class string, ok bool) {
	link, ok := x11()
	if !ok {
		return "", "", false
	}
	active, err := replyWithin(link, func() (*xproto.GetPropertyReply, error) {
		return xproto.GetProperty(link.conn, false, link.root, link.prop,
			xproto.AtomWindow, 0, 1).Reply()
	})
	if err != nil || active == nil || len(active.Value) < 4 {
		return "", "", false
	}
	win := xproto.Window(binary.LittleEndian.Uint32(active.Value))
	if win == 0 {
		return "", "", false
	}
	// WM_CLASS is two NUL-terminated strings, instance first. 256 longs is
	// far more than any real class pair and costs one round trip either way.
	prop, err := replyWithin(link, func() (*xproto.GetPropertyReply, error) {
		return xproto.GetProperty(link.conn, false, win, xproto.AtomWmClass,
			xproto.AtomString, 0, 256).Reply()
	})
	if err != nil || prop == nil || len(prop.Value) == 0 {
		return "", "", false
	}
	instance, class = parseWMClass(prop.Value)
	return instance, class, true
}

// parseWMClass splits the raw WM_CLASS property into its (instance, class)
// pair. The property is two NUL-terminated strings back to back; a window that
// has set only one of them, or neither, must not make this panic.
func parseWMClass(raw []byte) (instance, class string) {
	parts := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	if len(parts) > 0 {
		instance = parts[0]
	}
	if len(parts) > 1 {
		class = parts[1]
	}
	return instance, class
}

// ReleaseModifiers forces every modifier up before a synthetic chord.
//
// It exists for the paste-last binding: that one fires on the key PRESS of
// Shift+F12, so the user's Shift is still physically down a moment later when
// the Ctrl+V goes out — and the target sees Ctrl+Shift+V, which is a
// different command in plenty of applications (markdown preview in VS Code,
// paste-without-formatting elsewhere). --clearmodifiers on the Ctrl keydown
// is not enough: it restores the modifiers afterwards, i.e. before the V.
// The dictation paths don't need this — seconds of transcription pass between
// their key press and the chord.
//
// Releasing a key the user is still holding is harmless: X sends another
// KeyRelease when they let go, and nothing tracks the physical state.
func (p *Paster) ReleaseModifiers() {
	_ = runTool("xdotool", "keyup",
		"Control_L", "Control_R", "Shift_L", "Shift_R",
		"Alt_L", "Alt_R", "Super_L", "Super_R")
}

func capsLockOn() bool {
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "xset", "q").Output()
	if err != nil {
		return false
	}
	return capsLockOnRe.Match(out)
}
