package engine

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func ownAuthCall(t *testing.T, h http.Handler, method, path, body, cookie string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func sessionCookieValue(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			if !c.HttpOnly || !c.Secure || c.Domain != "zillbill.com" {
				t.Fatalf("cookie flags wrong: %+v", c)
			}
			return c.Value
		}
	}
	t.Fatal("no session cookie set")
	return ""
}

func TestOwnHostedLoginCycle(t *testing.T) {
	store, _ := NewStore("")
	h := HandlerWithConfig(store, OIDCConfig{AuthMode: "both", LoginRateLimit: -1, SignupRateLimit: -1})
	pw := "Str0ngPassw0rd"

	// Weak password rejected.
	rec := ownAuthCall(t, h, "POST", "/api/v1/auth/register",
		`{"name":"Test Owner","email":"owner@test.pk","password":"short"}`, "")
	if rec.Code != 400 {
		t.Fatalf("weak password want 400 got %d", rec.Code)
	}
	// Register -> session cookie -> /me.
	rec = ownAuthCall(t, h, "POST", "/api/v1/auth/register",
		`{"name":"Test Owner","email":"owner@test.pk","phone":"0300","password":"`+pw+`"}`, "")
	if rec.Code != 201 {
		t.Fatalf("register want 201 got %d %s", rec.Code, rec.Body.String())
	}
	cookie := sessionCookieValue(t, rec)
	rec = ownAuthCall(t, h, "GET", "/api/v1/auth/me", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "owner@test.pk") {
		t.Fatalf("me want 200 owner got %d %s", rec.Code, rec.Body.String())
	}
	// Session survives a fresh handler (engine restart): durable store.
	h2 := HandlerWithConfig(store, OIDCConfig{AuthMode: "both", LoginRateLimit: -1, SignupRateLimit: -1})
	rec = ownAuthCall(t, h2, "GET", "/api/v1/auth/me", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("me after restart want 200 got %d", rec.Code)
	}
	// Duplicate register blocked.
	rec = ownAuthCall(t, h, "POST", "/api/v1/auth/register",
		`{"name":"X","email":"owner@test.pk","password":"`+pw+`"}`, "")
	if rec.Code != 409 {
		t.Fatalf("duplicate want 409 got %d", rec.Code)
	}
	// Logout kills the session everywhere.
	rec = ownAuthCall(t, h, "POST", "/api/v1/auth/logout", `{}`, cookie)
	if rec.Code != 200 {
		t.Fatalf("logout want 200 got %d", rec.Code)
	}
	rec = ownAuthCall(t, h2, "GET", "/api/v1/auth/me", "", cookie)
	if rec.Code != 401 {
		t.Fatalf("me after logout want 401 got %d", rec.Code)
	}
	// Wrong password: generic 401. Right password: 200 + cookie.
	rec = ownAuthCall(t, h, "POST", "/api/v1/auth/login",
		`{"email":"owner@test.pk","password":"Wr0ngPassw0rd"}`, "")
	if rec.Code != 401 || !strings.Contains(rec.Body.String(), "incorrect") {
		t.Fatalf("wrong password want generic 401 got %d %s", rec.Code, rec.Body.String())
	}
	rec = ownAuthCall(t, h, "POST", "/api/v1/auth/login",
		`{"email":"owner@test.pk","password":"`+pw+`"}`, "")
	if rec.Code != 200 {
		t.Fatalf("login want 200 got %d %s", rec.Code, rec.Body.String())
	}
	_ = sessionCookieValue(t, rec)
	// Unknown email: same generic 401.
	rec = ownAuthCall(t, h, "POST", "/api/v1/auth/login",
		`{"email":"ghost@test.pk","password":"`+pw+`"}`, "")
	if rec.Code != 401 {
		t.Fatalf("unknown email want 401 got %d", rec.Code)
	}
}

func TestOwnLoginCannotClaimExistingAccount(t *testing.T) {
	store, _ := NewStore("")
	// Existing Keycloak-created workspace (onboarding random password).
	if _, _, err := store.Onboard("boss@test.pk", "Boss", "Boss Diner", "growth", false, Onboarding{}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	h := HandlerWithConfig(store, OIDCConfig{AuthMode: "both", LoginRateLimit: -1, SignupRateLimit: -1})
	rec := ownAuthCall(t, h, "POST", "/api/v1/auth/register",
		`{"name":"Attacker","email":"boss@test.pk","password":"Str0ngPassw0rd"}`, "")
	if rec.Code != 409 {
		t.Fatalf("claim existing account want 409 got %d %s", rec.Code, rec.Body.String())
	}
	// Migration: authenticated session sets own password, then hosted
	// login works.
	auth := newAuthService(OIDCConfig{AuthMode: "both"}, newOIDCVerifier(OIDCConfig{}))
	h2 := handlerWithAuth(store, OIDCConfig{AuthMode: "both", LoginRateLimit: -1, SignupRateLimit: -1}, auth)
	rec = httptest.NewRecorder()
	sess, err := auth.createSession(rec, "boss@test.pk", "Boss", 0)
	if err != nil || sess == nil {
		t.Fatal(err)
	}
	cookie := sessionCookieValue(t, rec)
	rec = ownAuthCall(t, h2, "POST", "/api/v1/auth/set-password", `{"password":"My0wnPassw0rd"}`, cookie)
	if rec.Code != 200 {
		t.Fatalf("set-password want 200 got %d %s", rec.Code, rec.Body.String())
	}
	rec = ownAuthCall(t, h2, "POST", "/api/v1/auth/login",
		`{"email":"boss@test.pk","password":"My0wnPassw0rd"}`, "")
	if rec.Code != 200 {
		t.Fatalf("hosted login after migration want 200 got %d %s", rec.Code, rec.Body.String())
	}
}

func TestAuthModeGates(t *testing.T) {
	store, _ := NewStore("")
	h := HandlerWithConfig(store, OIDCConfig{AuthMode: "keycloak", LoginRateLimit: -1, SignupRateLimit: -1})
	rec := ownAuthCall(t, h, "POST", "/api/v1/auth/login", `{"email":"a@b.pk","password":"x"}`, "")
	if rec.Code != 503 {
		t.Fatalf("keycloak mode own login want 503 got %d", rec.Code)
	}
	h = HandlerWithConfig(store, OIDCConfig{AuthMode: "own", LoginRateLimit: -1, SignupRateLimit: -1})
	rec = ownAuthCall(t, h, "POST", "/api/v1/auth/callback", `{}`, "")
	if rec.Code != 503 {
		t.Fatalf("own mode callback want 503 got %d", rec.Code)
	}
	rec = ownAuthCall(t, h, "GET", "/api/v1/auth/mode", "", "")
	var mode map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &mode)
	if mode["mode"] != "own" {
		t.Fatalf("mode want own got %v", mode)
	}
}
