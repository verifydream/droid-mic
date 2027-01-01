package auth

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestManagerPairingAndSessionValidation(t *testing.T) {
	mgr, err := NewManager()
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if len(mgr.Token()) < 40 {
		t.Fatalf("pairing token too short: %q", mgr.Token())
	}
	if !mgr.VerifyToken(mgr.Token()) {
		t.Fatalf("expected valid token to verify")
	}
	if mgr.VerifyToken("wrong-token") {
		t.Fatalf("expected wrong token to fail")
	}
	if mgr.VerifyToken("") {
		t.Fatalf("expected empty token to fail")
	}

	// Invalid pairing token -> 401 and no cookie.
	badReq := httptest.NewRequest(http.MethodGet, "https://192.168.1.5:8443/?t=nope", nil)
	badRec := httptest.NewRecorder()
	mgr.HandlePairing(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token status = %d, want 401", badRec.Code)
	}
	if len(badRec.Result().Cookies()) != 0 {
		t.Fatalf("expected no cookie on failed pairing")
	}

	// Valid pairing token -> 302 to / with strict HttpOnly/Secure/SameSite=Strict cookie.
	okReq := httptest.NewRequest(http.MethodGet, "https://192.168.1.5:8443/?t="+mgr.Token(), nil)
	okRec := httptest.NewRecorder()
	mgr.HandlePairing(okRec, okReq)
	if okRec.Code != http.StatusFound {
		t.Fatalf("ok token status = %d, want 302", okRec.Code)
	}
	if loc := okRec.Header().Get("Location"); loc != "/" {
		t.Fatalf("redirect Location = %q, want /", loc)
	}

	cookies := okRec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies, want 1", len(cookies))
	}
	c := cookies[0]
	if c.Name != SessionCookieName {
		t.Fatalf("cookie name = %q, want %q", c.Name, SessionCookieName)
	}
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected cookie flags: HttpOnly=%v Secure=%v SameSite=%v", c.HttpOnly, c.Secure, c.SameSite)
	}
	if c.Path != "/" {
		t.Fatalf("cookie path = %q, want /", c.Path)
	}

	// ValidateRequest accepts valid cookie, rejects missing or forged cookie.
	authed := httptest.NewRequest(http.MethodGet, "https://192.168.1.5:8443/ws", nil)
	authed.AddCookie(c)
	if !mgr.ValidateRequest(authed) {
		t.Fatalf("expected valid session cookie to pass")
	}

	noCookie := httptest.NewRequest(http.MethodGet, "https://192.168.1.5:8443/ws", nil)
	if mgr.ValidateRequest(noCookie) {
		t.Fatalf("expected missing cookie to fail")
	}

	forged := httptest.NewRequest(http.MethodGet, "https://192.168.1.5:8443/ws", nil)
	forged.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "forged"})
	if mgr.ValidateRequest(forged) {
		t.Fatalf("expected forged cookie to fail")
	}
}

func TestValidateOrigin(t *testing.T) {
	tests := []struct {
		name   string
		host   string
		origin string
		useTLS bool
		want   bool
	}{
		{"exact https match", "192.168.1.5:8443", "https://192.168.1.5:8443", true, true},
		{"case insensitive host", "LocalHost:8443", "https://localhost:8443", true, true},
		{"exact http match", "127.0.0.1:8080", "http://127.0.0.1:8080", false, true},
		{"missing origin", "192.168.1.5:8443", "", true, false},
		{"wrong host", "192.168.1.5:8443", "https://evil.example:8443", true, false},
		{"wrong port", "192.168.1.5:8443", "https://192.168.1.5:9443", true, false},
		{"wrong scheme on tls", "192.168.1.5:8443", "http://192.168.1.5:8443", true, false},
		{"wrong scheme on http", "127.0.0.1:8080", "https://127.0.0.1:8080", false, false},
		{"userinfo rejected", "192.168.1.5:8443", "https://user@192.168.1.5:8443", true, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/ws", nil)
			req.Host = tc.host
			if tc.useTLS {
				req.TLS = &tls.ConnectionState{}
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if got := ValidateOrigin(req); got != tc.want {
				t.Fatalf("ValidateOrigin() = %v, want %v", got, tc.want)
			}
		})
	}
}
