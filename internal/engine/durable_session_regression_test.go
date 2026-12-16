package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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

func TestJSONManagedSessionListAndRevokeRejectCorruptRecords(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s.Sessions["corrupt"] = nil
	if _, err := s.listManagedSessions(context.Background(), "owner@example.test", "", time.Now()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("list corrupt session error=%v, want errAuthStoreUnavailable", err)
	}
	if revoked, err := s.revokeManagedSession(context.Background(), "owner@example.test", "public-id"); revoked || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("revoke corrupt session=(%v,%v), want storage unavailable", revoked, err)
	}
}

func TestManagedSessionListAndRevocationRejectCanceledContext(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s.Sessions["current-hash"] = &StoredSession{Email: "owner@example.test", SessionID: "current", ExpiresAt: time.Now().Add(time.Hour)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.listManagedSessions(ctx, "owner@example.test", "current-hash", time.Now()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("list canceled context error=%v, want errAuthStoreUnavailable", err)
	}
	if revoked, err := s.revokeManagedSession(ctx, "owner@example.test", "current"); revoked || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("revoke canceled context=(%v,%v), want storage unavailable", revoked, err)
	}
	if count, err := s.revokeOtherManagedSessions(ctx, "owner@example.test", "current-hash"); count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("bulk revoke canceled context=(%d,%v), want storage unavailable", count, err)
	}
	if s.Sessions["current-hash"] == nil {
		t.Fatal("canceled revocation mutated the stored session")
	}
}
func TestJSONDurableSessionCorruptRecordsFailClosedAcrossLifecycle(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	const cookieID = "synthetic-cookie-id"
	key := sessionIDHash(cookieID)

	t.Run("create refuses to overwrite corrupt existing record", func(t *testing.T) {
		s.Sessions[key] = nil
		sess := &session{Email: "owner@example.test", ExpiresAt: time.Now().Add(time.Hour)}
		if err := a.persistSession(cookieID, sess); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("persist over corrupt record=%v, want storage unavailable", err)
		}
		if value, exists := s.Sessions[key]; !exists || value != nil {
			t.Fatal("failed create overwrote or removed the corrupt prior record")
		}
	})

	t.Run("lookup distinguishes corrupt record from missing session", func(t *testing.T) {
		if loaded, err := a.loadStoredSessionResult(cookieID); loaded != nil || !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("load corrupt record=(%v,%v), want storage unavailable", loaded, err)
		}
	})

	t.Run("single deletion refuses corrupt record", func(t *testing.T) {
		if err := a.deleteStoredSession(cookieID); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("single delete corrupt record=%v, want storage unavailable", err)
		}
		if value, exists := s.Sessions[key]; !exists || value != nil {
			t.Fatal("single delete changed corrupt record")
		}
	})

	t.Run("multi-cookie deletion refuses corrupt member atomically", func(t *testing.T) {
		otherID := "synthetic-second-cookie"
		otherKey := sessionIDHash(otherID)
		s.Sessions[otherKey] = &StoredSession{Email: "owner@example.test", SessionID: "second", ExpiresAt: time.Now().Add(time.Hour)}
		if err := s.deleteStoredSessions([]string{otherID, cookieID}); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("multi-cookie delete with corrupt member=%v, want storage unavailable", err)
		}
		if value, exists := s.Sessions[key]; !exists || value != nil {
			t.Fatal("multi-cookie delete removed corrupt member")
		}
		if s.Sessions[otherKey] == nil {
			t.Fatal("multi-cookie delete partially removed valid member")
		}
	})
}

func TestJSONDurableSessionTouchFailureDoesNotAuthenticateStaleSnapshot(t *testing.T) {
	s := newJSONSaveFailureStore(t)
	a := newAuthService(OIDCConfig{Now: func() time.Time { return time.Now().UTC() }}, nil)
	a.store = s
	cookieID := "touch-failure-cookie"
	lastSeen := time.Now().Add(-sessionLastSeenInterval - time.Minute)
	s.Sessions[sessionIDHash(cookieID)] = &StoredSession{
		Email: "touch@example.test", SessionID: "touch-session",
		ExpiresAt: time.Now().Add(time.Hour), CreatedAt: lastSeen,
		LastSeenAt: lastSeen,
	}
	if loaded, err := a.loadStoredSessionResult(cookieID); loaded != nil || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("lookup with failed last-seen persistence=(%v,%v), want storage unavailable", loaded, err)
	}
	stored := s.Sessions[sessionIDHash(cookieID)]
	if stored == nil || !stored.LastSeenAt.Equal(lastSeen) {
		t.Fatal("failed last-seen write mutated the JSON session snapshot")
	}
}

func TestJSONDurableSessionTouchDistinguishesMissingSession(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	if err := a.touchStoredSession("absent-cookie", time.Now()); !errors.Is(err, errManagedSessionNotFound) {
		t.Fatalf("touch absent session=%v, want errManagedSessionNotFound", err)
	}
}

func TestJSONTouchRejectsCorruptRecordButKeepsMissingDistinct(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	corruptCookie := "corrupt-touch-cookie"
	s.Sessions[sessionIDHash(corruptCookie)] = nil
	if err := a.touchStoredSession(corruptCookie, time.Now()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("touch corrupt JSON record=%v, want storage unavailable", err)
	}
	if err := a.touchStoredSession("truly-absent-cookie", time.Now()); !errors.Is(err, errManagedSessionNotFound) {
		t.Fatalf("touch missing JSON record=%v, want session not found", err)
	}
}

func TestPostgresDurableSessionTouchMapsUnavailableStore(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://test:test@127.0.0.1:1/zillbill?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	a := newAuthService(OIDCConfig{}, nil)
	a.store = &Store{pg: pool}
	if err := a.touchStoredSession("touch-cookie", time.Now()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("touch unavailable PostgreSQL=%v, want errAuthStoreUnavailable", err)
	}
}

func TestSessionCookieDuplicateOrderingFallsBackOnlyAfterGenuineAbsence(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	validID := "domain-cookie-valid"
	if err := a.persistSession(validID, &session{Email: "owner@example.test", Name: "Valid domain session", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "stale-host-only-cookie"})
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: validID})
	loaded, err := a.sessionFromRequestResult(req)
	if err != nil || loaded == nil || loaded.Email != "owner@example.test" {
		t.Fatalf("stale host-only then valid domain cookie=(%+v,%v), want authenticated domain session", loaded, err)
	}

	// A storage failure for the first presented cookie must not be hidden by
	// falling through to a second cookie that happens to be valid.
	broken, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	broken.path = filepath.Join(t.TempDir(), "blocked-state")
	if err := os.Mkdir(broken.path, 0700); err != nil {
		t.Fatal(err)
	}
	brokenAuth := newAuthService(OIDCConfig{}, nil)
	brokenAuth.store = broken
	expiredID := "expired-host-only-cookie"
	broken.Sessions[sessionIDHash(expiredID)] = &StoredSession{
		Email: "owner@example.test", SessionID: "expired", ExpiresAt: time.Now().Add(-time.Minute),
		CreatedAt: time.Now().Add(-time.Hour), LastSeenAt: time.Now().Add(-time.Hour),
	}
	if err := brokenAuth.persistSession("valid-domain-cookie", &session{Email: "owner@example.test", ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("expected synthetic store failure while preparing second cookie, got %v", err)
	}
	// Insert the valid record in memory after the failed persistence setup.
	broken.Sessions[sessionIDHash("valid-domain-cookie")] = &StoredSession{Email: "owner@example.test", ExpiresAt: time.Now().Add(time.Hour)}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: expiredID})
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "valid-domain-cookie"})
	loaded, err = brokenAuth.sessionFromRequestResult(req)
	if loaded != nil || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("expired first cookie with cleanup outage=(%+v,%v), want storage unavailable without fallback", loaded, err)
	}
}

func TestConcurrentExpiredSessionCleanupIsIdempotent(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{Now: func() time.Time { return time.Now().UTC() }}, nil)
	a.store = s
	cookieID := "concurrent-expired-session"
	s.Sessions[sessionIDHash(cookieID)] = &StoredSession{
		Email: "expired@example.test", SessionID: "expired-public",
		ExpiresAt: time.Now().Add(-time.Hour), CreatedAt: time.Now().Add(-9 * time.Hour),
		LastSeenAt: time.Now().Add(-9 * time.Hour),
	}
	const workers = 24
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			loaded, err := a.loadStoredSessionResult(cookieID)
			if loaded != nil || !errors.Is(err, errSessionNotFound) {
				t.Errorf("expired concurrent lookup=(%+v,%v), want genuine not-found", loaded, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if _, exists := s.Sessions[sessionIDHash(cookieID)]; exists {
		t.Fatal("concurrent expired-session cleanup left the expired record")
	}
}

func TestExpiredSessionCleanupStorageFailureReturns503(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	auth := newAuthService(OIDCConfig{}, nil)
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	cookieID := "expired-cleanup-http-cookie"
	s.Sessions[sessionIDHash(cookieID)] = &StoredSession{
		Email: "expired@example.test", SessionID: "expired-public",
		ExpiresAt: time.Now().Add(-time.Minute), CreatedAt: time.Now().Add(-9 * time.Hour),
		LastSeenAt: time.Now().Add(-9 * time.Hour),
	}
	s.path = filepath.Join(t.TempDir(), "blocked-state")
	if err := os.Mkdir(s.path, 0700); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookieID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expired cleanup persistence failure HTTP=%d body=%s, want 503", rec.Code, rec.Body)
	}
	if s.Sessions[sessionIDHash(cookieID)] == nil {
		t.Fatal("failed expired-session cleanup removed the persisted JSON record")
	}
}

func TestJSONSessionCreateRejectsExistingRecordWithoutOverwriting(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "same-cookie-id"
	key := sessionIDHash(cookieID)
	original := &StoredSession{Email: "first@example.test", Name: "Original", SessionID: "original", ExpiresAt: time.Now().Add(time.Hour)}
	s.Sessions[key] = original
	if err := a.persistSession(cookieID, &session{Email: "second@example.test", Name: "Replacement", ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("duplicate JSON create=%v, want errAuthStoreUnavailable", err)
	}
	if s.Sessions[key] != original || s.Sessions[key].Email != "first@example.test" {
		t.Fatal("duplicate JSON create replaced the existing session")
	}
}

func TestJSONBulkRevokeDistinguishesCorruptCurrentFromMissing(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s.Sessions["corrupt-current"] = nil
	s.Sessions["other"] = &StoredSession{Email: "owner@example.test", SessionID: "other", ExpiresAt: time.Now().Add(time.Hour)}
	if count, err := s.revokeOtherManagedSessions(context.Background(), "owner@example.test", "absent-current"); count != 0 || !errors.Is(err, errCurrentSessionUnavailable) {
		t.Fatalf("missing current session=(%d,%v), want current-session-unavailable", count, err)
	}
	if count, err := s.revokeOtherManagedSessions(context.Background(), "owner@example.test", "corrupt-current"); count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("corrupt current session=(%d,%v), want storage unavailable", count, err)
	}
	if s.Sessions["other"] == nil {
		t.Fatal("failed bulk revoke mutated other session")
	}
}

func TestJSONConcurrentSessionTouchesNeverMoveLastSeenBackward(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "monotonic-touch-cookie"
	old := time.Now().Add(-time.Hour)
	s.Sessions[sessionIDHash(cookieID)] = &StoredSession{
		Email: "touch@example.test", SessionID: "touch-public",
		ExpiresAt: time.Now().Add(time.Hour), LastSeenAt: old,
	}
	first := time.Now().UTC()
	later := first.Add(2 * time.Minute)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, instant := range []time.Time{later, first, later.Add(time.Minute), first.Add(time.Second)} {
		instant := instant
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := a.touchStoredSession(cookieID, instant); err != nil {
				t.Errorf("concurrent touch %s: %v", instant, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	want := later.Add(time.Minute)
	if got := s.Sessions[sessionIDHash(cookieID)].LastSeenAt; !got.Equal(want) {
		t.Fatalf("concurrent touches left last_seen_at=%s, want monotonic maximum %s", got, want)
	}
}

func TestJSONConcurrentDuplicateSessionCreateHasExactlyOneWinner(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	const cookieID = "concurrent-duplicate-cookie"
	const contenders = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < contenders; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := a.persistSession(cookieID, &session{Email: "owner-" + strconv.Itoa(i) + "@example.test", ExpiresAt: time.Now().Add(time.Hour)})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				winners++
				return
			}
			if !errors.Is(err, errAuthStoreUnavailable) {
				t.Errorf("duplicate create error=%v, want conflict/storage unavailable", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if winners != 1 {
		t.Fatalf("duplicate create winners=%d, want exactly one", winners)
	}
	if len(s.Sessions) != 1 {
		t.Fatalf("duplicate create left %d records, want one", len(s.Sessions))
	}
}

func TestPostgresConcurrentDuplicateSessionCreateHasExactlyOneWinner(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	const cookieID = "postgres-concurrent-duplicate-cookie"
	const contenders = 12
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < contenders; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := a.persistSession(cookieID, &session{Email: "owner-" + strconv.Itoa(i) + "@example.test", ExpiresAt: time.Now().Add(time.Hour)})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				winners++
				return
			}
			if !errors.Is(err, errAuthStoreUnavailable) {
				t.Errorf("PostgreSQL duplicate create error=%v, want storage unavailable", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if winners != 1 {
		t.Fatalf("PostgreSQL duplicate create winners=%d, want exactly one", winners)
	}
	var count int
	if err := s.pg.QueryRow(context.Background(), "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("PostgreSQL duplicate create left %d records, want one", count)
	}
	if _, err := s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresConcurrentSessionCreateAndBulkRevokeSerializePerAccount(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	ctx := context.Background()
	const email = "session-create-revoke-race@example.test"
	for i := 0; i < 20; i++ {
		currentID := "current-" + strconv.Itoa(i) + "-" + newID()
		newIDValue := "new-" + strconv.Itoa(i) + "-" + newID()
		if err := a.persistSession(currentID, &session{Email: email, SessionID: "current-" + strconv.Itoa(i), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var createErr, revokeErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			createErr = a.persistSession(newIDValue, &session{Email: email, SessionID: "new-" + strconv.Itoa(i), ExpiresAt: time.Now().Add(time.Hour)})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, revokeErr = s.revokeOtherManagedSessions(ctx, email, sessionIDHash(currentID))
		}()
		close(start)
		wg.Wait()
		if createErr != nil {
			t.Fatalf("iteration %d concurrent create: %v", i, createErr)
		}
		if revokeErr != nil {
			t.Fatalf("iteration %d concurrent bulk revoke: %v", i, revokeErr)
		}
		var remaining int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE email=$1 AND id_hash<>$2", email, sessionIDHash(currentID)).Scan(&remaining); err != nil {
			t.Fatal(err)
		}
		if remaining < 0 || remaining > 1 {
			t.Fatalf("iteration %d left %d non-current sessions; expected serialized outcome 0 or 1", i, remaining)
		}
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE email=$1", email); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPostgresSessionTouchesNeverMoveLastSeenBackward(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "postgres-monotonic-touch-" + newID()
	initial := time.Now().UTC().Add(-time.Hour)
	if err := a.persistSession(cookieID, &session{
		Email: "touch-order@example.test", SessionID: "touch-order-public",
		ExpiresAt: time.Now().Add(time.Hour), LastSeenAt: initial,
	}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID))
	}()
	newer := initial.Add(10 * time.Minute)
	older := initial.Add(2 * time.Minute)
	if err := a.touchStoredSession(cookieID, newer); err != nil {
		t.Fatal(err)
	}
	if err := a.touchStoredSession(cookieID, older); err != nil {
		t.Fatal(err)
	}
	var got time.Time
	if err := s.pg.QueryRow(context.Background(), "SELECT last_seen_at FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)).Scan(&got); err != nil {
		t.Fatal(err)
	}
	// PostgreSQL TIMESTAMPTZ stores microsecond precision; compare at the
	// database's precision rather than Go's nanosecond clock resolution.
	want := newer.Truncate(time.Microsecond)
	if !got.Equal(want) {
		t.Fatalf("PostgreSQL last_seen_at=%s after older touch, want %s", got, want)
	}
}

func regressionLegacyPasswordHash(password string) string {
	sum := sha256.Sum256([]byte("zillbill:" + password))
	return hex.EncodeToString(sum[:])
}

func TestPostgresConcurrentIndividualRevokeAndCreateSerializePerAccount(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	ctx := context.Background()
	const email = "session-individual-revoke-race@example.test"
	for i := 0; i < 12; i++ {
		targetCookie := "target-" + strconv.Itoa(i) + "-" + newID()
		newCookie := "concurrent-new-" + strconv.Itoa(i) + "-" + newID()
		targetPublic := "target-public-" + strconv.Itoa(i)
		if err := a.persistSession(targetCookie, &session{Email: email, SessionID: targetPublic, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var createErr error
		var revokeErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			createErr = a.persistSession(newCookie, &session{Email: email, SessionID: "new-public-" + strconv.Itoa(i), ExpiresAt: time.Now().Add(time.Hour)})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, revokeErr = s.revokeManagedSession(ctx, email, targetPublic)
		}()
		close(start)
		wg.Wait()
		if createErr != nil {
			t.Fatalf("iteration %d concurrent create: %v", i, createErr)
		}
		if revokeErr != nil {
			t.Fatalf("iteration %d concurrent individual revoke: %v", i, revokeErr)
		}
		var targetCount, newCount int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(targetCookie)).Scan(&targetCount); err != nil {
			t.Fatal(err)
		}
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(newCookie)).Scan(&newCount); err != nil {
			t.Fatal(err)
		}
		if targetCount != 0 || newCount != 1 {
			t.Fatalf("iteration %d target/new remaining=%d/%d, want 0/1", i, targetCount, newCount)
		}
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE email=$1", email); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPostgresConcurrentPasswordChangeAndCreateSerializePerAccount(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	ctx := context.Background()
	oldPassword := "OldPass123"
	newPassword := "NewStrongPass123"
	for i := 0; i < 12; i++ {
		email := "session-password-change-race-" + strconv.Itoa(i) + "@example.test"
		if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())", newID(), email, regressionLegacyPasswordHash(oldPassword)); err != nil {
			t.Fatal(err)
		}
		currentCookie := "password-current-" + strconv.Itoa(i) + "-" + newID()
		newCookie := "password-concurrent-new-" + strconv.Itoa(i) + "-" + newID()
		if err := a.persistSession(currentCookie, &session{Email: email, SessionID: "current-public-" + strconv.Itoa(i), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var createErr error
		var changeErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			createErr = a.persistSession(newCookie, &session{Email: email, SessionID: "new-public-" + strconv.Itoa(i), ExpiresAt: time.Now().Add(time.Hour)})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, changeErr = s.changeCustomerPassword(ctx, email, oldPassword, newPassword, sessionIDHash(currentCookie), time.Now())
		}()
		close(start)
		wg.Wait()
		if createErr != nil {
			t.Fatalf("iteration %d concurrent create: %v", i, createErr)
		}
		if changeErr != nil {
			t.Fatalf("iteration %d concurrent password change: %v", i, changeErr)
		}
		var currentCount, newCount int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(currentCookie)).Scan(&currentCount); err != nil {
			t.Fatal(err)
		}
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(newCookie)).Scan(&newCount); err != nil {
			t.Fatal(err)
		}
		if currentCount != 1 || newCount < 0 || newCount > 1 {
			t.Fatalf("iteration %d current/new remaining=%d/%d, want current=1 and new=0-or-1", i, currentCount, newCount)
		}
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE email=$1", email); err != nil {
			t.Fatal(err)
		}
		var storedHash string
		if err := s.pg.QueryRow(ctx, "SELECT password_hash FROM auth_users WHERE email=$1", email).Scan(&storedHash); err != nil {
			t.Fatal(err)
		}
		if ok, _ := verifyPassword(storedHash, newPassword); !ok {
			t.Fatalf("iteration %d concurrent password change did not persist new password", i)
		}
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_users WHERE email=$1", email); err != nil {
			t.Fatal(err)
		}
	}
}

func TestJSONPasswordChangeDistinguishesCorruptCurrentSessionFromMissing(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	const email = "json-corrupt-current-password@example.test"
	user := &AuthUser{ID: "json-corrupt-current-owner", Email: email, Name: "Owner", PasswordHash: regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[user.ID] = user
	s.Sessions["corrupt-current-hash"] = nil
	count, err := s.changeCustomerPassword(context.Background(), email, "OldPass123", "NewStrongPass123", "corrupt-current-hash", time.Now())
	if count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("corrupt current password session=(%d,%v), want storage unavailable", count, err)
	}
	if ok, _ := verifyPassword(user.PasswordHash, "OldPass123"); !ok {
		t.Fatal("corrupt current session changed password")
	}
	count, err = s.changeCustomerPassword(context.Background(), email, "OldPass123", "NewStrongPass123", "absent-current-hash", time.Now())
	if count != 0 || !errors.Is(err, errCurrentSessionUnavailable) {
		t.Fatalf("missing current password session=(%d,%v), want current-session-unavailable", count, err)
	}
}
func TestJSONSessionAccountIdentityNormalizationMatchesPostgres(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "json-normalized-account-session"
	if err := a.persistSession(cookieID, &session{Email: "  Owner@Example.Test  ", SessionID: "normalized-public", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	stored := s.Sessions[sessionIDHash(cookieID)]
	if stored == nil || stored.Email != "owner@example.test" {
		t.Fatalf("persisted JSON email=%v, want normalized identity", stored)
	}
	listed, err := s.listManagedSessions(context.Background(), " OWNER@example.test ", sessionIDHash(cookieID), time.Now())
	if err != nil || len(listed) != 1 || !listed[0].Current {
		t.Fatalf("JSON normalized list=(%+v,%v), want one current session", listed, err)
	}
	if revoked, err := s.revokeManagedSession(context.Background(), " OWNER@example.test ", "normalized-public"); err != nil || !revoked {
		t.Fatalf("JSON normalized individual revoke=(%v,%v), want true,nil", revoked, err)
	}
}

func TestPostgresSessionAccountIdentityNormalizationMatchesJSON(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	ctx := context.Background()
	cookieID := "pg-normalized-account-" + newID()
	if err := a.persistSession(cookieID, &session{Email: "  Owner@Example.Test  ", SessionID: "pg-normalized-public", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID))
	}()
	var storedEmail string
	if err := s.pg.QueryRow(ctx, "SELECT email FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)).Scan(&storedEmail); err != nil {
		t.Fatal(err)
	}
	if storedEmail != "owner@example.test" {
		t.Fatalf("persisted PostgreSQL email=%q, want normalized identity", storedEmail)
	}
	listed, err := s.listManagedSessions(ctx, " OWNER@example.test ", sessionIDHash(cookieID), time.Now())
	if err != nil || len(listed) != 1 || !listed[0].Current {
		t.Fatalf("PostgreSQL normalized list=(%+v,%v), want one current session", listed, err)
	}
	revoked, err := s.revokeManagedSession(ctx, " OWNER@example.test ", "pg-normalized-public")
	if err != nil || !revoked {
		t.Fatalf("PostgreSQL normalized revoke=(%v,%v), want true,nil", revoked, err)
	}
}

func TestJSONBulkSessionRevocationSaveFailureRestoresAllSessions(t *testing.T) {
	s := newJSONSaveFailureStore(t)
	const email = "json-bulk-revoke-failure@example.test"
	currentHash, firstHash, secondHash := "json-bulk-current", "json-bulk-first", "json-bulk-second"
	current := &StoredSession{Email: email, SessionID: "current", ExpiresAt: time.Now().Add(time.Hour)}
	first := &StoredSession{Email: email, SessionID: "first", ExpiresAt: time.Now().Add(time.Hour)}
	second := &StoredSession{Email: email, SessionID: "second", ExpiresAt: time.Now().Add(time.Hour)}
	s.Sessions[currentHash], s.Sessions[firstHash], s.Sessions[secondHash] = current, first, second
	count, err := s.revokeOtherManagedSessions(context.Background(), email, currentHash)
	if count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("JSON bulk revoke=(%d,%v), want storage unavailable", count, err)
	}
	if s.Sessions[currentHash] != current || s.Sessions[firstHash] != first || s.Sessions[secondHash] != second {
		t.Fatal("failed JSON bulk revoke did not restore the complete session set")
	}
}

func TestPostgresBulkSessionRevocationTriggerFailureRollsBackAllRows(t *testing.T) {
	s, _ := billingTestStores(t)
	ctx := context.Background()
	const email = "pg-bulk-revoke-failure@example.test"
	ids := []string{"pg-bulk-current-" + newID(), "pg-bulk-first-" + newID(), "pg-bulk-second-" + newID()}
	for i, id := range ids {
		if err := (&authService{store: s}).persistSession(id, &session{Email: email, SessionID: "bulk-public-" + strconv.Itoa(i), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	currentHash := sessionIDHash(ids[0])
	failureHash := sessionIDHash(ids[2])
	triggerName := "zillbill_bulk_revoke_fail_" + newID()
	functionName := triggerName + "_fn"
	if _, err := s.pg.Exec(ctx, "CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+failureHash+"' THEN RAISE EXCEPTION 'synthetic bulk revoke failure'; END IF; RETURN OLD; END $$"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions")
		_, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+functionName+"()")
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash IN ($1,$2,$3)", sessionIDHash(ids[0]), sessionIDHash(ids[1]), sessionIDHash(ids[2]))
	})
	count, err := s.revokeOtherManagedSessions(ctx, email, currentHash)
	if count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("PostgreSQL bulk revoke=(%d,%v), want storage unavailable", count, err)
	}
	for _, id := range ids {
		var n int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(id)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("failed bulk revoke retained %d rows for session %q, want 1", n, id)
		}
	}
}

func TestJSONLegacyMixedCaseSessionEmailSupportsRevocationAndPasswordChange(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	const email = "owner@example.test"
	user := &AuthUser{ID: "legacy-json-owner", Email: " Owner@Example.Test ", Name: "Owner", PasswordHash: regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[user.ID] = user
	currentHash, otherHash := "legacy-json-current", "legacy-json-other"
	current := &StoredSession{Email: " OWNER@EXAMPLE.TEST ", SessionID: "legacy-current", ExpiresAt: time.Now().Add(time.Hour)}
	other := &StoredSession{Email: "Owner@Example.Test", SessionID: "legacy-other", ExpiresAt: time.Now().Add(time.Hour)}
	s.Sessions[currentHash], s.Sessions[otherHash] = current, other
	if revoked, err := s.revokeManagedSession(context.Background(), email, "legacy-other"); err != nil || !revoked {
		t.Fatalf("legacy JSON individual revoke=(%v,%v)", revoked, err)
	}
	count, err := s.changeCustomerPassword(context.Background(), email, "OldPass123", "NewStrongPass123", currentHash, time.Now())
	if err != nil || count != 0 {
		t.Fatalf("legacy JSON password change=(%d,%v), want current retained and no other sessions", count, err)
	}
	if ok, _ := verifyPassword(user.PasswordHash, "NewStrongPass123"); !ok {
		t.Fatal("legacy JSON password identity did not update")
	}
	if s.Sessions[currentHash] != current {
		t.Fatal("legacy JSON current session was not preserved")
	}
	if _, ok := s.Sessions[otherHash]; ok {
		t.Fatal("legacy JSON revoked session remains")
	}
}

func TestPostgresLegacyMixedCaseSessionEmailSupportsListRevokeAndPasswordChange(t *testing.T) {
	s, _ := billingTestStores(t)
	ctx := context.Background()
	normalizedEmail := "legacy-pg-session-" + newID() + "@example.test"
	legacyEmail := "  " + strings.ToUpper(normalizedEmail) + "  "
	userID := "legacy-pg-owner-" + newID()
	oldPassword, newPassword := "OldPass123", "NewStrongPass123"
	if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())", userID, legacyEmail, regressionLegacyPasswordHash(oldPassword)); err != nil {
		t.Fatal(err)
	}
	ids := []string{"legacy-pg-current-" + newID(), "legacy-pg-other-" + newID(), "legacy-pg-individual-" + newID()}
	publicIDs := []string{"legacy-current-public", "legacy-other-public", "legacy-individual-public"}
	for i, id := range ids {
		if _, err := s.pg.Exec(ctx, `INSERT INTO auth_sessions(id_hash,email,name,master_admin,expires_at,subject,session_id,created_at,last_seen_at,device_label)
			VALUES($1,$2,'Owner',false,$3,$4,$5,$6,$6,'Legacy device')`, sessionIDHash(id), legacyEmail, time.Now().Add(time.Hour), "own:"+normalizedEmail, publicIDs[i], time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash IN ($1,$2,$3)", sessionIDHash(ids[0]), sessionIDHash(ids[1]), sessionIDHash(ids[2]))
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE id=$1", userID)
	}()
	listed, err := s.listManagedSessions(ctx, normalizedEmail, sessionIDHash(ids[0]), time.Now())
	if err != nil || len(listed) != 3 {
		t.Fatalf("legacy PostgreSQL list count=%d err=%v, want 3", len(listed), err)
	}
	revoked, err := s.revokeManagedSession(ctx, normalizedEmail, publicIDs[2])
	if err != nil || !revoked {
		t.Fatalf("legacy PostgreSQL individual revoke=(%v,%v)", revoked, err)
	}
	bulkCount, err := s.revokeOtherManagedSessions(ctx, normalizedEmail, sessionIDHash(ids[0]))
	if err != nil || bulkCount != 1 {
		t.Fatalf("legacy PostgreSQL bulk revoke=(%d,%v), want 1", bulkCount, err)
	}
	changed, err := s.changeCustomerPassword(ctx, normalizedEmail, oldPassword, newPassword, sessionIDHash(ids[0]), time.Now())
	if err != nil || changed != 0 {
		t.Fatalf("legacy PostgreSQL password change=(%d,%v), want 0", changed, err)
	}
	var storedHash string
	if err := s.pg.QueryRow(ctx, "SELECT password_hash FROM auth_users WHERE id=$1", userID).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if ok, _ := verifyPassword(storedHash, newPassword); !ok {
		t.Fatal("legacy PostgreSQL password identity did not update")
	}
	var remaining int
	if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE lower(btrim(email))=$1", normalizedEmail).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("legacy PostgreSQL remaining sessions=%d, want current session only", remaining)
	}
}

func TestJSONPasswordChangeRejectsAmbiguousNormalizedAuthUsersWithoutMutation(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	const email = "json-ambiguous-password@example.test"
	first := &AuthUser{ID: "json-ambiguous-first", Email: email, Name: "First", PasswordHash: regressionLegacyPasswordHash("OldPass123")}
	second := &AuthUser{ID: "json-ambiguous-second", Email: " " + strings.ToUpper(email) + " ", Name: "Second", PasswordHash: regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[first.ID], s.AuthUsers[second.ID] = first, second
	currentHash := "json-ambiguous-current"
	otherHash := "json-ambiguous-other"
	current := &StoredSession{Email: email, SessionID: "current", ExpiresAt: time.Now().Add(time.Hour)}
	other := &StoredSession{Email: email, SessionID: "other", ExpiresAt: time.Now().Add(time.Hour)}
	s.Sessions[currentHash], s.Sessions[otherHash] = current, other
	count, err := s.changeCustomerPassword(context.Background(), email, "OldPass123", "NewStrongPass123", currentHash, time.Now())
	if count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("JSON ambiguous password change=(%d,%v), want storage unavailable", count, err)
	}
	for _, user := range []*AuthUser{first, second} {
		if ok, _ := verifyPassword(user.PasswordHash, "OldPass123"); !ok {
			t.Fatalf("ambiguous JSON identity %s password mutated", user.ID)
		}
	}
	if s.Sessions[currentHash] != current || s.Sessions[otherHash] != other {
		t.Fatal("ambiguous JSON identity changed session set")
	}
}

func TestJSONHTTPPasswordChangeAmbiguousIdentityReturns503WithoutCookieClear(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	const email = "json-http-ambiguous-password@example.test"
	first := &AuthUser{ID: "json-http-ambiguous-first", Email: email, Name: "First", PasswordHash: regressionLegacyPasswordHash("OldPass123")}
	second := &AuthUser{ID: "json-http-ambiguous-second", Email: " " + strings.ToUpper(email) + " ", Name: "Second", PasswordHash: regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[first.ID], s.AuthUsers[second.ID] = first, second
	cookieID := "json-http-ambiguous-cookie"
	if err := auth.persistSession(cookieID, &session{Email: email, SessionID: "current", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/customer/password/change", strings.NewReader(`{"current_password":"OldPass123","new_password":"NewStrongPass123"}`))
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookieID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("ambiguous JSON HTTP password change=%d body=%s, want 503", rec.Code, rec.Body)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("ambiguous JSON password change emitted cookie invalidation")
	}
	for _, user := range []*AuthUser{first, second} {
		if ok, _ := verifyPassword(user.PasswordHash, "OldPass123"); !ok {
			t.Fatalf("ambiguous JSON HTTP identity %s password mutated", user.ID)
		}
	}
	if s.Sessions[sessionIDHash(cookieID)] == nil {
		t.Fatal("ambiguous JSON HTTP password change removed current session")
	}
}

func TestPostgresHTTPPasswordChangeAmbiguousIdentityReturns503WithoutCookieClear(t *testing.T) {
	s, _ := billingTestStores(t)
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	ctx := context.Background()
	const email = "pg-http-ambiguous-password@example.test"
	firstID, secondID := newID(), newID()
	oldHash := regressionLegacyPasswordHash("OldPass123")
	if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'First','111',$3,now()),($4,$5,'Second','222',$6,now())", firstID, email, oldHash, secondID, " "+strings.ToUpper(email)+" ", oldHash); err != nil {
		t.Fatal(err)
	}
	cookieID := "pg-http-ambiguous-cookie-" + newID()
	if err := auth.persistSession(cookieID, &session{Email: email, SessionID: "pg-current", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID))
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE id IN ($1,$2)", firstID, secondID)
	}()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/customer/password/change", strings.NewReader(`{"current_password":"OldPass123","new_password":"NewStrongPass123"}`))
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookieID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("ambiguous PostgreSQL HTTP password change=%d body=%s, want 503", rec.Code, rec.Body)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("ambiguous PostgreSQL HTTP password change emitted cookie invalidation")
	}
	for _, id := range []string{firstID, secondID} {
		var got string
		if err := s.pg.QueryRow(ctx, "SELECT password_hash FROM auth_users WHERE id=$1", id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if ok, _ := verifyPassword(got, "OldPass123"); !ok {
			t.Fatalf("ambiguous PostgreSQL HTTP identity %s password mutated", id)
		}
	}
	var count int
	if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("ambiguous PostgreSQL HTTP password change left %d current rows, want 1", count)
	}
}

func TestJSONConcurrentSessionCreateAndLogoutSerializeForSameCookie(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "json-login-logout-race"
	if err := a.persistSession(cookieID, &session{Email: "login-logout@example.test", SessionID: "before", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var createErr, logoutErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		createErr = a.persistSession(cookieID, &session{Email: "login-logout@example.test", SessionID: "after", ExpiresAt: time.Now().Add(time.Hour)})
	}()
	go func() { defer wg.Done(); <-start; logoutErr = s.deleteStoredSessions([]string{cookieID}) }()
	close(start)
	wg.Wait()
	if logoutErr != nil {
		t.Fatalf("JSON logout=%v", logoutErr)
	}
	stored := s.Sessions[sessionIDHash(cookieID)]
	if createErr == nil {
		if stored == nil || stored.SessionID != "after" {
			t.Fatal("login succeeded after serialized logout but new session is missing")
		}
	} else {
		if !errors.Is(createErr, errAuthStoreUnavailable) {
			t.Fatalf("JSON concurrent create error=%v", createErr)
		}
		if stored != nil {
			t.Fatal("logout completed after rejected duplicate create but old session remains")
		}
	}
}

func TestPostgresConcurrentSessionCreateAndLogoutSerializeForSameCookie(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cookieID := "pg-login-logout-race-" + newID()
	if err := a.persistSession(cookieID, &session{Email: "pg-login-logout@example.test", SessionID: "before", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	key := sessionIDHash(cookieID)
	defer func() { _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", key) }()
	start := make(chan struct{})
	var wg sync.WaitGroup
	var createErr, logoutErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		createErr = a.persistSession(cookieID, &session{Email: "pg-login-logout@example.test", SessionID: "after", ExpiresAt: time.Now().Add(time.Hour)})
	}()
	go func() { defer wg.Done(); <-start; logoutErr = s.deleteStoredSessions([]string{cookieID}) }()
	close(start)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("PostgreSQL create/logout deadlocked on account lock")
	}
	if logoutErr != nil {
		t.Fatalf("PostgreSQL logout=%v", logoutErr)
	}
	var count int
	var sessionID string
	err := s.pg.QueryRow(ctx, "SELECT count(*),COALESCE(max(session_id),'') FROM auth_sessions WHERE id_hash=$1", key).Scan(&count, &sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if createErr == nil {
		if count != 1 || sessionID != "after" {
			t.Fatalf("login succeeded after serialized logout but row count/session=%d/%q", count, sessionID)
		}
	} else {
		if !errors.Is(createErr, errAuthStoreUnavailable) {
			t.Fatalf("PostgreSQL concurrent create error=%v", createErr)
		}
		if count != 0 {
			t.Fatalf("logout completed after rejected duplicate create but %d old rows remain", count)
		}
	}
}

func TestJSONHTTPBulkRevokeSaveFailureReturns503AndRestoresAllSessions(t *testing.T) {
	s := newJSONSaveFailureStore(t)
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	const email = "json-http-bulk-revoke-failure@example.test"
	cookieID := "json-http-bulk-current"
	currentHash := sessionIDHash(cookieID)
	current := &StoredSession{Email: email, SessionID: "current", ExpiresAt: time.Now().Add(time.Hour), CreatedAt: time.Now(), LastSeenAt: time.Now()}
	other := &StoredSession{Email: email, SessionID: "other", ExpiresAt: time.Now().Add(time.Hour)}
	s.Sessions[currentHash] = current
	s.Sessions["json-http-bulk-other"] = other
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/customer/sessions", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookieID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("JSON bulk revoke HTTP=%d body=%s, want 503", rec.Code, rec.Body)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("failed JSON bulk revoke emitted cookie invalidation")
	}
	if s.Sessions[currentHash] != current || s.Sessions["json-http-bulk-other"] != other {
		t.Fatal("failed JSON bulk revoke did not restore complete session set")
	}
}

func TestPostgresHTTPBulkRevokeFailureReturns503AndPreservesAllSessions(t *testing.T) {
	s, _ := billingTestStores(t)
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	ctx := context.Background()
	const email = "pg-http-bulk-revoke-failure@example.test"
	currentID := "pg-http-bulk-current-" + newID()
	otherID := "pg-http-bulk-other-" + newID()
	for _, item := range []struct{ id, sid string }{{currentID, "current"}, {otherID, "other"}} {
		if err := auth.persistSession(item.id, &session{Email: email, SessionID: item.sid, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	currentHash, otherHash := sessionIDHash(currentID), sessionIDHash(otherID)
	triggerName := "zillbill_http_bulk_revoke_fail_" + newID()
	functionName := triggerName + "_fn"
	if _, err := s.pg.Exec(ctx, "CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+otherHash+"' THEN RAISE EXCEPTION 'synthetic HTTP bulk revoke failure'; END IF; RETURN OLD; END $$"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions")
		_, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+functionName+"()")
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)", currentHash, otherHash)
	})
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/customer/sessions", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: currentID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("PostgreSQL bulk revoke HTTP=%d body=%s, want 503", rec.Code, rec.Body)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("failed PostgreSQL bulk revoke emitted cookie invalidation")
	}
	for _, hash := range []string{currentHash, otherHash} {
		var count int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", hash).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("failed PostgreSQL bulk revoke left %d rows for hash %s, want 1", count, hash)
		}
	}
}

func TestJSONRegistrationAndPasswordMigrationRejectLegacyNormalizedIdentity(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	const email = "legacy-identity-write@example.test"
	legacy := &AuthUser{ID: "legacy-padded-user", Email: " " + strings.ToUpper(email) + " ", Name: "Legacy", PasswordHash: regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[legacy.ID] = legacy
	if _, err := s.RegisterAuthUser("New", email, "", "NewStrongPass123", time.Now()); !errors.Is(err, errAuthExists) {
		t.Fatalf("JSON register against padded legacy auth identity=%v, want errAuthExists", err)
	}
	if err := s.SetOwnPassword(email, "New", "NewStrongPass123", time.Now()); !errors.Is(err, errAuthExists) {
		t.Fatalf("JSON password migration against padded legacy identity=%v, want errAuthExists", err)
	}
	if len(s.AuthUsers) != 1 || s.AuthUsers[legacy.ID] != legacy {
		t.Fatal("JSON duplicate identity write mutated auth-user set")
	}
}

func TestJSONRegistrationRejectsLegacyPaddedTenantAccount(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	const email = "legacy-account-registration@example.test"
	s.Accounts["legacy-account"] = &Account{ID: "legacy-account", Email: " " + strings.ToUpper(email) + " ", Restaurant: "Legacy"}
	if _, err := s.RegisterAuthUser("New", email, "", "NewStrongPass123", time.Now()); !errors.Is(err, errAuthExists) {
		t.Fatalf("JSON register against padded tenant account=%v, want errAuthExists", err)
	}
	if len(s.AuthUsers) != 0 {
		t.Fatal("JSON registration created auth identity for existing legacy account")
	}
}

func TestPostgresRegistrationAndPasswordMigrationRejectLegacyNormalizedIdentity(t *testing.T) {
	s, _ := billingTestStores(t)
	ctx := context.Background()
	const email = "pg-legacy-identity-write@example.test"
	id := newID()
	if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Legacy','111',$3,now())", id, " "+strings.ToUpper(email)+" ", regressionLegacyPasswordHash("OldPass123")); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE id=$1", id) }()
	if _, err := s.RegisterAuthUser("New", email, "", "NewStrongPass123", time.Now()); !errors.Is(err, errAuthExists) {
		t.Fatalf("PostgreSQL register against padded legacy auth identity=%v, want errAuthExists", err)
	}
	if err := s.SetOwnPassword(email, "New", "NewStrongPass123", time.Now()); !errors.Is(err, errAuthExists) {
		t.Fatalf("PostgreSQL password migration against padded legacy identity=%v, want errAuthExists", err)
	}
	var count int
	if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_users WHERE lower(btrim(email))=$1", email).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("PostgreSQL legacy identity writes left %d normalized rows, want 1", count)
	}
}

func TestPostgresRegistrationRejectsLegacyPaddedTenantAccount(t *testing.T) {
	s, _ := billingTestStores(t)
	ctx := context.Background()
	const email = "pg-legacy-account-registration@example.test"
	accountID := newID()
	if _, err := s.pg.Exec(ctx, "INSERT INTO accounts(id,email,restaurant_name,slug,password_hash,created_at) VALUES($1,$2,'Legacy Cafe',$3,'legacy-test-hash',now())", accountID, " "+strings.ToUpper(email)+" ", "legacy-"+accountID[:8]); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = s.pg.Exec(context.Background(), "DELETE FROM accounts WHERE id=$1", accountID) }()
	if _, err := s.RegisterAuthUser("New", email, "", "NewStrongPass123", time.Now()); !errors.Is(err, errAuthExists) {
		t.Fatalf("PostgreSQL register against padded tenant account=%v, want errAuthExists", err)
	}
	var count int
	if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_users WHERE lower(btrim(email))=$1", email).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("PostgreSQL registration created %d auth rows for existing account", count)
	}
}

func TestJSONConcurrentIndividualAndBulkRevocationSerialize(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	const iterations = 20
	for i := 0; i < iterations; i++ {
		email := "json-individual-bulk-revoke-" + strconv.Itoa(i) + "@example.test"
		currentID := "json-revoke-current-" + strconv.Itoa(i)
		otherID := "json-revoke-other-" + strconv.Itoa(i)
		if err := a.persistSession(currentID, &session{Email: email, SessionID: "current-" + strconv.Itoa(i), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if err := a.persistSession(otherID, &session{Email: email, SessionID: "other-" + strconv.Itoa(i), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var individualErr, bulkErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, individualErr = s.revokeManagedSession(context.Background(), email, "other-"+strconv.Itoa(i))
		}()
		go func() {
			defer wg.Done()
			<-start
			_, bulkErr = s.revokeOtherManagedSessions(context.Background(), email, sessionIDHash(currentID))
		}()
		close(start)
		wg.Wait()
		if individualErr != nil && !errors.Is(individualErr, errManagedSessionNotFound) {
			t.Fatalf("iteration %d JSON individual revoke=%v", i, individualErr)
		}
		if bulkErr != nil {
			t.Fatalf("iteration %d JSON bulk revoke=%v", i, bulkErr)
		}
		if s.Sessions[sessionIDHash(currentID)] == nil {
			t.Fatalf("iteration %d JSON bulk revoke removed current session", i)
		}
		if s.Sessions[sessionIDHash(otherID)] != nil {
			t.Fatalf("iteration %d JSON individual/bulk revoke left other session", i)
		}
	}
}

func TestPostgresConcurrentIndividualAndBulkRevocationSerialize(t *testing.T) {
	s, _ := billingTestStores(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const iterations = 20
	for i := 0; i < iterations; i++ {
		email := "pg-individual-bulk-revoke-" + strconv.Itoa(i) + "@example.test"
		currentID := "pg-revoke-current-" + strconv.Itoa(i) + "-" + newID()
		otherID := "pg-revoke-other-" + strconv.Itoa(i) + "-" + newID()
		if err := (&authService{store: s}).persistSession(currentID, &session{Email: email, SessionID: "current-" + strconv.Itoa(i), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if err := (&authService{store: s}).persistSession(otherID, &session{Email: email, SessionID: "other-" + strconv.Itoa(i), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var individualErr, bulkErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, individualErr = s.revokeManagedSession(ctx, email, "other-"+strconv.Itoa(i))
		}()
		go func() {
			defer wg.Done()
			<-start
			_, bulkErr = s.revokeOtherManagedSessions(ctx, email, sessionIDHash(currentID))
		}()
		close(start)
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatalf("iteration %d PostgreSQL individual/bulk revoke deadlocked", i)
		}
		if individualErr != nil && !errors.Is(individualErr, errManagedSessionNotFound) {
			t.Fatalf("iteration %d PostgreSQL individual revoke=%v", i, individualErr)
		}
		if bulkErr != nil {
			t.Fatalf("iteration %d PostgreSQL bulk revoke=%v", i, bulkErr)
		}
		var currentCount, otherCount int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(currentID)).Scan(&currentCount); err != nil {
			t.Fatal(err)
		}
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(otherID)).Scan(&otherCount); err != nil {
			t.Fatal(err)
		}
		if currentCount != 1 || otherCount != 0 {
			t.Fatalf("iteration %d PostgreSQL revoke left current/other=%d/%d, want 1/0", i, currentCount, otherCount)
		}
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)", sessionIDHash(currentID), sessionIDHash(otherID)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestJSONHTTPIndividualRevokeSaveFailureReturns503AndPreservesRecord(t *testing.T) {
	s := newJSONSaveFailureStore(t)
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	cookieID := "json-http-individual-revoke-cookie"
	currentHash := sessionIDHash(cookieID)
	current := &StoredSession{Email: "json-http-individual-revoke@example.test", SessionID: "public-json-revoke", ExpiresAt: time.Now().Add(time.Hour), CreatedAt: time.Now(), LastSeenAt: time.Now()}
	s.Sessions[currentHash] = current
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/customer/sessions/public-json-revoke", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookieID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("JSON individual revoke HTTP=%d body=%s, want 503", rec.Code, rec.Body)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("failed JSON individual revoke emitted cookie invalidation")
	}
	if s.Sessions[currentHash] != current {
		t.Fatal("failed JSON individual revoke did not restore session record")
	}
}

func TestJSONHTTPMultiCookieLogoutSaveFailureIsAtomicAndKeepsCookies(t *testing.T) {
	s := newJSONSaveFailureStore(t)
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	firstID, secondID := "json-http-logout-first", "json-http-logout-second"
	firstHash, secondHash := sessionIDHash(firstID), sessionIDHash(secondID)
	now := time.Now()
	first := &StoredSession{Email: "json-http-logout@example.test", SessionID: "first", ExpiresAt: now.Add(time.Hour), CreatedAt: now, LastSeenAt: now}
	second := &StoredSession{Email: "json-http-logout@example.test", SessionID: "second", ExpiresAt: now.Add(time.Hour), CreatedAt: now, LastSeenAt: now}
	s.Sessions[firstHash], s.Sessions[secondHash] = first, second
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: firstID})
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: secondID})
	rec := httptest.NewRecorder()
	auth.handleLogout(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("JSON multi-cookie logout HTTP=%d body=%s, want 503", rec.Code, rec.Body)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("failed JSON multi-cookie logout emitted cookie invalidation")
	}
	if s.Sessions[firstHash] != first || s.Sessions[secondHash] != second {
		t.Fatal("failed JSON multi-cookie logout did not restore both session records")
	}
}
func TestPostgresHTTPMultiAccountLogoutFailureRollsBackAllAccounts(t *testing.T) {
	s,_:=billingTestStores(t)
	auth:=newAuthService(OIDCConfig{},nil);auth.store=s
	firstID,secondID:="pg-multi-account-first-"+newID(),"pg-multi-account-second-"+newID()
	firstEmail,secondEmail:="a-multi-account@example.test","z-multi-account@example.test"
	if err:=auth.persistSession(firstID,&session{Email:firstEmail,SessionID:"first",ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
	if err:=auth.persistSession(secondID,&session{Email:secondEmail,SessionID:"second",ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
	firstHash,secondHash:=sessionIDHash(firstID),sessionIDHash(secondID)
	triggerName:="zillbill_multi_account_logout_fail_"+newID()
	functionName:=triggerName+"_fn"
	if _,err:=s.pg.Exec(context.Background(),"CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+secondHash+"' THEN RAISE EXCEPTION 'synthetic cross-account logout failure'; END IF; RETURN OLD; END $$");err!=nil{t.Fatal(err)}
	if _,err:=s.pg.Exec(context.Background(),"CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()");err!=nil{t.Fatal(err)}
	t.Cleanup(func(){_,_=s.pg.Exec(context.Background(),"DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions");_,_=s.pg.Exec(context.Background(),"DROP FUNCTION IF EXISTS "+functionName+"()");_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)",firstHash,secondHash)})
	req:=httptest.NewRequest(http.MethodPost,"/api/v1/auth/logout",nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:firstID})
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:secondID})
	rec:=httptest.NewRecorder();auth.handleLogout(rec,req)
	if rec.Code!=http.StatusServiceUnavailable{t.Fatalf("cross-account logout HTTP=%d body=%s, want 503",rec.Code,rec.Body)}
	if len(rec.Result().Cookies())!=0{t.Fatal("failed cross-account logout emitted cookie invalidation")}
	for _,hash:=range []string{firstHash,secondHash}{var count int;if err:=s.pg.QueryRow(context.Background(),"SELECT count(*) FROM auth_sessions WHERE id_hash=$1",hash).Scan(&count);err!=nil{t.Fatal(err)};if count!=1{t.Fatalf("cross-account logout failure left %d rows for %s, want 1",count,hash)}}
}

func TestJSONHTTPMultiAccountLogoutSaveFailureRollsBackAllAccounts(t *testing.T) {
	s:=newJSONSaveFailureStore(t)
	auth:=newAuthService(OIDCConfig{},nil);auth.store=s
	firstID,secondID:="json-multi-account-first","json-multi-account-second"
	firstHash,secondHash:=sessionIDHash(firstID),sessionIDHash(secondID)
	now:=time.Now()
	first:=&StoredSession{Email:"a-json-multi-account@example.test",SessionID:"first",ExpiresAt:now.Add(time.Hour),CreatedAt:now,LastSeenAt:now}
	second:=&StoredSession{Email:"z-json-multi-account@example.test",SessionID:"second",ExpiresAt:now.Add(time.Hour),CreatedAt:now,LastSeenAt:now}
	s.Sessions[firstHash],s.Sessions[secondHash]=first,second
	req:=httptest.NewRequest(http.MethodPost,"/api/v1/auth/logout",nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:firstID})
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:secondID})
	rec:=httptest.NewRecorder();auth.handleLogout(rec,req)
	if rec.Code!=http.StatusServiceUnavailable{t.Fatalf("JSON cross-account logout HTTP=%d body=%s, want 503",rec.Code,rec.Body)}
	if len(rec.Result().Cookies())!=0{t.Fatal("failed JSON cross-account logout emitted cookie invalidation")}
	if s.Sessions[firstHash]!=first || s.Sessions[secondHash]!=second{t.Fatal("failed JSON cross-account logout did not restore both account sessions")}
}

// A failure after the password UPDATE but during session deletion must roll
// back both mutations in the same PostgreSQL transaction. This complements the
// UPDATE-trigger failure test, which fails before the session DELETE is reached.
func TestPostgresPasswordChangeDeleteFailureRollsBackPasswordAndSessions(t *testing.T) {
 s, _ := billingTestStores(t)
 ctx := context.Background()
 fixture := seedBillingFixture(t, s, "password-change-delete-failure", time.Now().UTC())
 email := fixture.slug + "@example.test"
 oldPassword := "OldPass123"
 if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())", newID(), email, regressionLegacyPasswordHash(oldPassword)); err != nil { t.Fatal(err) }
 currentID := "password-delete-failure-current-" + newID()
 otherID := "password-delete-failure-other-" + newID()
 auth := &authService{store:s}
 if err := auth.persistSession(currentID, &session{Email:email, SessionID:"current", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
 if err := auth.persistSession(otherID, &session{Email:email, SessionID:"other", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
 currentHash, otherHash := sessionIDHash(currentID), sessionIDHash(otherID)
 triggerName := "zillbill_password_delete_fail_" + newID()
 functionName := triggerName + "_fn"
 if _, err := s.pg.Exec(ctx, "CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+otherHash+"' THEN RAISE EXCEPTION 'synthetic password session deletion failure'; END IF; RETURN OLD; END $$"); err != nil { t.Fatal(err) }
 if _, err := s.pg.Exec(ctx, "CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()"); err != nil { t.Fatal(err) }
 t.Cleanup(func() {
  _, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions")
  _, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+functionName+"()")
  _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)", currentHash, otherHash)
  _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE email=$1", email)
 })
 count, err := s.changeCustomerPassword(ctx, email, oldPassword, "NewStrongPass123", currentHash, time.Now())
 if count != 0 || !errors.Is(err, errAuthStoreUnavailable) { t.Fatalf("password change delete failure=(%d,%v), want storage unavailable", count, err) }
 var storedHash string
 if err := s.pg.QueryRow(ctx, "SELECT password_hash FROM auth_users WHERE email=$1", email).Scan(&storedHash); err != nil { t.Fatal(err) }
 if ok, _ := verifyPassword(storedHash, oldPassword); !ok { t.Fatal("session-delete failure did not roll back password hash") }
 var currentCount, otherCount int
 if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", currentHash).Scan(&currentCount); err != nil { t.Fatal(err) }
 if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", otherHash).Scan(&otherCount); err != nil { t.Fatal(err) }
 if currentCount != 1 || otherCount != 1 { t.Fatalf("session-delete failure left current/other rows=%d/%d, want 1/1", currentCount, otherCount) }
}
