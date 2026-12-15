package engine

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"strings"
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
	s.path = filepath.Join(path, "blocked")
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
	s.AuthUsers["auth"] = &AuthUser{ID:"auth",Email:"token@example.test",Name:"Owner"}
	if err := s.save(); err != nil { t.Fatal(err) }
	old := &AuthToken{Email:"token@example.test",Purpose:"verify",Hash:"old",ExpiresAt:time.Now().Add(time.Hour)}
	s.AuthTokens["verify:token@example.test"] = old
	if err := s.save(); err != nil { t.Fatal(err) }
	s.path = filepath.Join(path, "blocked")
	if err := os.Mkdir(s.path, 0700); err != nil { t.Fatal(err) }
	if _, err := s.issueAuthToken("token@example.test", "verify", time.Now().UTC()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("token persistence error=%v, want errAuthStoreUnavailable", err)
	}
	if s.AuthTokens["verify:token@example.test"] != old {
		t.Fatal("failed token persistence did not restore previous token")
	}
}
