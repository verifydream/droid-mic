//go:build smoke

package audio

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLivePipeWireSmoke(t *testing.T) {
	ctx := context.Background()
	sink := "droid_mic_smoke"
	bridge := NewPipeWireBridge(Config{
		SinkName:    sink,
		Description: "Droid_Mic_Smoke",
	})
	if err := bridge.Start(ctx); err != nil {
		t.Fatalf("bridge.Start: %v", err)
	}
	defer func() {
		if err := bridge.Close(); err != nil {
			t.Errorf("bridge.Close: %v", err)
		}
		out, _ := exec.Command("pactl", "list", "modules", "short").CombinedOutput()
		if strings.Contains(string(out), sink) {
			t.Errorf("orphan module left behind for %s:\n%s", sink, string(out))
		}
	}()

	// 1. Virtual source must appear in pactl list sources short.
	sourcesOut, err := exec.Command("pactl", "list", "sources", "short").CombinedOutput()
	if err != nil {
		t.Fatalf("pactl list sources short: %v", err)
	}
	if !strings.Contains(string(sourcesOut), sink) {
		t.Fatalf("virtual source %q not found in:\n%s", sink, string(sourcesOut))
	}
	t.Logf("virtual source active:\n%s", strings.TrimSpace(string(sourcesOut)))

	// 2. Capture from virtual source via parecord with low latency while feeding 440Hz sine via PipeWireBridge (pw-cat).
	pcmFile := filepath.Join(t.TempDir(), "smoke.pcm")
	recCmd := exec.Command("parecord", "--raw", "--rate=16000", "--channels=1", "--format=s16le", "--latency-msec=50", "-d", sink, pcmFile)
	if err := recCmd.Start(); err != nil {
		t.Fatalf("start parecord: %v", err)
	}

	// Give parecord a moment to attach.
	time.Sleep(150 * time.Millisecond)

	if linksOut, err := exec.Command("pw-link", "-l").CombinedOutput(); err == nil {
		t.Logf("active links:\n%s", strings.TrimSpace(string(linksOut)))
	}

	const sampleRate = 16000
	const chunkSamples = 320 // 20ms
	const numChunks = 60     // 1.2s
	chunk := make([]byte, chunkSamples*2)
	sampleIdx := 0
	for range numChunks {
		for i := range chunkSamples {
			v := math.Sin(2 * math.Pi * 440 * float64(sampleIdx) / sampleRate)
			s := int16(v * 16000)
			binary.LittleEndian.PutUint16(chunk[i*2:], uint16(s))
			sampleIdx++
		}
		bridge.WritePCM(chunk)
		time.Sleep(20 * time.Millisecond)
	}

	time.Sleep(200 * time.Millisecond)
	if err := recCmd.Process.Signal(os.Interrupt); err != nil {
		_ = recCmd.Process.Kill()
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- recCmd.Wait() }()
	select {
	case <-waitDone:
	case <-time.After(1 * time.Second):
		_ = recCmd.Process.Kill()
		<-waitDone
	}

	recorded, err := os.ReadFile(pcmFile)
	if err != nil {
		t.Fatalf("read recorded pcm: %v", err)
	}
	if len(recorded) < 1000 {
		t.Fatalf("recorded too little data: %d bytes", len(recorded))
	}

	var peak int16
	for i := 0; i+1 < len(recorded); i += 2 {
		s := int16(binary.LittleEndian.Uint16(recorded[i : i+2]))
		if s < 0 {
			s = -s
		}
		if s > peak {
			peak = s
		}
	}
	t.Logf("recorded %d bytes, peak amplitude = %d", len(recorded), peak)
	if peak < 1000 {
		t.Fatalf("recorded audio looks silent: peak=%d (want >= 1000)", peak)
	}
}
