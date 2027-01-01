package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"droid-mic/internal/auth"
	"droid-mic/internal/dictate"

	"github.com/coder/websocket"
)

type fakeAudio struct {
	mu     sync.Mutex
	frames [][]byte
	mutes  atomic.Int32
}

func (f *fakeAudio) WritePCM(pcm []byte) {
	cp := make([]byte, len(pcm))
	copy(cp, pcm)
	f.mu.Lock()
	f.frames = append(f.frames, cp)
	f.mu.Unlock()
}

func (f *fakeAudio) Mute() {
	f.mutes.Add(1)
}

func (f *fakeAudio) frameCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.frames)
}

type fakeDictate struct {
	lastText string
	lastMode string
}

func (f *fakeDictate) Handle(_ context.Context, text, mode string) (dictate.Result, error) {
	f.lastText = text
	f.lastMode = mode
	return dictate.Result{
		Copied:        true,
		Pasted:        false,
		Backend:       "wl-copy",
		EffectiveMode: "copy",
		Message:       "copied to clipboard",
	}, nil
}

func setupTestServer(t *testing.T, idle time.Duration) (*httptest.Server, *auth.Manager, *fakeAudio, *fakeDictate) {
	t.Helper()
	mgr, err := auth.NewManager()
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	aud := &fakeAudio{}
	dic := &fakeDictate{}
	srv := New(Config{
		Auth:        mgr,
		Audio:       aud,
		Dictate:     dic,
		AllowPaste:  false,
		IdleTimeout: idle,
	})
	ts := httptest.NewTLSServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, mgr, aud, dic
}

func pairClient(t *testing.T, ts *httptest.Server, token string) (*http.Client, []*http.Cookie) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	client := ts.Client()
	client.Jar = jar
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := client.Get(ts.URL + "/?t=" + token)
	if err != nil {
		t.Fatalf("pair GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("pair status = %d, want 302", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Fatalf("pair Location = %q, want /", loc)
	}
	return client, resp.Cookies()
}

func dialWS(t *testing.T, ts *httptest.Server, cookies []*http.Cookie, origin string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	wsURL := "wss" + strings.TrimPrefix(ts.URL, "https") + "/ws"
	hdr := http.Header{}
	if origin != "" {
		hdr.Set("Origin", origin)
	}
	for _, c := range cookies {
		hdr.Add("Cookie", c.Name+"="+c.Value)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPClient: ts.Client(),
		HTTPHeader: hdr,
	})
}

func readJSON(t *testing.T, conn *websocket.Conn) serverMsg {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("ws read: %v", err)
	}
	if typ != websocket.MessageText {
		t.Fatalf("got msg type %v, want text", typ)
	}
	var msg serverMsg
	if err := json.Unmarshal(data, &msg); err != nil {
		t.Fatalf("unmarshal serverMsg: %v", err)
	}
	return msg
}

func TestServerPairingAuthAndOriginChecks(t *testing.T) {
	ts, mgr, _, _ := setupTestServer(t, 10*time.Second)

	// Unauthenticated / returns 401.
	resp, err := ts.Client().Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET / = %d, want 401", resp.StatusCode)
	}

	// Unauthenticated /ws returns 401.
	if _, wsResp, err := dialWS(t, ts, nil, ts.URL); err == nil || wsResp == nil || wsResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /ws err=%v resp=%v, want 401", err, wsResp)
	}

	client, cookies := pairClient(t, ts, mgr.Token())

	// Paired client can fetch /.
	resp, err = client.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("authed GET /: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authed GET / = %d, want 200", resp.StatusCode)
	}

	// Bad Origin returns 403.
	if _, wsResp, err := dialWS(t, ts, cookies, "https://evil.example"); err == nil || wsResp == nil || wsResp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad origin /ws err=%v resp=%v, want 403", err, wsResp)
	}
}

func TestServerSingleClientLockAndProtocol(t *testing.T) {
	ts, mgr, aud, dic := setupTestServer(t, 10*time.Second)
	_, cookies := pairClient(t, ts, mgr.Token())

	conn1, _, err := dialWS(t, ts, cookies, ts.URL)
	if err != nil {
		t.Fatalf("dial conn1: %v", err)
	}
	status := readJSON(t, conn1)
	if status.Type != "status" || status.MicActive == nil || *status.MicActive {
		t.Fatalf("unexpected initial status: %+v", status)
	}

	// Second concurrent client must get 409 Conflict.
	if _, wsResp, err := dialWS(t, ts, cookies, ts.URL); err == nil || wsResp == nil || wsResp.StatusCode != http.StatusConflict {
		t.Fatalf("second client /ws err=%v resp=%v, want 409", err, wsResp)
	}

	ctx := context.Background()
	// Binary PCM while muted must be ignored.
	if err := conn1.Write(ctx, websocket.MessageBinary, make([]byte, 640)); err != nil {
		t.Fatalf("write muted pcm: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	if aud.frameCount() != 0 {
		t.Fatalf("expected 0 frames while muted, got %d", aud.frameCount())
	}

	// Start mic, send valid PCM + invalid odd/oversized PCM.
	_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_start"}`))
	st := readJSON(t, conn1)
	if st.MicActive == nil || !*st.MicActive {
		t.Fatalf("expected mic_active=true after mic_start, got %+v", st)
	}
	_ = conn1.Write(ctx, websocket.MessageBinary, make([]byte, 640))                 // valid
	_ = conn1.Write(ctx, websocket.MessageBinary, make([]byte, 641))                 // odd length -> ignored
	_ = conn1.Write(ctx, websocket.MessageBinary, make([]byte, MaxPCMFrameBytes+2))  // oversized -> ignored

	// Dictate message.
	_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"type":"dictate","text":"hello pc","mode":"copy"}`))
	ack := readJSON(t, conn1)
	if ack.Type != "dictate_ack" || ack.OK == nil || !*ack.OK || dic.lastText != "hello pc" {
		t.Fatalf("unexpected dictate_ack: %+v lastText=%q", ack, dic.lastText)
	}

	// Ping / pong.
	_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"type":"ping","ts":12345}`))
	pong := readJSON(t, conn1)
	if pong.Type != "pong" || pong.TS != 12345 {
		t.Fatalf("unexpected pong: %+v", pong)
	}

	if got := aud.frameCount(); got != 1 {
		t.Fatalf("audio frameCount = %d, want 1", got)
	}

	// Stop mic calls Mute().
	mutesBefore := aud.mutes.Load()
	_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_stop"}`))
	st = readJSON(t, conn1)
	if st.MicActive == nil || *st.MicActive {
		t.Fatalf("expected mic_active=false after mic_stop, got %+v", st)
	}
	if aud.mutes.Load() <= mutesBefore {
		t.Fatalf("expected Mute() to be called on mic_stop")
	}

	// Closing conn1 releases lock so conn2 can connect.
	_ = conn1.Close(websocket.StatusNormalClosure, "bye")
	deadline := time.Now().Add(2 * time.Second)
	var conn2 *websocket.Conn
	for time.Now().Before(deadline) {
		conn2, _, err = dialWS(t, ts, cookies, ts.URL)
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("expected conn2 to connect after conn1 closed: %v", err)
	}
	_ = conn2.Close(websocket.StatusNormalClosure, "done")
}

func TestServerIdleTimeoutMutesAndReleasesLock(t *testing.T) {
	ts, mgr, aud, _ := setupTestServer(t, 80*time.Millisecond)
	_, cookies := pairClient(t, ts, mgr.Token())

	conn1, _, err := dialWS(t, ts, cookies, ts.URL)
	if err != nil {
		t.Fatalf("dial conn1: %v", err)
	}
	_ = readJSON(t, conn1) // initial status
	_ = conn1.Write(context.Background(), websocket.MessageText, []byte(`{"type":"mic_start"}`))
	_ = readJSON(t, conn1) // mic_start status

	// Expect idle_timeout status within 1s.
	msg := readJSON(t, conn1)
	if msg.Type != "status" || msg.Reason != "idle_timeout" || msg.MicActive == nil || *msg.MicActive {
		t.Fatalf("expected idle_timeout mute status, got %+v", msg)
	}
	if aud.mutes.Load() == 0 {
		t.Fatalf("expected Mute() on idle timeout")
	}
	_ = conn1.CloseNow()

	// Lock should be released.
	deadline := time.Now().Add(2 * time.Second)
	var conn2 *websocket.Conn
	for time.Now().Before(deadline) {
		conn2, _, err = dialWS(t, ts, cookies, ts.URL)
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("expected lock released after idle timeout: %v", err)
	}
	_ = conn2.Close(websocket.StatusNormalClosure, "done")
}
