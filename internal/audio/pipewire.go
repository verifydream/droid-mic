package audio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultSinkName is the default PipeWire virtual source sink name.
	DefaultSinkName = "droid_mic"
	// DefaultDescription is the default human-readable node description.
	DefaultDescription = "Droid_Wireless_Mic"
	// DefaultQueueCapacity holds ~120ms of 20ms PCM frames.
	DefaultQueueCapacity = 6
)

// Process abstracts a running audio streamer subprocess (pw-cat or pacat).
type Process interface {
	Stdin() io.WriteCloser
	Wait() error
	Kill() error
}

// Runner abstracts external command execution for unit-testable mocking.
type Runner interface {
	LookPath(file string) (string, error)
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	Start(ctx context.Context, name string, args ...string) (Process, error)
}

// ExecRunner executes real system commands via os/exec.
type ExecRunner struct{}

func (ExecRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func (ExecRunner) Start(ctx context.Context, name string, args ...string) (Process, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open stdin pipe for %s: %w", name, err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	return &execProcess{cmd: cmd, stdin: stdin}, nil
}

type execProcess struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
}

func (p *execProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *execProcess) Wait() error           { return p.cmd.Wait() }
func (p *execProcess) Kill() error {
	if p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Kill()
}

// JitterQueue is a bounded drop-oldest PCM frame queue to prevent latency buildup.
type JitterQueue struct {
	mu      sync.Mutex
	cap     int
	items   [][]byte
	closed  bool
	dropped atomic.Uint64
	notify  chan struct{}
}

// NewJitterQueue creates a JitterQueue with the given frame capacity.
func NewJitterQueue(capacity int) *JitterQueue {
	if capacity <= 0 {
		capacity = DefaultQueueCapacity
	}
	return &JitterQueue{
		cap:    capacity,
		notify: make(chan struct{}, 1),
	}
}

// Enqueue copies frame into the queue, dropping the oldest frame when full.
func (q *JitterQueue) Enqueue(frame []byte) {
	if len(frame) == 0 {
		return
	}
	cp := make([]byte, len(frame))
	copy(cp, frame)

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	if len(q.items) >= q.cap {
		q.items = q.items[1:]
		q.dropped.Add(1)
	}
	q.items = append(q.items, cp)
	q.mu.Unlock()

	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// Dequeue pops the oldest frame or blocks until one arrives, ctx ends, or Close is called.
func (q *JitterQueue) Dequeue(ctx context.Context) ([]byte, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			frame := q.items[0]
			q.items = q.items[1:]
			q.mu.Unlock()
			return frame, true
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return nil, false
		}

		select {
		case <-q.notify:
		case <-ctx.Done():
			return nil, false
		}
	}
}

// Clear discards all queued frames immediately (used on mute).
func (q *JitterQueue) Clear() {
	q.mu.Lock()
	q.items = nil
	q.mu.Unlock()
}

// Close marks the queue closed and wakes any blocked Dequeue caller.
func (q *JitterQueue) Close() {
	q.mu.Lock()
	q.closed = true
	q.items = nil
	q.mu.Unlock()

	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// Dropped returns the total count of frames dropped due to queue overflow.
func (q *JitterQueue) Dropped() uint64 {
	return q.dropped.Load()
}

// Config configures PipeWireBridge.
type Config struct {
	SinkName      string
	Description   string
	QueueCapacity int
	Runner        Runner
	Logger        *log.Logger
}

// PipeWireBridge manages a PipeWire Audio/Source/Virtual module and PCM feeder subprocess.
type PipeWireBridge struct {
	sinkName    string
	description string
	runner      Runner
	logger      *log.Logger
	queue       *JitterQueue

	mu        sync.Mutex
	moduleID  int
	hasModule bool
	proc      Process
	pumpDone  chan struct{}
	cancel    context.CancelFunc
	closed    bool

	closeOnce sync.Once
	closeErr  error
}

// NewPipeWireBridge constructs a PipeWireBridge with sane defaults.
func NewPipeWireBridge(cfg Config) *PipeWireBridge {
	if cfg.SinkName == "" {
		cfg.SinkName = DefaultSinkName
	}
	if cfg.Description == "" {
		cfg.Description = DefaultDescription
	}
	if cfg.QueueCapacity <= 0 {
		cfg.QueueCapacity = DefaultQueueCapacity
	}
	if cfg.Runner == nil {
		cfg.Runner = ExecRunner{}
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	return &PipeWireBridge{
		sinkName:    cfg.SinkName,
		description: cfg.Description,
		runner:      cfg.Runner,
		logger:      cfg.Logger,
		queue:       NewJitterQueue(cfg.QueueCapacity),
	}
}

// Start creates the PipeWire virtual source module and launches pw-cat (or pacat fallback).
func (b *PipeWireBridge) Start(ctx context.Context) error {
	loadArgs := []string{
		"load-module",
		"module-null-sink",
		"media.class=Audio/Source/Virtual",
		"sink_name=" + b.sinkName,
		"sink_properties=node.description=" + b.description,
		"channel_map=mono",
	}

	out, err := b.runner.Run(ctx, "pactl", loadArgs...)
	if err != nil {
		return fmt.Errorf("pactl load-module failed: %w: %s", err, strings.TrimSpace(string(out)))
	}

	modID, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return fmt.Errorf("parse pactl module id from %q: %w", strings.TrimSpace(string(out)), err)
	}

	streamerName, streamerArgs, feederName, err := b.selectStreamer()
	if err != nil {
		_ = b.unloadModule(modID)
		return err
	}

	procCtx, cancel := context.WithCancel(context.Background())
	proc, err := b.runner.Start(procCtx, streamerName, streamerArgs...)
	if err != nil {
		cancel()
		_ = b.unloadModule(modID)
		return fmt.Errorf("start audio streamer %s: %w", streamerName, err)
	}

	if feederName != "" {
		if err := b.linkFeeder(ctx, feederName); err != nil {
			cancel()
			_ = proc.Stdin().Close()
			_ = proc.Kill()
			_ = proc.Wait()
			_ = b.unloadModule(modID)
			return err
		}
	}

	b.promoteDefaultSourceIfNeeded(ctx)

	pumpDone := make(chan struct{})
	b.mu.Lock()
	b.moduleID = modID
	b.hasModule = true
	b.proc = proc
	b.cancel = cancel
	b.pumpDone = pumpDone
	b.mu.Unlock()

	go b.pumpLoop(procCtx, proc.Stdin(), pumpDone)
	return nil
}

func (b *PipeWireBridge) selectStreamer() (string, []string, string, error) {
	if _, err := b.runner.LookPath("pw-cat"); err == nil {
		if _, err := b.runner.LookPath("pw-link"); err != nil {
			return "", nil, "", errors.New("pw-link not found in PATH (required with pw-cat to route to Audio/Source/Virtual)")
		}
		feederName := b.sinkName + "_feeder"
		props := fmt.Sprintf(`{"node.name":%q,"node.autoconnect":false}`, feederName)
		// --raw is required so pw-cat reads raw PCM from stdin "-" instead of passing it to libsndfile
		// (required on PipeWire 1.6+, compatible with 1.0.5+).
		// --target=0 and node.autoconnect=false prevent WirePlumber from routing to default speakers;
		// linkFeeder explicitly links feeder output_MONO -> virtual source input_MONO via pw-link.
		return "pw-cat", []string{
			"--playback",
			"--raw",
			"--rate=16000",
			"--channels=1",
			"--channel-map=mono",
			"--format=s16",
			"--target=0",
			"--latency=40ms",
			"-P", props,
			"-",
		}, feederName, nil
	}
	if _, err := b.runner.LookPath("pacat"); err == nil {
		return "pacat", []string{
			"--raw",
			"--rate=16000",
			"--channels=1",
			"--format=s16le",
			"-d", b.sinkName,
		}, "", nil
	}
	return "", nil, "", errors.New("neither pw-cat nor pacat found in PATH")
}

func (b *PipeWireBridge) linkFeeder(ctx context.Context, feederName string) error {
	deadline := time.Now().Add(2 * time.Second)
	var outPort, inPort string
	for {
		if outPort == "" {
			if out, err := b.runner.Run(ctx, "pw-link", "-o"); err == nil {
				outPort = findPortWithPrefix(string(out), feederName+":")
			}
		}
		if inPort == "" {
			if out, err := b.runner.Run(ctx, "pw-link", "-i"); err == nil {
				inPort = findPortWithPrefix(string(out), b.sinkName+":")
			}
		}
		if outPort != "" && inPort != "" {
			if out, err := b.runner.Run(ctx, "pw-link", outPort, inPort); err != nil {
				return fmt.Errorf("pw-link %s -> %s failed: %w: %s", outPort, inPort, err, strings.TrimSpace(string(out)))
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for PipeWire ports (out=%q in=%q)", outPort, inPort)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("context cancelled while waiting for PipeWire ports: %w", ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func findPortWithPrefix(output, prefix string) string {
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, prefix) {
			return trimmed
		}
	}
	return ""
}

func (b *PipeWireBridge) pumpLoop(ctx context.Context, w io.WriteCloser, done chan struct{}) {
	defer close(done)
	for {
		frame, ok := b.queue.Dequeue(ctx)
		if !ok {
			return
		}
		if _, err := w.Write(frame); err != nil {
			if ctx.Err() == nil {
				b.logger.Printf("audio streamer write error: %v", err)
			}
			return
		}
	}
}

// WritePCM enqueues a raw 16kHz mono s16le PCM frame into the jitter queue.
func (b *PipeWireBridge) WritePCM(pcm []byte) {
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return
	}
	b.queue.Enqueue(pcm)
}

// Mute clears queued audio frames immediately.
func (b *PipeWireBridge) Mute() {
	b.queue.Clear()
}

// ModuleID returns the loaded PipeWire module ID, if active.
func (b *PipeWireBridge) ModuleID() (int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.moduleID, b.hasModule
}

// DroppedFrames returns the number of PCM frames dropped due to jitter queue overflow.
func (b *PipeWireBridge) DroppedFrames() uint64 {
	return b.queue.Dropped()
}

// Close idempotently stops the audio streamer process and unloads the PipeWire module.
func (b *PipeWireBridge) Close() error {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		proc := b.proc
		cancel := b.cancel
		pumpDone := b.pumpDone
		modID := b.moduleID
		hasModule := b.hasModule
		b.mu.Unlock()

		b.queue.Close()
		if cancel != nil {
			cancel()
		}
		if proc != nil {
			_ = proc.Stdin().Close()
			if pumpDone != nil {
				<-pumpDone
			}
			waitDone := make(chan error, 1)
			go func() {
				waitDone <- proc.Wait()
			}()
			select {
			case <-waitDone:
			case <-time.After(500 * time.Millisecond):
				_ = proc.Kill()
				<-waitDone
			}
		} else if pumpDone != nil {
			<-pumpDone
		}

		if hasModule {
			if err := b.unloadModule(modID); err != nil {
				b.closeErr = err
			}
		}
	})
	return b.closeErr
}

func (b *PipeWireBridge) unloadModule(modID int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := b.runner.Run(ctx, "pactl", "unload-module", strconv.Itoa(modID))
	if err != nil {
		return fmt.Errorf("pactl unload-module %d failed: %w: %s", modID, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// promoteDefaultSourceIfNeeded selects the virtual mic as default source when no physical
// microphone is active (i.e., default source is empty or points to a *.monitor stream).
// Without this, GNOME Settings hides the Input section and shows "No Input Devices".
func (b *PipeWireBridge) promoteDefaultSourceIfNeeded(ctx context.Context) {
	out, err := b.runner.Run(ctx, "pactl", "get-default-source")
	if err != nil {
		return
	}
	current := strings.TrimSpace(string(out))
	if current != "" && !strings.HasSuffix(current, ".monitor") {
		return
	}
	if setOut, err := b.runner.Run(ctx, "pactl", "set-default-source", b.sinkName); err != nil {
		b.logger.Printf("warning: failed to set default source to %q: %v: %s", b.sinkName, err, strings.TrimSpace(string(setOut)))
	}
}
