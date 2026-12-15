package engine

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestOwnLoginJSONPersistenceFailureIsUnavailable(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s.AuthUsers["owner"] = &AuthUser{
		ID: "owner", Email: "owner@example.test", Name: "Owner", PasswordHash: "not-a-valid-hash",
	}
	// A directory cannot be atomically replaced by the JSON store file.
	s.path = t.TempDir()
	cfg := OIDCConfig{AuthMode: "both", LoginRateLimit: -1, SignupRateLimit: -1}
	auth := newAuthService(cfg, newOIDCVerifier(cfg))
	h := handlerWithAuth(s, cfg, auth)
	rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/login",
		"{\"email\":\"owner@example.test\",\"password\":\"WrongPassw0rd\"}", "")
	if rec.Code != http.StatusServiceUnavailable ||
		strings.Contains(rec.Body.String(), "not-a-valid-hash") ||
		strings.Contains(rec.Body.String(), "incorrect") {
		t.Fatalf("persistence failure must not masquerade as invalid credentials: %d %s", rec.Code, rec.Body.String())
	}
	if s.AuthUsers["owner"].FailedAttempts != 0 || s.AuthUsers["owner"].LockedUntil != nil {
		t.Fatal("failed JSON persistence did not restore the in-memory lockout state")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.AuthenticateOwn(ctx, "owner@example.test", "WrongPassw0rd", time.Now().UTC()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled own-login lookup: %v", err)
	}
}

func TestOwnLoginPostgresLookupFailureReturns503(t *testing.T) {
	s, reader := billingTestStores(t)
	ctx := context.Background()
	cfg := OIDCConfig{AuthMode: "both", LoginRateLimit: -1, SignupRateLimit: -1}
	auth := newAuthService(cfg, newOIDCVerifier(cfg))
	h := handlerWithAuth(reader, cfg, auth)
	if _, err := s.pg.Exec(ctx, "ALTER TABLE auth_users RENAME TO auth_users_unavailable"); err != nil {
		t.Fatal(err)
	}
	rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/login",
		"{\"email\":\"owner@example.test\",\"password\":\"Str0ngPassw0rd\"}", "")
	if rec.Code != http.StatusServiceUnavailable ||
		strings.Contains(rec.Body.String(), "auth_users_unavailable") ||
		strings.Contains(rec.Body.String(), "incorrect") {
		t.Fatalf("PostgreSQL auth lookup failure must return generic 503: %d %s", rec.Code, rec.Body.String())
	}
}
