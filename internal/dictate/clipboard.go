package dictate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"unicode/utf8"
)

// MaxTextBytes caps Quick Dictate payloads at 64 KiB.
const MaxTextBytes = 64 * 1024

// Runner abstracts clipboard/paste command execution and env lookups for testing.
type Runner interface {
	LookPath(file string) (string, error)
	RunWithStdin(ctx context.Context, stdin []byte, name string, args ...string) error
	Run(ctx context.Context, name string, args ...string) error
	Getenv(key string) string
}

// ExecRunner invokes real OS commands.
// RunWithStdin intentionally leaves Stdout/Stderr nil so wl-copy/xclip do not hang
// waiting for inherited pipes held open by their background selection daemon.
type ExecRunner struct{}

func (ExecRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

func (ExecRunner) RunWithStdin(ctx context.Context, stdin []byte, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run()
}

func (ExecRunner) Run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run()
}

func (ExecRunner) Getenv(key string) string {
	return os.Getenv(key)
}

// Result describes the outcome of a Quick Dictate request.
type Result struct {
	Copied        bool   `json:"copied"`
	Pasted        bool   `json:"pasted"`
	Backend       string `json:"backend,omitempty"`
	EffectiveMode string `json:"effective_mode"`
	Message       string `json:"message,omitempty"`
}

// ClipboardBridge copies dictated UTF-8 text to the system clipboard and optionally pastes it.
type ClipboardBridge struct {
	allowPaste bool
	runner     Runner
}

// NewClipboardBridge creates a ClipboardBridge with strict allowPaste guard (default false).
func NewClipboardBridge(allowPaste bool, runner Runner) *ClipboardBridge {
	if runner == nil {
		runner = ExecRunner{}
	}
	return &ClipboardBridge{
		allowPaste: allowPaste,
		runner:     runner,
	}
}

// AllowPaste reports whether simulated paste is enabled.
func (c *ClipboardBridge) AllowPaste() bool {
	return c.allowPaste
}

// Handle validates text/mode, copies to clipboard, and pastes only when allowPaste is true.
func (c *ClipboardBridge) Handle(ctx context.Context, text, mode string) (Result, error) {
	if len(text) > MaxTextBytes {
		return Result{}, fmt.Errorf("text exceeds maximum size of %d bytes", MaxTextBytes)
	}
	if !utf8.ValidString(text) {
		return Result{}, errors.New("text must be valid UTF-8")
	}
	if strings.TrimSpace(text) == "" {
		return Result{}, errors.New("text cannot be empty")
	}

	normalizedMode := strings.ToLower(strings.TrimSpace(mode))
	if normalizedMode == "" {
		normalizedMode = "copy"
	}
	if normalizedMode != "copy" && normalizedMode != "paste" && normalizedMode != "paste_shift" {
		return Result{}, fmt.Errorf("unsupported dictate mode %q", mode)
	}

	backend, args, err := c.selectClipboardTool()
	if err != nil {
		return Result{}, err
	}
	if err := c.runner.RunWithStdin(ctx, []byte(text), backend, args...); err != nil {
		return Result{}, fmt.Errorf("copy via %s failed: %w", backend, err)
	}

	res := Result{
		Copied:        true,
		Pasted:        false,
		Backend:       backend,
		EffectiveMode: "copy",
		Message:       "copied to clipboard",
	}

	if normalizedMode != "paste" && normalizedMode != "paste_shift" {
		return res, nil
	}
	if !c.allowPaste {
		res.Message = "auto-paste disabled (--allow-paste is off)"
		return res, nil
	}

	useShift := normalizedMode == "paste_shift"
	pasteTool, pasteArgs, ok := c.selectPasteTool(useShift)
	if !ok {
		res.Message = "copied to clipboard (no ydotool/xdotool available for paste)"
		return res, nil
	}
	if err := c.runner.Run(ctx, pasteTool, pasteArgs...); err != nil {
		res.Message = fmt.Sprintf("copied to clipboard (paste via %s failed: %v)", pasteTool, err)
		return res, nil
	}

	res.Pasted = true
	res.EffectiveMode = normalizedMode
	if useShift {
		res.Message = "copied and pasted (Ctrl+Shift+V)"
	} else {
		res.Message = "copied and pasted"
	}
	return res, nil
}

func (c *ClipboardBridge) selectClipboardTool() (string, []string, error) {
	if c.runner.Getenv("WAYLAND_DISPLAY") != "" {
		if _, err := c.runner.LookPath("wl-copy"); err == nil {
			return "wl-copy", nil, nil
		}
	}
	if _, err := c.runner.LookPath("xclip"); err == nil {
		return "xclip", []string{"-selection", "clipboard"}, nil
	}
	if _, err := c.runner.LookPath("xsel"); err == nil {
		return "xsel", []string{"--clipboard", "--input"}, nil
	}
	return "", nil, errors.New("no clipboard tool found (install wl-copy, xclip, or xsel)")
}

func (c *ClipboardBridge) selectPasteTool(useShift bool) (string, []string, bool) {
	if c.runner.Getenv("WAYLAND_DISPLAY") != "" {
		if _, err := c.runner.LookPath("ydotool"); err == nil {
			if useShift {
				return "ydotool", []string{"key", "29:1", "42:1", "47:1", "47:0", "42:0", "29:0"}, true
			}
			return "ydotool", []string{"key", "29:1", "47:1", "47:0", "29:0"}, true
		}
	}
	if _, err := c.runner.LookPath("xdotool"); err == nil {
		if useShift {
			return "xdotool", []string{"key", "--clearmodifiers", "ctrl+shift+v"}, true
		}
		return "xdotool", []string{"key", "--clearmodifiers", "ctrl+v"}, true
	}
	return "", nil, false
}
