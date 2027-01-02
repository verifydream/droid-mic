package audio

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"
)

type recordedCall struct {
	name string
	args []string
}

type fakeProcess struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	closed  bool
	killed  bool
	waitErr error
	done    chan struct{}
}

func newFakeProcess() *fakeProcess {
	return &fakeProcess{done: make(chan struct{})}
}

func (p *fakeProcess) Stdin() io.WriteCloser { return &fakeWriteCloser{p: p} }
func (p *fakeProcess) Wait() error {
	<-p.done
	return p.waitErr
}
func (p *fakeProcess) Kill() error {
	p.mu.Lock()
	p.killed = true
	p.mu.Unlock()
	select {
	case <-p.done:
	default:
		close(p.done)
	}
	return nil
}
func (p *fakeProcess) bytes() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]byte, p.buf.Len())
	copy(out, p.buf.Bytes())
	return out
}

type fakeWriteCloser struct {
	p *fakeProcess
}

func (w *fakeWriteCloser) Write(b []byte) (int, error) {
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	if w.p.closed {
		return 0, io.ErrClosedPipe
	}
	return w.p.buf.Write(b)
}

func (w *fakeWriteCloser) Close() error {
	w.p.mu.Lock()
	w.p.closed = true
	w.p.mu.Unlock()
	select {
	case <-w.p.done:
	default:
		close(w.p.done)
	}
	return nil
}

type fakeRunner struct {
	mu         sync.Mutex
	bins       map[string]string
	runCalls   []recordedCall
	startCalls []recordedCall
	runFn      func(name string, args []string) ([]byte, error)
	startFn    func(name string, args []string) (Process, error)
}

func (r *fakeRunner) LookPath(file string) (string, error) {
	if p, ok := r.bins[file]; ok {
		return p, nil
	}
	return "", errors.New("not found")
}

func (r *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	r.runCalls = append(r.runCalls, recordedCall{name: name, args: slices.Clone(args)})
	fn := r.runFn
	r.mu.Unlock()
	if fn != nil {
		return fn(name, args)
	}
	return nil, nil
}

func (r *fakeRunner) Start(_ context.Context, name string, args ...string) (Process, error) {
	r.mu.Lock()
	r.startCalls = append(r.startCalls, recordedCall{name: name, args: slices.Clone(args)})
	fn := r.startFn
	r.mu.Unlock()
	if fn != nil {
		return fn(name, args)
	}
	return newFakeProcess(), nil
}

func TestJitterQueueDropOldestAndConcurrency(t *testing.T) {
	q := NewJitterQueue(3)
	q.Enqueue([]byte{1, 1})
	q.Enqueue([]byte{2, 2})
	q.Enqueue([]byte{3, 3})
	q.Enqueue([]byte{4, 4}) // drops {1,1}
	q.Enqueue([]byte{5, 5}) // drops {2,2}

	if got := q.Dropped(); got != 2 {
		t.Fatalf("dropped = %d, want 2", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, want := range []byte{3, 4, 5} {
		frame, ok := q.Dequeue(ctx)
		if !ok || frame[0] != want {
			t.Fatalf("got frame=%v ok=%v, want byte %d", frame, ok, want)
		}
	}

	// Concurrent stress for -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 200 {
			q.Enqueue([]byte{byte(i), 0})
		}
	}()
	go func() {
		defer wg.Done()
		c, ccancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer ccancel()
		for range 100 {
			_, _ = q.Dequeue(c)
		}
	}()
	wg.Wait()
	q.Close()
}

func TestPipeWireBridgeLifecyclePwCat(t *testing.T) {
	proc := newFakeProcess()
	runner := &fakeRunner{
		bins: map[string]string{
			"pw-cat":  "/usr/bin/pw-cat",
			"pw-link": "/usr/bin/pw-link",
		},
		runFn: func(name string, args []string) ([]byte, error) {
			if name == "pactl" && args[0] == "load-module" {
				return []byte("42\n"), nil
			}
			if name == "pw-link" && len(args) == 1 && args[0] == "-o" {
				return []byte("other:out\ntest_mic_feeder:output_MONO\n"), nil
			}
			if name == "pw-link" && len(args) == 1 && args[0] == "-i" {
				return []byte("other:in\ntest_mic:input_MONO\n"), nil
			}
			return nil, nil
		},
		startFn: func(name string, args []string) (Process, error) {
			return proc, nil
		},
	}

	bridge := NewPipeWireBridge(Config{
		SinkName:    "test_mic",
		Description: "Test_Virtual_Mic",
		Runner:      runner,
	})

	if err := bridge.Start(context.Background()); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	id, ok := bridge.ModuleID()
	if !ok || id != 42 {
		t.Fatalf("ModuleID = (%d, %v), want (42, true)", id, ok)
	}

	wantLoad := []string{
		"load-module", "module-null-sink",
		"media.class=Audio/Source/Virtual",
		"sink_name=test_mic",
		"sink_properties=node.description=Test_Virtual_Mic",
		"channel_map=mono",
	}
	if !slices.Equal(runner.runCalls[0].args, wantLoad) {
		t.Fatalf("load args = %v, want %v", runner.runCalls[0].args, wantLoad)
	}

	wantPwCat := []string{
		"--playback", "--raw", "--rate=16000", "--channels=1", "--channel-map=mono",
		"--format=s16", "--target=0", "--latency=40ms",
		"-P", `{"node.name":"test_mic_feeder","node.autoconnect":false}`,
		"-",
	}
	if runner.startCalls[0].name != "pw-cat" || !slices.Equal(runner.startCalls[0].args, wantPwCat) {
		t.Fatalf("streamer call = %s %v, want pw-cat %v", runner.startCalls[0].name, runner.startCalls[0].args, wantPwCat)
	}

	linked := false
	for _, call := range runner.runCalls {
		if call.name == "pw-link" && slices.Equal(call.args, []string{"test_mic_feeder:output_MONO", "test_mic:input_MONO"}) {
			linked = true
		}
	}
	if !linked {
		t.Fatalf("expected pw-link test_mic_feeder:output_MONO test_mic:input_MONO, got calls=%v", runner.runCalls)
	}

	pcm := []byte{0x10, 0x00, 0x20, 0x00}
	bridge.WritePCM(pcm)
	deadline := time.Now().Add(time.Second)
	for len(proc.bytes()) < len(pcm) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !bytes.Equal(proc.bytes(), pcm) {
		t.Fatalf("streamed pcm = %v, want %v", proc.bytes(), pcm)
	}

	// Idempotent Close: must unload module exactly once.
	if err := bridge.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := bridge.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}

	unloadCount := 0
	for _, call := range runner.runCalls {
		if call.name == "pactl" && len(call.args) == 2 && call.args[0] == "unload-module" && call.args[1] == "42" {
			unloadCount++
		}
	}
	if unloadCount != 1 {
		t.Fatalf("unload-module count = %d, want 1", unloadCount)
	}
}

func TestPipeWireBridgePacatFallbackAndCleanupOnStartError(t *testing.T) {
	runner := &fakeRunner{
		bins: map[string]string{"pacat": "/usr/bin/pacat"},
		runFn: func(name string, args []string) ([]byte, error) {
			if args[0] == "load-module" {
				return []byte("99\n"), nil
			}
			return nil, nil
		},
		startFn: func(name string, args []string) (Process, error) {
			return nil, errors.New("boom")
		},
	}

	bridge := NewPipeWireBridge(Config{SinkName: "droid_mic", Runner: runner})
	err := bridge.Start(context.Background())
	if err == nil {
		t.Fatalf("expected error when streamer fails to start")
	}
	wantPacat := []string{"--raw", "--rate=16000", "--channels=1", "--format=s16le", "-d", "droid_mic"}
	if runner.startCalls[0].name != "pacat" || !slices.Equal(runner.startCalls[0].args, wantPacat) {
		t.Fatalf("fallback call = %s %v, want pacat %v", runner.startCalls[0].name, runner.startCalls[0].args, wantPacat)
	}
	if len(runner.runCalls) != 2 || runner.runCalls[1].args[0] != "unload-module" || runner.runCalls[1].args[1] != "99" {
		t.Fatalf("expected unload-module 99 on start failure, got calls=%v", runner.runCalls)
	}
}

func TestPipeWireBridgeCleanupOnPwLinkError(t *testing.T) {
	proc := newFakeProcess()
	runner := &fakeRunner{
		bins: map[string]string{
			"pw-cat":  "/usr/bin/pw-cat",
			"pw-link": "/usr/bin/pw-link",
		},
		runFn: func(name string, args []string) ([]byte, error) {
			if name == "pactl" && args[0] == "load-module" {
				return []byte("77\n"), nil
			}
			if name == "pw-link" && len(args) == 1 && args[0] == "-o" {
				return []byte("droid_mic_feeder:output_MONO\n"), nil
			}
			if name == "pw-link" && len(args) == 1 && args[0] == "-i" {
				return []byte("droid_mic:input_MONO\n"), nil
			}
			if name == "pw-link" && len(args) == 2 {
				return []byte("link failed"), errors.New("exit 1")
			}
			return nil, nil
		},
		startFn: func(name string, args []string) (Process, error) {
			return proc, nil
		},
	}

	bridge := NewPipeWireBridge(Config{SinkName: "droid_mic", Runner: runner})
	if err := bridge.Start(context.Background()); err == nil {
		t.Fatalf("expected error when pw-link fails")
	}

	proc.mu.Lock()
	killed := proc.killed
	proc.mu.Unlock()
	if !killed {
		t.Fatalf("expected pw-cat process to be killed on pw-link error")
	}

	unloaded := false
	for _, call := range runner.runCalls {
		if call.name == "pactl" && slices.Equal(call.args, []string{"unload-module", "77"}) {
			unloaded = true
		}
	}
	if !unloaded {
		t.Fatalf("expected unload-module 77 on pw-link error, got calls=%v", runner.runCalls)
	}
}

func TestPipeWireBridgePromoteDefaultSourceIfNeeded(t *testing.T) {
	tests := []struct {
		name        string
		defaultSrc  string
		wantPromote bool
	}{
		{"promotes when default is monitor", "alsa_output.pci-0000_00_1b.0.analog-stereo.monitor\n", true},
		{"promotes when default is empty", "\n", true},
		{"keeps existing physical mic", "alsa_input.usb-Blue_Microphones.analog-stereo\n", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			proc := newFakeProcess()
			runner := &fakeRunner{
				bins: map[string]string{
					"pw-cat":  "/usr/bin/pw-cat",
					"pw-link": "/usr/bin/pw-link",
				},
				runFn: func(name string, args []string) ([]byte, error) {
					if name == "pactl" && len(args) > 0 {
						switch args[0] {
						case "load-module":
							return []byte("12\n"), nil
						case "get-default-source":
							return []byte(tc.defaultSrc), nil
						}
					}
					if name == "pw-link" && len(args) == 1 && args[0] == "-o" {
						return []byte("droid_mic_feeder:output_MONO\n"), nil
					}
					if name == "pw-link" && len(args) == 1 && args[0] == "-i" {
						return []byte("droid_mic:input_MONO\n"), nil
					}
					return nil, nil
				},
				startFn: func(name string, args []string) (Process, error) {
					return proc, nil
				},
			}

			bridge := NewPipeWireBridge(Config{SinkName: "droid_mic", Runner: runner})
			if err := bridge.Start(context.Background()); err != nil {
				t.Fatalf("Start failed: %v", err)
			}
			t.Cleanup(func() { _ = bridge.Close() })

			promoted := false
			for _, call := range runner.runCalls {
				if call.name == "pactl" && slices.Equal(call.args, []string{"set-default-source", "droid_mic"}) {
					promoted = true
				}
			}
			if promoted != tc.wantPromote {
				t.Fatalf("promoted=%v, want %v (calls=%v)", promoted, tc.wantPromote, runner.runCalls)
			}
		})
	}
}
