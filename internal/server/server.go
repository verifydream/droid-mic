package server

import (
	"context"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"droid-mic/internal/auth"
	"droid-mic/internal/dictate"
	"droid-mic/web"

	"github.com/coder/websocket"
)

const (
	// MaxPCMFrameBytes caps each binary PCM WebSocket frame at 8192 bytes.
	MaxPCMFrameBytes = 8192
	// DefaultIdleTimeout mutes and disconnects an inactive client after 10 minutes.
	DefaultIdleTimeout = 10 * time.Minute
	maxWSMessageBytes  = 128 * 1024
)

// AudioSink receives validated 16kHz mono s16le PCM frames from the active client.
type AudioSink interface {
	WritePCM(pcm []byte)
	Mute()
}

// DictateHandler processes Quick Dictate clipboard requests.
type DictateHandler interface {
	Handle(ctx context.Context, text, mode string) (dictate.Result, error)
}

// Config configures Server.
type Config struct {
	Auth        *auth.Manager
	Audio       AudioSink
	Dictate     DictateHandler
	AllowPaste  bool
	IdleTimeout time.Duration
	Logger      *log.Logger
	Assets      fs.FS
}

// Server serves the embedded PWA and handles the authenticated WebSocket wire protocol.
type Server struct {
	auth        *auth.Manager
	audio       AudioSink
	dictate     DictateHandler
	allowPaste  bool
	idleTimeout time.Duration
	logger      *log.Logger
	assets      fs.FS

	clientActive atomic.Bool
	mux          *http.ServeMux
}

type clientMsg struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	Mode string `json:"mode,omitempty"`
	TS   int64  `json:"ts,omitempty"`
}

type serverMsg struct {
	Type           string `json:"type"`
	MicActive      *bool  `json:"mic_active,omitempty"`
	AllowPaste     *bool  `json:"allow_paste,omitempty"`
	IdleTimeoutSec int    `json:"idle_timeout_sec,omitempty"`
	Reason         string `json:"reason,omitempty"`
	OK             *bool  `json:"ok,omitempty"`
	Copied         bool   `json:"copied,omitempty"`
	Pasted         bool   `json:"pasted,omitempty"`
	EffectiveMode  string `json:"effective_mode,omitempty"`
	Backend        string `json:"backend,omitempty"`
	Message        string `json:"message,omitempty"`
	Error          string `json:"error,omitempty"`
	TS             int64  `json:"ts,omitempty"`
}

// New constructs a Server with all HTTP and WebSocket routes registered.
func New(cfg Config) *Server {
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = DefaultIdleTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	if cfg.Assets == nil {
		cfg.Assets = web.Assets
	}

	s := &Server{
		auth:        cfg.Auth,
		audio:       cfg.Audio,
		dictate:     cfg.Dictate,
		allowPaste:  cfg.AllowPaste,
		idleTimeout: cfg.IdleTimeout,
		logger:      cfg.Logger,
		assets:      cfg.Assets,
		mux:         http.NewServeMux(),
	}

	s.mux.HandleFunc("/", s.handleRoot)
	s.mux.HandleFunc("/manifest.json", s.serveAsset("manifest.json", "application/manifest+json; charset=utf-8"))
	s.mux.HandleFunc("/style.css", s.serveAsset("style.css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app.js", s.serveAsset("app.js", "application/javascript; charset=utf-8"))
	s.mux.HandleFunc("/pcm-worklet.js", s.serveAsset("pcm-worklet.js", "application/javascript; charset=utf-8"))
	s.mux.HandleFunc("/ws", s.handleWS)
	return s
}

// Handler returns the underlying http.Handler.
func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Has("t") {
		if s.auth.VerifyToken(r.URL.Query().Get("t")) {
			s.logger.Printf("paired client from %s", r.RemoteAddr)
		} else {
			s.logger.Printf("rejected invalid pairing token from %s", r.RemoteAddr)
		}
		s.auth.HandlePairing(w, r)
		return
	}
	if !s.auth.ValidateRequest(r) {
		_, cookieErr := r.Cookie(auth.SessionCookieName)
		s.logger.Printf("unauthorized GET / from %s (has_cookie=%v)", r.RemoteAddr, cookieErr == nil)
		http.Error(w, "unauthorized: scan the pairing QR code printed in the terminal", http.StatusUnauthorized)
		return
	}
	data, err := fs.ReadFile(s.assets, "index.html")
	if err != nil {
		http.Error(w, "missing index.html", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (s *Server) serveAsset(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		data, err := fs.ReadFile(s.assets, name)
		if err != nil {
			http.NotFound(w, nil)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
	}
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if !s.auth.ValidateRequest(r) {
		s.logger.Printf("unauthorized /ws from %s", r.RemoteAddr)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !auth.ValidateOrigin(r) {
		s.logger.Printf("forbidden origin /ws from %s (origin=%q host=%q)", r.RemoteAddr, r.Header.Get("Origin"), r.Host)
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	if !s.clientActive.CompareAndSwap(false, true) {
		http.Error(w, "another client is already connected", http.StatusConflict)
		return
	}
	defer func() {
		if s.audio != nil {
			s.audio.Mute()
		}
		s.clientActive.Store(false)
	}()

	// Origin has already been strictly validated against r.Host and scheme above.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		s.logger.Printf("websocket accept error: %v", err)
		return
	}
	defer func() {
		s.logger.Printf("client disconnected from %s", r.RemoteAddr)
		conn.CloseNow()
	}()
	s.logger.Printf("client connected from %s", r.RemoteAddr)
	conn.SetReadLimit(maxWSMessageBytes)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var writeMu sync.Mutex
	send := func(msg serverMsg) error {
		b, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
		defer wcancel()
		return conn.Write(wctx, websocket.MessageText, b)
	}

	var micActive atomic.Bool
	sendStatus := func(reason string) {
		active := micActive.Load()
		allow := s.allowPaste
		_ = send(serverMsg{
			Type:           "status",
			MicActive:      &active,
			AllowPaste:     &allow,
			IdleTimeoutSec: int(s.idleTimeout.Seconds()),
			Reason:         reason,
		})
	}

	sendStatus("connected")

	idleReset := make(chan struct{}, 1)
	touchIdle := func() {
		select {
		case idleReset <- struct{}{}:
		default:
		}
	}

	timerDone := make(chan struct{})
	go func() {
		defer close(timerDone)
		timer := time.NewTimer(s.idleTimeout)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-idleReset:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(s.idleTimeout)
			case <-timer.C:
				micActive.Store(false)
				if s.audio != nil {
					s.audio.Mute()
				}
				sendStatus("idle_timeout")
				_ = conn.Close(websocket.StatusNormalClosure, "idle timeout")
				cancel()
				return
			}
		}
	}()
	defer func() {
		cancel()
		<-timerDone
	}()

	for {
		msgType, data, err := conn.Read(ctx)
		if err != nil {
			return
		}

		switch msgType {
		case websocket.MessageBinary:
			if !micActive.Load() {
				continue
			}
			if len(data) == 0 || len(data)%2 != 0 || len(data) > MaxPCMFrameBytes {
				continue
			}
			touchIdle()
			if s.audio != nil {
				s.audio.WritePCM(data)
			}

		case websocket.MessageText:
			var msg clientMsg
			if err := json.Unmarshal(data, &msg); err != nil {
				continue
			}
			switch msg.Type {
			case "ping":
				// Ping does not reset idle timer so abandoned tabs still mute and unlock.
				_ = send(serverMsg{Type: "pong", TS: msg.TS})

			case "mic_start":
				touchIdle()
				micActive.Store(true)
				sendStatus("mic_start")

			case "mic_stop":
				touchIdle()
				micActive.Store(false)
				if s.audio != nil {
					s.audio.Mute()
				}
				sendStatus("mic_stop")

			case "dictate":
				touchIdle()
				s.handleDictate(ctx, msg, send)
			}
		}
	}
}

func (s *Server) handleDictate(ctx context.Context, msg clientMsg, send func(serverMsg) error) {
	okVal := false
	if s.dictate == nil {
		_ = send(serverMsg{
			Type:  "dictate_ack",
			OK:    &okVal,
			Error: "dictate handler unavailable",
		})
		return
	}

	res, err := s.dictate.Handle(ctx, msg.Text, msg.Mode)
	if err != nil {
		_ = send(serverMsg{
			Type:  "dictate_ack",
			OK:    &okVal,
			Error: err.Error(),
		})
		return
	}

	okVal = true
	_ = send(serverMsg{
		Type:          "dictate_ack",
		OK:            &okVal,
		Copied:        res.Copied,
		Pasted:        res.Pasted,
		EffectiveMode: res.EffectiveMode,
		Backend:       res.Backend,
		Message:       res.Message,
	})
}
