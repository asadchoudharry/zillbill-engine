package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type authTestMailer struct{ links chan string }

func (m authTestMailer) Send(to, subject, htmlBody, textBody string) error {
	parts := strings.Split(textBody, "#token=")
	if len(parts) == 2 {
		m.links <- parts[1]
	}
	return nil
}

func TestOwnAuthRecoveryAndAudit(t *testing.T) {
	s, _ := NewStore("")
	runOwnRecovery(t, s)
}

func TestOwnAuthRecoveryPostgres(t *testing.T) {
	dsn := os.Getenv("ZILLBILL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ZILLBILL_TEST_DATABASE_URL not set; requires dedicated disposable database")
	}
	s, err := NewPostgresStore(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	runOwnRecovery(t, s)
}

func runOwnRecovery(t *testing.T, s *Store) {
	t.Helper()
	now := time.Now().UTC()
	var nowMu sync.RWMutex
	nowFn := func() time.Time {
		nowMu.RLock()
		defer nowMu.RUnlock()
		return now
	}
	advanceNow := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}
	mailer := authTestMailer{make(chan string, 8)}
	cfg := OIDCConfig{AuthMode: "both", AuthMailer: mailer, Now: nowFn, LoginRateLimit: -1, SignupRateLimit: -1}
	h := HandlerWithConfig(s, cfg)
	email := "recovery-" + newID() + "@test.example"
	defer s.DeleteAuthUser(email)
	call := func(method, path string, body any, cookie string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		return ownAuthCall(t, h, method, "/api/v1/auth/"+path, string(b), cookie)
	}
	link := func() string {
		t.Helper()
		select {
		case token := <-mailer.links:
			return token
		case <-time.After(5 * time.Second):
			t.Fatal("mail not delivered")
			return ""
		}
	}
	require := func(rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("want %d got %d %s", want, rec.Code, rec.Body)
		}
	}
	pw := "OldStr0ngPassword"
	rec := call("POST", "register", map[string]string{"name": "Test Owner", "email": email, "password": pw}, "")
	require(rec, 201)
	cookie := sessionCookieValue(t, rec)
	verify := link()
	if strings.Contains(rec.Body.String(), verify) {
		t.Fatal("verification token leaked")
	}
	require(call("POST", "verify/confirm", map[string]string{"token": verify}, ""), 200)
	require(call("POST", "verify/confirm", map[string]string{"token": verify}, ""), 400)
	rec = call("GET", "me", nil, cookie)
	require(rec, 200)
	if !strings.Contains(rec.Body.String(), `"email_verified":true`) {
		t.Fatal("verification missing")
	}
	h2 := HandlerWithConfig(s, cfg)
	require(ownAuthCall(t, h2, "GET", "/api/v1/auth/me", "", cookie), 200)
	unknown := call("POST", "reset/request", map[string]string{"email": "unknown-" + newID() + "@test.example"}, "")
	known := call("POST", "reset/request", map[string]string{"email": email}, "")
	require(known, 200)
	require(unknown, 200)
	if known.Body.String() != unknown.Body.String() {
		t.Fatal("reset responses differ")
	}
	reset := link()
	advanceNow(61 * time.Minute)
	require(call("POST", "reset/confirm", map[string]string{"token": reset, "password": "NewStr0ngPassword"}, ""), 400)
	require(call("POST", "reset/request", map[string]string{"email": email}, ""), 200)
	reset = link()
	require(call("POST", "reset/confirm", map[string]string{"token": reset, "password": "NewStr0ngPassword"}, ""), 200)
	require(call("POST", "reset/confirm", map[string]string{"token": reset, "password": "NewStr0ngPassword"}, ""), 400)
	require(ownAuthCall(t, h2, "GET", "/api/v1/auth/me", "", cookie), 401)
	require(call("POST", "login", map[string]string{"email": email, "password": pw}, ""), 401)
	rec = call("POST", "login", map[string]string{"email": email, "password": "NewStr0ngPassword"}, "")
	require(rec, 200)
	cookie = sessionCookieValue(t, rec)
	require(ownAuthCall(t, h, "GET", "/api/v1/admin/auth-audit", "", cookie), 403)
	require(call("POST", "register", map[string]string{"name": "Reserved", "email": MasterAdminEmail, "password": pw}, ""), 409)
	req := httptest.NewRequest("GET", "/api/v1/admin/auth-audit", nil)
	req.Header.Set("X-Admin-Email", MasterAdminEmail)
	admin := HandlerWithConfig(s, OIDCConfig{AllowHeaderAdmin: true})
	rec = httptest.NewRecorder()
	admin.ServeHTTP(rec, req)
	require(rec, 200)
	if !strings.Contains(rec.Body.String(), `"action":"reset"`) || strings.Contains(rec.Body.String(), reset) || strings.Contains(rec.Body.String(), pw) {
		t.Fatal("audit missing or leaks secret")
	}
	require(call("POST", "logout", nil, cookie), 200)
}

func TestTurnstileOwnLogin(t *testing.T) {
	verifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": r.Form.Get("response") == "valid-test-token", "hostname": "zillbill.com"})
	}))
	defer verifier.Close()
	s, _ := NewStore("")
	h := HandlerWithConfig(s, OIDCConfig{TurnstileSiteKey: "public-test-key", TurnstileSecretKey: "test-secret", TurnstileVerifyURL: verifier.URL})
	rec := ownAuthCall(t, h, "GET", "/api/v1/auth/mode", "", "")
	if !strings.Contains(rec.Body.String(), "public-test-key") || strings.Contains(rec.Body.String(), "test-secret") {
		t.Fatal("invalid public mode")
	}
	body := `{"name":"Owner","email":"turnstile@test.example","password":"Str0ngPassw0rd"}`
	if rec = ownAuthCall(t, h, "POST", "/api/v1/auth/register", body, ""); rec.Code != 400 {
		t.Fatalf("missing challenge %d", rec.Code)
	}
	body = strings.TrimSuffix(body, "}") + `,"turnstile_token":"valid-test-token"}`
	if rec = ownAuthCall(t, h, "POST", "/api/v1/auth/register", body, ""); rec.Code != 201 {
		t.Fatalf("valid challenge %d %s", rec.Code, rec.Body)
	}
}


func TestAuthAuditJSONPersistenceFailureRestoresSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth-state.json")
	s, err := NewStore(path)
	if err != nil { t.Fatal(err) }
	if err := s.save(); err != nil { t.Fatal(err) }
	before, err := os.ReadFile(path)
	if err != nil { t.Fatal(err) }
	s.path = filepath.Join(t.TempDir(), "blocked-state")
	if err := os.Mkdir(s.path, 0700); err != nil { t.Fatal(err) }
	if err := s.recordAuthAudit("audit@example.test", "login", "success", time.Now().UTC()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("audit persistence error=%v, want errAuthStoreUnavailable", err)
	}
	after, err := os.ReadFile(path)
	if err != nil { t.Fatal(err) }
	if !bytes.Equal(before, after) || len(s.AuthAudit) != 0 {
		t.Fatal("failed audit persistence changed snapshot or retained unsaved event")
	}
}

func TestAuthTokenIssueJSONPersistenceFailureRestoresPreviousToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token-state.json")
	s, err := NewStore(path)
	if err != nil { t.Fatal(err) }
	if s.AuthTokens == nil {
		s.AuthTokens = map[string]*AuthToken{}
	}
	s.AuthUsers["auth"] = &AuthUser{ID:"auth",Email:"token@example.test",Name:"Owner"}
	if err := s.save(); err != nil { t.Fatal(err) }
	old := &AuthToken{Email:"token@example.test",Purpose:"verify",Hash:"old",ExpiresAt:time.Now().Add(time.Hour)}
	s.AuthTokens["verify:token@example.test"] = old
	if err := s.save(); err != nil { t.Fatal(err) }
	s.path = filepath.Join(t.TempDir(), "blocked-state")
	if err := os.Mkdir(s.path, 0700); err != nil { t.Fatal(err) }
	if _, err := s.issueAuthToken("token@example.test", "verify", time.Now().UTC()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("token persistence error=%v, want errAuthStoreUnavailable", err)
	}
	if s.AuthTokens["verify:token@example.test"] != old {
		t.Fatal("failed token persistence did not restore previous token")
	}
}


func TestJSONAuthAuditReadSortsAndCapsEvents(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 105; i++ {
		createdAt := base.Add(time.Duration(i) * time.Second)
		if i == 103 {
			createdAt = base.Add(104 * time.Second)
		}
		s.AuthAudit = append(s.AuthAudit, AuthAuditEvent{
			ID: fmt.Sprintf("audit-%03d", i), Email: "audit@example.test",
			Action: "login", Outcome: "success", CreatedAt: createdAt,
		})
	}
	h := HandlerWithConfig(s, OIDCConfig{AllowHeaderAdmin: true})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/auth-audit", nil)
	req.Header.Set("X-Admin-Email", MasterAdminEmail)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit read HTTP=%d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("audit read Cache-Control=%q, want no-store", rec.Header().Get("Cache-Control"))
	}
	var payload struct {
		Events []AuthAuditEvent `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Events) != 100 {
		t.Fatalf("audit read returned %d events, want 100", len(payload.Events))
	}
	if payload.Events[0].ID != "audit-104" || payload.Events[1].ID != "audit-103" || payload.Events[99].ID != "audit-005" {
		t.Fatalf("audit ordering/limit incorrect: first=%s last=%s", payload.Events[0].ID, payload.Events[99].ID)
	}
	if len(s.AuthAudit) != 105 {
		t.Fatalf("read mutated audit history: retained %d events, want 105", len(s.AuthAudit))
	}
}

func TestPostgresAuthTokenAndAuditStorageFailuresMapToUnavailable(t *testing.T) {
	s, other := billingTestStores(t)
	ctx := context.Background()
	f := seedBillingFixture(t, s, "auth-audit-storage-failure", time.Now().UTC())
	email := f.slug + "@example.test"
	if _, err := s.pg.Exec(ctx, `INSERT INTO auth_users(id,email,name,phone,password_hash,created_at)
		VALUES($1,$2,'Owner','',$3,now())`, newID(), email, "test-password-hash"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "ALTER TABLE auth_tokens RENAME TO auth_tokens_unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.issueAuthToken(email, "reset", time.Now().UTC()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("PostgreSQL token issuance error=%v, want errAuthStoreUnavailable", err)
	}
	if _, err := s.pg.Exec(ctx, "ALTER TABLE auth_tokens_unavailable RENAME TO auth_tokens"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "ALTER TABLE auth_audit RENAME TO auth_audit_unavailable"); err != nil {
		t.Fatal(err)
	}
	if err := other.recordAuthAudit(email, "login", "success", time.Now().UTC()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("PostgreSQL audit write error=%v, want errAuthStoreUnavailable", err)
	}
	h := HandlerWithConfig(other, OIDCConfig{AllowHeaderAdmin: true})
	read := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/auth-audit", nil)
		req.Header.Set("X-Admin-Email", MasterAdminEmail)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := read()
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "Audit unavailable") ||
		strings.Contains(rec.Body.String(), "auth_audit_unavailable") {
		t.Fatalf("missing audit table HTTP=%d body=%s, want generic 503", rec.Code, rec.Body.String())
	}
	if _, err := s.pg.Exec(ctx, `CREATE TABLE auth_audit (
		id TEXT NOT NULL, email TEXT NOT NULL, action TEXT NOT NULL, outcome TEXT NOT NULL, created_at BIGINT NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, `INSERT INTO auth_audit(id,email,action,outcome,created_at)
		VALUES('scan-failure','audit@example.test','login','success',1)`); err != nil {
		t.Fatal(err)
	}
	rec = read()
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "Audit unavailable") {
		t.Fatalf("audit scan failure HTTP=%d body=%s, want generic 503", rec.Code, rec.Body.String())
	}
}


func TestAuthAuditReadRequiresMasterAdmin(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	h := HandlerWithConfig(s, OIDCConfig{AllowHeaderAdmin: true})
	for _, tc := range []struct {
		name  string
		email string
	}{
		{name: "missing admin identity"},
		{name: "non-master identity", email: "customer@example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/auth-audit", nil)
			if tc.email != "" {
				req.Header.Set("X-Admin-Email", tc.email)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("unauthorized audit read HTTP=%d body=%s, want 403", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestPostgresAuthAuditReadSortsAndCapsEvents(t *testing.T) {
	s, other := billingTestStores(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 105; i++ {
		createdAt := base.Add(time.Duration(i) * time.Second)
		if i == 103 {
			createdAt = base.Add(104 * time.Second)
		}
		if _, err := s.pg.Exec(ctx, `INSERT INTO auth_audit(id,email,action,outcome,created_at)
			VALUES($1,$2,'login','success',$3)`, fmt.Sprintf("audit-%03d", i), "audit@example.test", createdAt); err != nil {
			t.Fatal(err)
		}
	}
	h := HandlerWithConfig(other, OIDCConfig{AllowHeaderAdmin: true})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/auth-audit", nil)
	req.Header.Set("X-Admin-Email", MasterAdminEmail)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PostgreSQL audit read HTTP=%d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("PostgreSQL audit Cache-Control=%q, want no-store", rec.Header().Get("Cache-Control"))
	}
	var payload struct {
		Events []AuthAuditEvent `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Events) != 100 {
		t.Fatalf("PostgreSQL audit read returned %d events, want 100", len(payload.Events))
	}
	if payload.Events[0].ID != "audit-104" || payload.Events[1].ID != "audit-103" || payload.Events[99].ID != "audit-005" {
		t.Fatalf("PostgreSQL audit ordering/limit incorrect: first=%s second=%s last=%s",
			payload.Events[0].ID, payload.Events[1].ID, payload.Events[99].ID)
	}
}


func TestPostgresAuthTokenIssueFailurePreservesPreviousRecord(t *testing.T) {
	s, _ := billingTestStores(t)
	ctx := context.Background()
	email := "issue-rollback-" + newID() + "@example.test"
	if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at,email_verified) VALUES($1,$2,'Owner','111',$3,now(),FALSE)", newID(), email, regressionLegacyPasswordHash("OldStrongPass123")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.pg.Exec(ctx, "DELETE FROM auth_tokens WHERE email=$1", email)
		_, _ = s.pg.Exec(ctx, "DELETE FROM auth_users WHERE email=$1", email)
	})
	for _, purpose := range []string{"reset", "verify"} {
		t.Run(purpose, func(t *testing.T) {
			now := time.Now().UTC()
			if _, err := s.issueAuthToken(email, purpose, now); err != nil {
				t.Fatal(err)
			}
			var beforeHash, afterHash string
			var beforeExpiry, afterExpiry time.Time
			if err := s.pg.QueryRow(ctx, "SELECT token_hash,expires_at FROM auth_tokens WHERE email=$1 AND purpose=$2", email, purpose).Scan(&beforeHash, &beforeExpiry); err != nil {
				t.Fatal(err)
			}
			// A closed independent connection pool simulates storage unavailability
			// without altering the healthy fixture or other test records.
			other, err := NewPostgresStore(ctx, os.Getenv("ZILLBILL_TEST_DATABASE_URL"))
			if err != nil {
				t.Fatal(err)
			}
			other.pg.Close()
			if issued, err := other.issueAuthToken(email, purpose, now.Add(time.Minute)); issued != "" || !errors.Is(err, errAuthStoreUnavailable) {
				t.Fatal("failed issuance must return storage unavailable and no token")
			}
			if err := s.pg.QueryRow(ctx, "SELECT token_hash,expires_at FROM auth_tokens WHERE email=$1 AND purpose=$2", email, purpose).Scan(&afterHash, &afterExpiry); err != nil {
				t.Fatal(err)
			}
			if beforeHash != afterHash || !beforeExpiry.Equal(afterExpiry) {
				t.Fatal("failed issuance changed the existing token record")
			}
		})
	}
}

func TestPostgresAuthTokenIssueStatementRollback(t *testing.T) {
	s, other := billingTestStores(t)
	ctx := context.Background()
	email := "issue-statement-" + newID() + "@example.test"
	if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at,email_verified) VALUES($1,$2,'Owner','111',$3,now(),FALSE)", newID(), email, regressionLegacyPasswordHash("OldStrongPass123")); err != nil {
		t.Fatal(err)
	}
	unrelated := "issue-unrelated-" + newID() + "@example.test"
	if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at,email_verified) VALUES($1,$2,'Owner','111',$3,now(),FALSE)", newID(), unrelated, regressionLegacyPasswordHash("OldStrongPass123")); err != nil {
		t.Fatal(err)
	}
	for _, purpose := range []string{"reset", "verify"} {
		t.Run(purpose, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Microsecond)
			if _, err := other.issueAuthToken(email, purpose, now); err != nil {
				t.Fatal(err)
			}
			read := func() (string, time.Time, int) {
				t.Helper()
				var hash string
				var expiry time.Time
				var count int
				if err := s.pg.QueryRow(ctx, "SELECT token_hash,expires_at FROM auth_tokens WHERE email=$1 AND purpose=$2", email, purpose).Scan(&hash, &expiry); err != nil {
					t.Fatal(err)
				}
				if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_tokens WHERE email=$1 AND purpose=$2", email, purpose).Scan(&count); err != nil {
					t.Fatal(err)
				}
				return hash, expiry, count
			}
			beforeHash, beforeExpiry, beforeCount := read()
			if _, err := other.issueAuthToken(unrelated, purpose, now); err != nil {
				t.Fatal(err)
			}
			// Reject the replacement after the UPDATE has executed, inside
			// PostgreSQL's implicit statement transaction.
			if _, err := s.pg.Exec(ctx, "CREATE FUNCTION reject_test_token_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected token write failure'; END; $$"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := s.pg.Exec(ctx, "DROP FUNCTION IF EXISTS reject_test_token_update() CASCADE"); err != nil {
					t.Error(err)
				}
				var triggerExists, functionExists bool
				if err := s.pg.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid='auth_tokens'::regclass AND tgname='reject_test_token_update'), to_regprocedure('reject_test_token_update()') IS NOT NULL").Scan(&triggerExists, &functionExists); err != nil {
					t.Errorf("inspect failure fixture cleanup: %v", err)
				} else if triggerExists || functionExists {
					t.Errorf("failure fixture remains: trigger=%t function=%t", triggerExists, functionExists)
				}
			})
			if _, err := s.pg.Exec(ctx, "CREATE TRIGGER reject_test_token_update AFTER UPDATE ON auth_tokens FOR EACH ROW WHEN (NEW.email = '" + email + "') EXECUTE FUNCTION reject_test_token_update()"); err != nil {
				t.Fatal(err)
			}
			if token, err := other.issueAuthToken(email, purpose, now.Add(time.Minute)); token != "" || !errors.Is(err, errAuthStoreUnavailable) {
				t.Fatal("failed issuance must return no token and storage unavailable")
			}
			unrelatedToken, err := other.issueAuthToken(unrelated, purpose, now.Add(time.Minute))
			if err != nil || unrelatedToken == "" {
				t.Fatal("fixture trigger blocked unrelated account")
			}
			var unrelatedHash string
			if err := s.pg.QueryRow(ctx, "SELECT token_hash FROM auth_tokens WHERE email=$1 AND purpose=$2", unrelated, purpose).Scan(&unrelatedHash); err != nil || unrelatedHash != sessionIDHash(unrelatedToken) {
				t.Fatal("unrelated account replacement was not persisted")
			}
			hash, expiry, count := read()
			if hash != beforeHash || !expiry.Equal(beforeExpiry) || count != beforeCount || count != 1 {
				t.Fatal("failed statement changed committed token state")
			}
			if _, err := s.pg.Exec(ctx, "DROP TRIGGER reject_test_token_update ON auth_tokens"); err != nil {
				t.Fatal(err)
			}
			var triggerExists bool
			if err := s.pg.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid='auth_tokens'::regclass AND tgname='reject_test_token_update')").Scan(&triggerExists); err != nil || triggerExists {
				t.Fatal("injected trigger remains after cleanup")
			}
			token, err := other.issueAuthToken(email, purpose, now.Add(time.Minute))
			if err != nil || token == "" {
				t.Fatal("issuance did not recover after removing injected failure")
			}
			hash, expiry, count = read()
			if hash != sessionIDHash(token) || hash == beforeHash || !expiry.Equal(beforeExpiry.Add(time.Minute)) || count != 1 {
				t.Fatal("successful retry did not replace exactly one token")
			}
		})
	}
}

func TestAuthTokenIssueJSONRollbackParity(t *testing.T) {
	for _, purpose := range []string{"reset", "verify"} {
		t.Run(purpose, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			s, err := NewStore(path)
			if err != nil {
				t.Fatal(err)
			}
			email := "rollback@example.test"
			s.AuthUsers["auth"] = &AuthUser{ID: "auth", Email: email, Name: "Owner"}
			now := time.Now().UTC()
			if _, err := s.issueAuthToken(email, purpose, now); err != nil {
				t.Fatal(err)
			}
			key := purpose + ":" + email
			old := *s.AuthTokens[key]
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			s.path = filepath.Join(t.TempDir(), "blocked-state")
			if err := os.Mkdir(s.path, 0700); err != nil {
				t.Fatal(err)
			}
			if token, err := s.issueAuthToken(email, purpose, now.Add(time.Minute)); token != "" || !errors.Is(err, errAuthStoreUnavailable) {
				t.Fatal("failed issuance must return no token and storage unavailable")
			}
			current := s.AuthTokens[key]
			if current == nil || current.Hash != old.Hash || !current.ExpiresAt.Equal(old.ExpiresAt) || len(s.AuthTokens) != 1 {
				t.Fatal("failed issuance changed in-memory token state")
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("failed issuance changed committed snapshot")
			}
			s.path = path
			token, err := s.issueAuthToken(email, purpose, now.Add(time.Minute))
			if err != nil || token == "" {
				t.Fatal("issuance did not recover")
			}
			reopened, err := NewStore(path)
			if err != nil {
				t.Fatal(err)
			}
			current = reopened.AuthTokens[key]
			if current == nil || current.Hash != sessionIDHash(token) || current.Hash == old.Hash || !current.ExpiresAt.Equal(old.ExpiresAt.Add(time.Minute)) || len(reopened.AuthTokens) != 1 {
				t.Fatal("successful retry did not persist exactly one replacement")
			}
		})
	}
}

func TestAuthSessionLogoutIsolationAcrossHandlers(t *testing.T) {
	t.Run("json", func(t *testing.T) {
		s, err := NewStore(filepath.Join(t.TempDir(), "sessions.json"))
		if err != nil {
			t.Fatal(err)
		}
		runAuthSessionLogoutIsolation(t, s, s)
	})
	t.Run("postgres", func(t *testing.T) {
		s, other := billingTestStores(t)
		runAuthSessionLogoutIsolation(t, s, other)
	})
}

func runAuthSessionLogoutIsolation(t *testing.T, s, other *Store) {
	t.Helper()
	mailer := authTestMailer{make(chan string, 8)}
	cfg := OIDCConfig{AuthMode: "both", AuthMailer: mailer, LoginRateLimit: -1, SignupRateLimit: -1}
	h := HandlerWithConfig(s, cfg)
	h2 := HandlerWithConfig(other, cfg)
	email := "session-isolation-" + newID() + "@test.example"
	defer s.DeleteAuthUser(email)
	call := func(handler http.Handler, method, path, body, cookie string, want int) *httptest.ResponseRecorder {
		t.Helper()
		rec := ownAuthCall(t, handler, method, "/api/v1/auth/"+path, body, cookie)
		if rec.Code != want {
			t.Fatalf("%s %s: got %d, want %d", method, path, rec.Code, want)
		}
		return rec
	}
	password := "OldStr0ngPassword"
	register, _ := json.Marshal(map[string]string{"name": "Owner", "email": email, "password": password})
	login, _ := json.Marshal(map[string]string{"email": email, "password": password})
	first := sessionCookieValue(t, call(h, "POST", "register", string(register), "", 201))
	second := sessionCookieValue(t, call(h2, "POST", "login", string(login), "", 200))
	if first == second {
		t.Fatal("independent logins returned identical sessions")
	}
	call(h2, "GET", "me", "", first, 200)
	call(h, "GET", "me", "", second, 200)
	call(h2, "POST", "logout", "", first, 200)
	call(h, "GET", "me", "", first, 401)
	call(h2, "GET", "me", "", first, 401)
	call(h, "GET", "me", "", second, 200)
	third := sessionCookieValue(t, call(h, "POST", "login", string(login), "", 200))
	if third == first || third == second {
		t.Fatal("new login reused an existing or revoked session")
	}
	call(h2, "GET", "me", "", third, 200)
	call(h2, "GET", "me", "", first, 401)
	call(h, "POST", "logout", "", second, 200)
	call(h2, "GET", "me", "", second, 401)
	call(h2, "GET", "me", "", third, 200)
	call(h2, "POST", "logout", "", third, 200)
	call(h, "GET", "me", "", third, 401)
	handlers := []http.Handler{h, h2}
	results := make([]*httptest.ResponseRecorder, len(handlers))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, handler := range handlers {
		wg.Add(1)
		go func(i int, handler http.Handler) {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(string(login)))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			results[i] = rec
		}(i, handler)
	}
	close(start)
	wg.Wait()
	cookies := make([]string, len(results))
	for i, rec := range results {
		if rec.Code != http.StatusOK {
			t.Fatalf("concurrent login %d: HTTP %d", i, rec.Code)
		}
		cookies[i] = sessionCookieValue(t, rec)
		call(h, "GET", "me", "", cookies[i], 200)
		call(h2, "GET", "me", "", cookies[i], 200)
	}
	if cookies[0] == cookies[1] {
		t.Fatal("concurrent logins returned identical sessions")
	}
	call(h, "POST", "logout", "", cookies[0], 200)
	call(h2, "GET", "me", "", cookies[0], 401)
	call(h2, "GET", "me", "", cookies[1], 200)
	call(h2, "POST", "logout", "", cookies[1], 200)
	call(h, "GET", "me", "", cookies[1], 401)
}
