package dictate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

type fakeRunner struct {
	env         map[string]string
	bins        map[string]bool
	stdinCalls  []string
	stdinData   []byte
	pasteCalled bool
	pasteCmd    string
	pasteArgs   []string
}

func (f *fakeRunner) LookPath(file string) (string, error) {
	if f.bins[file] {
		return "/usr/bin/" + file, nil
	}
	return "", errors.New("not found")
}

func (f *fakeRunner) RunWithStdin(_ context.Context, stdin []byte, name string, args ...string) error {
	f.stdinCalls = append(f.stdinCalls, strings.TrimSpace(name+" "+strings.Join(args, " ")))
	f.stdinData = append([]byte(nil), stdin...)
	return nil
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) error {
	f.pasteCalled = true
	f.pasteCmd = name
	f.pasteArgs = slices.Clone(args)
	return nil
}

func (f *fakeRunner) Getenv(key string) string {
	return f.env[key]
}

func TestClipboardWaylandAndFallbacks(t *testing.T) {
	// Wayland prefers wl-copy.
	fr := &fakeRunner{
		env:  map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
		bins: map[string]bool{"wl-copy": true, "xclip": true},
	}
	cb := NewClipboardBridge(false, fr)
	res, err := cb.Handle(context.Background(), "hello world", "copy")
	if err != nil {
		t.Fatalf("Handle wayland: %v", err)
	}
	if !res.Copied || res.Backend != "wl-copy" || string(fr.stdinData) != "hello world" {
		t.Fatalf("unexpected wayland result: %+v calls=%v", res, fr.stdinCalls)
	}

	// Fallback to xclip when wl-copy is missing.
	frX := &fakeRunner{
		env:  map[string]string{"DISPLAY": ":0"},
		bins: map[string]bool{"xclip": true, "xsel": true},
	}
	cbX := NewClipboardBridge(false, frX)
	res, err = cbX.Handle(context.Background(), "x11 text", "")
	if err != nil {
		t.Fatalf("Handle xclip: %v", err)
	}
	if res.Backend != "xclip" || frX.stdinCalls[0] != "xclip -selection clipboard" {
		t.Fatalf("unexpected xclip result: %+v calls=%v", res, frX.stdinCalls)
	}

	// Fallback to xsel when both wl-copy and xclip are missing.
	frS := &fakeRunner{
		bins: map[string]bool{"xsel": true},
	}
	cbS := NewClipboardBridge(false, frS)
	res, err = cbS.Handle(context.Background(), "xsel text", "copy")
	if err != nil {
		t.Fatalf("Handle xsel: %v", err)
	}
	if res.Backend != "xsel" || frS.stdinCalls[0] != "xsel --clipboard --input" {
		t.Fatalf("unexpected xsel result: %+v calls=%v", res, frS.stdinCalls)
	}
}

func TestClipboardValidation(t *testing.T) {
	fr := &fakeRunner{bins: map[string]bool{"xclip": true}}
	cb := NewClipboardBridge(false, fr)

	if _, err := cb.Handle(context.Background(), "   ", "copy"); err == nil {
		t.Fatalf("expected error on whitespace-only text")
	}
	if _, err := cb.Handle(context.Background(), string([]byte{0xff, 0xfe}), "copy"); err == nil {
		t.Fatalf("expected error on invalid UTF-8")
	}
	if _, err := cb.Handle(context.Background(), strings.Repeat("a", MaxTextBytes+1), "copy"); err == nil {
		t.Fatalf("expected error on text > 64KiB")
	}
	if _, err := cb.Handle(context.Background(), "ok", "invalid"); err == nil {
		t.Fatalf("expected error on unsupported mode")
	}
	if _, err := cb.Handle(context.Background(), strings.Repeat("a", MaxTextBytes), "copy"); err != nil {
		t.Fatalf("expected exact 64KiB text to pass, got: %v", err)
	}
}

func TestClipboardAllowPasteGuard(t *testing.T) {
	// Default allowPaste=false must never execute paste tool.
	frOff := &fakeRunner{
		env:  map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
		bins: map[string]bool{"wl-copy": true, "ydotool": true, "xdotool": true},
	}
	res, err := NewClipboardBridge(false, frOff).Handle(context.Background(), "prompt", "paste")
	if err != nil {
		t.Fatalf("Handle paste-off: %v", err)
	}
	if !res.Copied || res.Pasted || res.EffectiveMode != "copy" || frOff.pasteCalled {
		t.Fatalf("strict --allow-paste guard failed: res=%+v pasteCalled=%v", res, frOff.pasteCalled)
	}

	// allowPaste=true on Wayland executes ydotool.
	frWayland := &fakeRunner{
		env:  map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
		bins: map[string]bool{"wl-copy": true, "ydotool": true},
	}
	res, err = NewClipboardBridge(true, frWayland).Handle(context.Background(), "prompt", "paste")
	if err != nil {
		t.Fatalf("Handle paste-on wayland: %v", err)
	}
	if !res.Copied || !res.Pasted || res.EffectiveMode != "paste" || frWayland.pasteCmd != "ydotool" {
		t.Fatalf("unexpected wayland paste result: %+v cmd=%s", res, frWayland.pasteCmd)
	}

	// allowPaste=true on X11 executes xdotool.
	frX11 := &fakeRunner{
		env:  map[string]string{"DISPLAY": ":0"},
		bins: map[string]bool{"xclip": true, "xdotool": true},
	}
	res, err = NewClipboardBridge(true, frX11).Handle(context.Background(), "prompt", "paste")
	if err != nil {
		t.Fatalf("Handle paste-on x11: %v", err)
	}
	if !res.Copied || !res.Pasted || frX11.pasteCmd != "xdotool" {
		t.Fatalf("unexpected x11 paste result: %+v cmd=%s", res, frX11.pasteCmd)
	}
}

func TestClipboardPasteShiftMode(t *testing.T) {
	// Default allowPaste=false must block paste_shift too.
	frOff := &fakeRunner{
		env:  map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
		bins: map[string]bool{"wl-copy": true, "ydotool": true, "xdotool": true},
	}
	res, err := NewClipboardBridge(false, frOff).Handle(context.Background(), "prompt", "paste_shift")
	if err != nil {
		t.Fatalf("Handle paste_shift-off: %v", err)
	}
	if !res.Copied || res.Pasted || res.EffectiveMode != "copy" || frOff.pasteCalled {
		t.Fatalf("strict --allow-paste guard failed for paste_shift: res=%+v pasteCalled=%v", res, frOff.pasteCalled)
	}

	// allowPaste=true on Wayland executes ydotool with Ctrl+Shift+V keycodes.
	frWayland := &fakeRunner{
		env:  map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
		bins: map[string]bool{"wl-copy": true, "ydotool": true},
	}
	res, err = NewClipboardBridge(true, frWayland).Handle(context.Background(), "prompt", "paste_shift")
	if err != nil {
		t.Fatalf("Handle paste_shift wayland: %v", err)
	}
	wantWaylandArgs := []string{"key", "29:1", "42:1", "47:1", "47:0", "42:0", "29:0"}
	if !res.Copied || !res.Pasted || res.EffectiveMode != "paste_shift" || frWayland.pasteCmd != "ydotool" || !slices.Equal(frWayland.pasteArgs, wantWaylandArgs) {
		t.Fatalf("unexpected wayland paste_shift result: %+v cmd=%s args=%v", res, frWayland.pasteCmd, frWayland.pasteArgs)
	}

	// allowPaste=true on X11 executes xdotool with ctrl+shift+v.
	frX11 := &fakeRunner{
		env:  map[string]string{"DISPLAY": ":0"},
		bins: map[string]bool{"xclip": true, "xdotool": true},
	}
	res, err = NewClipboardBridge(true, frX11).Handle(context.Background(), "prompt", "paste_shift")
	if err != nil {
		t.Fatalf("Handle paste_shift x11: %v", err)
	}
	wantX11Args := []string{"key", "--clearmodifiers", "ctrl+shift+v"}
	if !res.Copied || !res.Pasted || res.EffectiveMode != "paste_shift" || frX11.pasteCmd != "xdotool" || !slices.Equal(frX11.pasteArgs, wantX11Args) {
		t.Fatalf("unexpected x11 paste_shift result: %+v cmd=%s args=%v", res, frX11.pasteCmd, frX11.pasteArgs)
	}
}
