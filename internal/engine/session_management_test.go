package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCustomerAccountManagement(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	runCustomerAccountManagement(t, s)
}

func TestCustomerAccountManagementPostgres(t *testing.T) {
	dsn := os.Getenv("ZILLBILL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires disposable Postgres database")
	}
	s, err := NewPostgresStore(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	runCustomerAccountManagement(t, s)
}

func runCustomerAccountManagement(t *testing.T, s *Store) {
	t.Helper()
	now := time.Now().UTC()
	cfg := OIDCConfig{AuthMode: "both", LoginRateLimit: -1, SignupRateLimit: -1}
	auth := newAuthService(cfg, newOIDCVerifier(cfg))
	h := handlerWithAuth(s, cfg, auth)

	makeOwner := func(label string, ua string) (*Workspace, string) {
		t.Helper()
		email := label + "-" + newID() + "@example.test"
		ws, _, err := s.Onboard(context.Background(), email, label, label+" Restaurant "+newID(), "starter", false, Onboarding{OwnerName: label, BranchName: "Main"}, now)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.SetOwnPassword(context.Background(), email, label, "OldStr0ngPass123", now); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "https://app.zillbill.com/dashboard", nil)
		req.Header.Set("User-Agent", ua)
		if _, err = auth.createSessionForRequest(rec, req, email, label, 0); err != nil {
			t.Fatal(err)
		}
		return ws, sessionCookieValue(t, rec)
	}

	one, cookie1 := makeOwner("ownerone", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/130.0.0.0 Safari/537.36")
	two, cookie2 := makeOwner("ownertwo", "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Version/18.0 Mobile Safari/604.1")

	call := func(method, path, body, cookie, origin string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/130.0.0.0 Safari/537.36")
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s want %d got %d: %s", method, path, want, rec.Code, rec.Body.String())
		}
		return rec
	}

	call("GET", "/api/v1/customer/profile", "", "", "", 401)
	var profileResult struct {
		Profile CustomerProfile `json:"profile"`
	}
	rec := call("GET", "/api/v1/customer/profile", "", ""+cookie1, "", 200)
	if err := json.Unmarshal(rec.Body.Bytes(), &profileResult); err != nil {
		t.Fatal(err)
	}
	if profileResult.Profile.Email != one.Account.Email || profileResult.Profile.DisplayName != "ownerone" || !profileResult.Profile.HasPassword {
		t.Fatalf("unexpected initial profile: %+v", profileResult.Profile)
	}
	call("PUT", "/api/v1/customer/profile", `{"display_name":"Updated Owner","phone":"+1 (555) 123-4567"}`, cookie1, "https://app.zillbill.com", 200)
	rec = call("GET", "/api/v1/auth/me", "", cookie1, "", 200)
	if !strings.Contains(rec.Body.String(), `"name":"Updated Owner"`) {
		t.Fatalf("session name did not update: %s", rec.Body.String())
	}
	ws, err := s.WorkspaceByEmail(context.Background(), one.Account.Email)
	if err != nil || ws == nil || ws.Account.OwnerName != "Updated Owner" {
		t.Fatal("SaaS account owner name did not update")
	}
	if s.pg == nil {
		for _, u := range s.AuthUsers {
			if u.Email == one.Account.Email && u.Phone != "+1 (555) 123-4567" {
				t.Fatal("auth phone did not update")
			}
		}
	}

	// Unsafe profile and session writes must reject a foreign browser origin.
	call("PUT", "/api/v1/customer/profile", `{"display_name":"Blocked","phone":""}`, cookie1, "https://evil.example", 403)
	call("DELETE", "/api/v1/customer/sessions", `{}`, cookie1, "https://evil.example", 403)

	secondRec := httptest.NewRecorder()
	secondReq := httptest.NewRequest(http.MethodGet, "https://app.zillbill.com/dashboard", nil)
	secondReq.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Version/18.0 Mobile Safari/604.1")
	if _, err := auth.createSessionForRequest(secondRec, secondReq, one.Account.Email, "Updated Owner", 0); err != nil {
		t.Fatal(err)
	}
	cookieSecond := sessionCookieValue(t, secondRec)
	rec = call("GET", "/api/v1/customer/sessions", "", ""+cookie1, "", 200)
	var sessionsResult struct {
		Sessions []ManagedCustomerSession `json:"sessions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sessionsResult); err != nil {
		t.Fatal(err)
	}
	if len(sessionsResult.Sessions) != 2 {
		t.Fatalf("expected two sessions: %+v", sessionsResult.Sessions)
	}
	var secondID string
	currentCount := 0
	for _, item := range sessionsResult.Sessions {
		if item.Current {
			currentCount++
		}
		if strings.Contains(item.Device, "iPhone") {
			secondID = item.ID
		}
	}
	if currentCount != 1 || secondID == "" || strings.Contains(rec.Body.String(), cookie1) || strings.Contains(rec.Body.String(), cookieSecond) {
		t.Fatalf("session list leaked cookie or missed device metadata: %s", rec.Body.String())
	}
	call("DELETE", "/api/v1/customer/sessions/"+secondID, `{}`, cookie2, "https://app.zillbill.com", 404)
	call("DELETE", "/api/v1/customer/sessions/"+secondID, `{}`, cookie1, "https://app.zillbill.com", 200)
	call("GET", "/api/v1/auth/me", "", cookieSecond, "", 401)

	thirdRec := httptest.NewRecorder()
	thirdReq := httptest.NewRequest(http.MethodGet, "https://app.zillbill.com/dashboard", nil)
	thirdReq.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) Firefox/132.0")
	if _, err := auth.createSessionForRequest(thirdRec, thirdReq, one.Account.Email, "Updated Owner", 0); err != nil {
		t.Fatal(err)
	}
	cookieThird := sessionCookieValue(t, thirdRec)
	rec = call("DELETE", "/api/v1/customer/sessions", `{}`, cookie1, "https://app.zillbill.com", 200)
	if !strings.Contains(rec.Body.String(), `"revoked":1`) {
		t.Fatalf("expected one other session revoked: %s", rec.Body.String())
	}
	call("GET", "/api/v1/auth/me", "", cookie1, "", 200)
	call("GET", "/api/v1/auth/me", "", cookieThird, "", 401)

	fourthRec := httptest.NewRecorder()
	fourthReq := httptest.NewRequest(http.MethodGet, "https://app.zillbill.com/dashboard", nil)
	if _, err := auth.createSessionForRequest(fourthRec, fourthReq, one.Account.Email, "Updated Owner", 0); err != nil {
		t.Fatal(err)
	}
	cookieFourth := sessionCookieValue(t, fourthRec)
	call("POST", "/api/v1/customer/password/change", `{"current_password":"WrongPass123","new_password":"NewStr0ngPass123"}`, cookie1, "https://app.zillbill.com", 401)
	call("POST", "/api/v1/customer/password/change", `{"current_password":"OldStr0ngPass123","new_password":"weak"}`, cookie1, "https://app.zillbill.com", 400)
	rec = call("POST", "/api/v1/customer/password/change", `{"current_password":"OldStr0ngPass123","new_password":"NewStr0ngPass123"}`, cookie1, "https://app.zillbill.com", 200)
	if !strings.Contains(rec.Body.String(), `"other_sessions_revoked":1`) {
		t.Fatalf("expected other session revoked: %s", rec.Body.String())
	}
	call("GET", "/api/v1/auth/me", "", cookie1, "", 200)
	call("GET", "/api/v1/auth/me", "", cookieFourth, "", 401)
	call("POST", "/api/v1/auth/login", `{"email":"`+one.Account.Email+`","password":"OldStr0ngPass123"}`, "", "", 401)
	call("POST", "/api/v1/auth/login", `{"email":"`+one.Account.Email+`","password":"NewStr0ngPass123"}`, "", "", 200)

	rec = call("GET", "/api/v1/customer/security-events?limit=50", "", ""+cookie1, "", 200)
	if !strings.Contains(rec.Body.String(), `"profile_update"`) || !strings.Contains(rec.Body.String(), `"password_change"`) || !strings.Contains(rec.Body.String(), `"session_revoked"`) {
		t.Fatalf("security history missing events: %s", rec.Body.String())
	}
	rec = call("GET", "/api/v1/customer/security-events?limit=50", "", ""+cookie2, "", 200)
	if strings.Contains(rec.Body.String(), one.Account.Email) || strings.Contains(rec.Body.String(), `"profile_update"`) {
		t.Fatalf("security events leaked across accounts: %s", rec.Body.String())
	}

	if s.pg != nil {
		ctx := context.Background()
		_, _ = s.pg.Exec(ctx, `DELETE FROM auth_sessions WHERE email=$1`, one.Account.Email)
		_, _ = s.pg.Exec(ctx, `DELETE FROM auth_sessions WHERE email=$1`, two.Account.Email)
		_, _ = s.pg.Exec(ctx, `DELETE FROM auth_audit WHERE email=$1 OR email=$2`, one.Account.Email, two.Account.Email)
		_, _ = s.pg.Exec(ctx, `DELETE FROM customer_profiles WHERE email=$1 OR email=$2`, one.Account.Email, two.Account.Email)
		_, _ = s.pg.Exec(ctx, `DELETE FROM auth_users WHERE email=$1 OR email=$2`, one.Account.Email, two.Account.Email)
		for _, accountID := range []string{one.Account.ID, two.Account.ID} {
			_, _ = s.pg.Exec(ctx, `DELETE FROM customer_plan_changes WHERE account_id=$1`, accountID)
			_, _ = s.pg.Exec(ctx, `DELETE FROM reminders WHERE account_id=$1`, accountID)
			_, _ = s.pg.Exec(ctx, `DELETE FROM invoices WHERE account_id=$1`, accountID)
			_, _ = s.pg.Exec(ctx, `DELETE FROM tenants WHERE account_id=$1`, accountID)
			_, _ = s.pg.Exec(ctx, `DELETE FROM subscriptions WHERE account_id=$1`, accountID)
			_, _ = s.pg.Exec(ctx, `DELETE FROM accounts WHERE id=$1`, accountID)
		}
	}
}
