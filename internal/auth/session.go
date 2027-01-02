package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

const (
	// SessionCookieName is the HttpOnly session cookie issued after pairing token exchange.
	SessionCookieName = "droid_mic_session"
	tokenBytes        = 32 // 256-bit ephemeral token & session IDs
)

// Manager manages the ephemeral pairing token and active authenticated sessions.
type Manager struct {
	pairingToken string

	mu       sync.RWMutex
	sessions []string
}

// NewManager creates a Manager with a fresh 256-bit crypto/rand pairing token.
func NewManager() (*Manager, error) {
	token, err := randomToken()
	if err != nil {
		return nil, fmt.Errorf("generate pairing token: %w", err)
	}
	return &Manager{
		pairingToken: token,
	}, nil
}

func randomToken() (string, error) {
	buf := make([]byte, tokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// Token returns the current ephemeral pairing token.
func (m *Manager) Token() string {
	return m.pairingToken
}

// VerifyToken checks candidate against the ephemeral pairing token in constant time.
func (m *Manager) VerifyToken(candidate string) bool {
	if candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(m.pairingToken)) == 1
}

// HandlePairing validates ?t=<token>, mints a random session cookie, and redirects 302 to /.
func (m *Manager) HandlePairing(w http.ResponseWriter, r *http.Request) {
	candidate := r.URL.Query().Get("t")
	if !m.VerifyToken(candidate) {
		http.Error(w, "invalid pairing token", http.StatusUnauthorized)
		return
	}

	sid, err := randomToken()
	if err != nil {
		http.Error(w, "failed to create session", http.StatusInternalServerError)
		return
	}

	m.mu.Lock()
	m.sessions = append(m.sessions, sid)
	m.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		// SameSite=Lax allows top-level GET redirects from Android QR scanners while /ws
		// enforces strict ValidateOrigin and cross-site POST/fetch/WS remain blocked.
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/", http.StatusFound)
}

// ValidateRequest returns true if the request carries a valid session cookie.
func (m *Manager) ValidateRequest(r *http.Request) bool {
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || cookie.Value == "" {
		return false
	}
	candidate := []byte(cookie.Value)

	m.mu.RLock()
	defer m.mu.RUnlock()

	matched := 0
	for _, sid := range m.sessions {
		if subtle.ConstantTimeCompare(candidate, []byte(sid)) == 1 {
			matched = 1
		}
	}
	return matched == 1
}

// ValidateOrigin enforces a strict same-host Origin header check on WebSocket upgrades.
func ValidateOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Host == "" {
		return false
	}

	expectedScheme := "http"
	if r.TLS != nil {
		expectedScheme = "https"
	}
	if !strings.EqualFold(u.Scheme, expectedScheme) {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}
