package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

func newJSONSaveFailureStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s.path = filepath.Join(t.TempDir(), "blocked-state")
	if err := os.Mkdir(s.path, 0700); err != nil {
		t.Fatal(err)
	}
	return s
}

// Durable session persistence and revocation failure-injection regressions.
func TestJSONDurableSessionPersistenceAndRevocationRollback(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	t.Run("create does not leave an unpersisted session", func(t *testing.T) {
		s := newJSONSaveFailureStore(t)
		a := newAuthService(OIDCConfig{}, nil)
		a.store = s
		sess := &session{Email: "session@example.test", Name: "Owner", ExpiresAt: now.Add(time.Hour)}
		if err := a.persistSession("cookie-secret", sess); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("persist error=%v, want errAuthStoreUnavailable", err)
		}
		if len(s.Sessions) != 0 {
			t.Fatalf("failed persistence left %d sessions in memory", len(s.Sessions))
		}
	})
	t.Run("single revoke restores record after failed save", func(t *testing.T) {
		s := newJSONSaveFailureStore(t)
		s.Sessions["hash-one"] = &StoredSession{Email: "session@example.test", SessionID: "public-one", ExpiresAt: now.Add(time.Hour)}
		if revoked, err := s.revokeManagedSession(ctx, "session@example.test", "public-one"); revoked || !errors.Is(err, errAuthStoreUnavailable) {
			// Failure is injected by save(); the exact public result must be
			// an error and the original session must remain present.
			t.Fatalf("revoke result=(%v,%v)", revoked, err)
		}
		if s.Sessions["hash-one"] == nil {
			t.Fatal("failed single-session revoke lost the original record")
		}
	})
	t.Run("bulk revoke restores all records after failed save", func(t *testing.T) {
		s := newJSONSaveFailureStore(t)
		s.Sessions["current"] = &StoredSession{Email: "session@example.test", SessionID: "current", ExpiresAt: now.Add(time.Hour)}
		s.Sessions["other-a"] = &StoredSession{Email: "session@example.test", SessionID: "other-a", ExpiresAt: now.Add(time.Hour)}
		s.Sessions["other-b"] = &StoredSession{Email: "session@example.test", SessionID: "other-b", ExpiresAt: now.Add(time.Hour)}
		count, err := s.revokeOtherManagedSessions(ctx, "session@example.test", "current")
		if count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("bulk revoke result=(%d,%v), want storage unavailable", count, err)
		}
		if len(s.Sessions) != 3 {
			t.Fatalf("bulk revoke rollback retained %d sessions, want 3", len(s.Sessions))
		}
	})
}

func TestJSONDurableSessionConcurrentCreateLookupAndRevoke(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	const total = 32
	ids := make(chan string, total)
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := "cookie-" + strconv.Itoa(i)
			sess := &session{Email: "race@example.test", Name: "Owner", ExpiresAt: time.Now().Add(time.Hour)}
			if err := a.persistSession(id, sess); err != nil {
				t.Errorf("persist: %v", err)
				return
			}
			loaded, err := a.loadStoredSessionResult(id)
			if err != nil || loaded == nil || loaded.Email != sess.Email {
				t.Errorf("load result=(%+v,%v)", loaded, err)
				return
			}
			ids <- id
		}(i)
	}
	wg.Wait()
	close(ids)
	for id := range ids {
		if err := a.deleteStoredSession(id); err != nil {
			t.Errorf("delete: %v", err)
		}
	}
	if len(s.Sessions) != 0 {
		t.Fatalf("concurrent create/delete left %d durable sessions", len(s.Sessions))
	}
}

// Customer routes must surface a durable session-store failure as 503, not
// as a misleading 401 login-required response.
func TestCustomerRouteSessionStoreFailureIs503(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil) // nil store: lookup unavailable
	mux := http.NewServeMux()
	registerCustomerRoutes(mux, s, a)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/customer/invoices", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "cookie-secret"})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s, want 503", rec.Code, rec.Body.String())
	}
}

// Auth recovery and OIDC authorize must surface a durable session-store
// failure as 503, not as 401 / a login redirect.
func TestAuthHandlerSessionStoreFailureIs503(t *testing.T) {
	a := newAuthService(OIDCConfig{}, nil) // nil store: lookup unavailable
	mux := http.NewServeMux()
	registerAuthRecoveryRoutes(mux, a, func(http.ResponseWriter) bool { return true })
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/verify/resend", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "cookie-secret"})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("verify/resend status=%d body=%s, want 503", rec.Code, rec.Body.String())
	}

	svc := &oidcIssuerService{auth: a, codes: map[string]*oidcCode{}}
	oreq := httptest.NewRequest(http.MethodGet, "/oidc/authorize?response_type=code&client_id=pos&redirect_uri=https://demo.zillbill.com/callback&code_challenge=abc", nil)
	oreq.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "cookie-secret"})
	orec := httptest.NewRecorder()
	svc.authorize(orec, oreq)
	if orec.Code != http.StatusServiceUnavailable {
		t.Fatalf("oidc authorize status=%d body=%s, want 503", orec.Code, orec.Body.String())
	}
}
