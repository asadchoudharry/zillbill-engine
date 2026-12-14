package engine

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestZillBillOIDCIssuerForPOS(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	auth := newAuthService(OIDCConfig{}, nil)
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	auth.mu.Lock()
	auth.sessions["owner-sess"] = &session{Email: "owner@example.com", Name: "Owner", ExpiresAt: time.Now().Add(time.Hour)}
	auth.mu.Unlock()

	verifier := "test-verifier-0123456789-0123456789-0123456789"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	authURL := "/oidc/authorize?response_type=code&client_id=rektrs-pos-web" +
		"&redirect_uri=" + url.QueryEscape("https://demo-diner.zillbill.com/pos/auth/callback") +
		"&scope=openid+profile+email&state=xyz&nonce=n1&code_challenge=" + challenge + "&code_challenge_method=S256"

	// Baghair session: hosted Zill Bill login, Rektrs nahi.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", authURL, nil))
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "zillbill.com/login") {
		t.Fatalf("unauth authorize: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// Session ke sath: code wapas POS callback par.
	req := httptest.NewRequest("GET", authURL, nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "owner-sess"})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusFound || !strings.Contains(loc, "code=") || !strings.Contains(loc, "state=xyz") {
		t.Fatalf("authorize: %d %q", rec.Code, loc)
	}
	u, _ := url.Parse(loc)
	code := u.Query().Get("code")
	// Token exchange PKCE ke sath.
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"client_id": {"rektrs-pos-web"}, "code_verifier": {verifier},
		"redirect_uri": {"https://demo-diner.zillbill.com/pos/auth/callback"}}
	req = httptest.NewRequest("POST", "/oidc/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("token: %d %s", rec.Code, rec.Body)
	}
	var tok map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &tok); err != nil || tok["id_token"] == "" || tok["access_token"] == "" {
		t.Fatalf("token body: %v %s", err, rec.Body)
	}
	// Discovery + JWKS.
	for _, p := range []string{"/oidc/.well-known/openid-configuration", "/oidc/jwks"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "zillbill") {
			t.Fatalf("%s: %d %s", p, rec.Code, rec.Body)
		}
	}
	// Ghalat redirect host band.
	bad := strings.Replace(authURL, "demo-diner.zillbill.com", "evil.example.com", 1)
	req = httptest.NewRequest("GET", bad, nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "owner-sess"})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad redirect: %d", rec.Code)
	}
}
