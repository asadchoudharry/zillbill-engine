package engine

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func tenantHostRequest(h http.Handler, method, path, host, remote, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Host = host
	req.RemoteAddr = remote
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTenantHostLauncherAndPINFailClosedOnJSONLookupFailures(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	_, _, ten, _, err := s.SignupPlan("owner@example.test", "password123", "Host Cafe", "growth", false,
		Onboarding{BranchName: "Main", StaffPIN: "2468"}, now)
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(s)
	host := ten.Slug + ".zillbill.com"

	// Existing tenant keeps the established launcher and PIN response contracts.
	launcher := tenantHostRequest(h, http.MethodGet, "/", host, "203.0.113.9:1234", "", nil)
	if launcher.Code != http.StatusOK || !bytes.Contains(launcher.Body.Bytes(), []byte("Host Cafe")) {
		t.Fatalf("existing tenant launcher: %d %s", launcher.Code, launcher.Body)
	}
	pin := tenantHostRequest(h, http.MethodPost, "/api/v1/tenant/pin", host, "203.0.113.9:1234", `{"pin":"2468"}`, nil)
	if pin.Code != http.StatusOK || pin.Header().Get("Set-Cookie") == "" {
		t.Fatalf("valid tenant PIN: %d %s", pin.Code, pin.Body)
	}
	missing := tenantHostRequest(h, http.MethodGet, "/", "ghost.zillbill.com", "203.0.113.9:1234", "", nil)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing tenant launcher = %d, want 404: %s", missing.Code, missing.Body)
	}
	missingPIN := tenantHostRequest(h, http.MethodPost, "/api/v1/tenant/pin", "ghost.zillbill.com", "203.0.113.9:1234", `{"pin":"2468"}`, nil)
	if missingPIN.Code != http.StatusNotFound {
		t.Fatalf("missing tenant PIN = %d, want 404: %s", missingPIN.Code, missingPIN.Body)
	}

	// Corrupt JSON store record makes the lookup uncertain, not a false 404.
	s.Tenants["corrupt"] = nil
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/", ""},
		{http.MethodPost, "/api/v1/tenant/pin", `{"pin":"2468"}`},
	} {
		rec := tenantHostRequest(h, tc.method, tc.path, host, "203.0.113.9:1234", tc.body, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s corrupt tenant lookup = %d %s, want 503", tc.method, tc.path, rec.Code, rec.Body)
		}
	}

	delete(s.Tenants, "corrupt")
	delete(s.Accounts, ten.AccountID)
	launcher = tenantHostRequest(h, http.MethodGet, "/", host, "203.0.113.9:1234", "", nil)
	if launcher.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing linked account launcher = %d %s, want 503", launcher.Code, launcher.Body)
	}
}

func TestTenantGateOwnerWorkspaceLookupFailureReturns503JSON(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	_, _, ten, _, err := s.SignupPlan("owner@example.test", "password123", "Owner Cafe", "growth", false,
		Onboarding{StaffPIN: "2468"}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	auth := newAuthService(OIDCConfig{}, nil)
	auth.mu.Lock()
	auth.sessions["owner-session"] = &session{Email: "owner@example.test", ExpiresAt: time.Now().Add(time.Hour)}
	auth.mu.Unlock()
	h := handlerWithAuth(s, OIDCConfig{}, auth)

	// A healthy owner session remains authorized.
	cookie := &http.Cookie{Name: sessionCookieName, Value: "owner-session"}
	ok := tenantHostRequest(h, http.MethodGet, "/internal/tenant-gate?domain="+ten.Slug+".zillbill.com",
		"127.0.0.1", "127.0.0.1:1234", "", cookie)
	if ok.Code != http.StatusOK {
		t.Fatalf("healthy owner gate = %d %s", ok.Code, ok.Body)
	}

	// Tenant + subscription remain readable, but the linked account is corrupt/missing.
	delete(s.Accounts, ten.AccountID)
	failed := tenantHostRequest(h, http.MethodGet, "/internal/tenant-gate?domain="+ten.Slug+".zillbill.com",
		"127.0.0.1", "127.0.0.1:1234", "", cookie)
	if failed.Code != http.StatusServiceUnavailable {
		t.Fatalf("owner workspace failure = %d %s, want 503", failed.Code, failed.Body)
	}
}

func TestWorkspaceByTenantRejectsCanceledContextAndMissingAccount(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	ten := &Tenant{ID: "tenant", AccountID: "missing-account", Slug: "cafe"}
	if _, err := s.workspaceByTenant(context.Background(), ten); err != ErrTenantStoreUnavailable {
		t.Fatalf("missing account error = %v, want ErrTenantStoreUnavailable", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.workspaceByTenant(ctx, ten); err != ErrTenantStoreUnavailable {
		t.Fatalf("canceled context error = %v, want ErrTenantStoreUnavailable", err)
	}
}

func TestTenantHostPostgresTenantAndAccountLookupFailuresReturn503(t *testing.T) {
	t.Run("tenant lookup", func(t *testing.T) {
		s, _ := billingTestStores(t)
		f := seedBillingFixture(t, s, "tenant-host-lookup-down", time.Now().UTC())
		if _, err := s.pg.Exec(context.Background(), "ALTER TABLE tenants RENAME TO tenants_unavailable"); err != nil {
			t.Fatal(err)
		}
		h := Handler(s)
		for _, tc := range []struct{ method, path, body string }{
			{http.MethodGet, "/", ""},
			{http.MethodPost, "/api/v1/tenant/pin", `{"pin":"2468"}`},
		} {
			rec := tenantHostRequest(h, tc.method, tc.path, f.slug+".zillbill.com", "203.0.113.9:1234", tc.body, nil)
			if rec.Code != http.StatusServiceUnavailable || bytes.Contains(rec.Body.Bytes(), []byte("tenants_unavailable")) {
				t.Fatalf("%s %s database failure = %d %s, want generic 503", tc.method, tc.path, rec.Code, rec.Body)
			}
		}
	})

	t.Run("account workspace lookup", func(t *testing.T) {
		s, _ := billingTestStores(t)
		f := seedBillingFixture(t, s, "tenant-host-account-down", time.Now().UTC().Add(24*time.Hour))
		if _, err := s.pg.Exec(context.Background(), "ALTER TABLE accounts RENAME TO accounts_unavailable"); err != nil {
			t.Fatal(err)
		}
		auth := newAuthService(OIDCConfig{}, nil)
		auth.mu.Lock()
		auth.sessions["owner-session"] = &session{Email: f.slug + "@example.test", ExpiresAt: time.Now().Add(time.Hour)}
		auth.mu.Unlock()
		h := handlerWithAuth(s, OIDCConfig{}, auth)
		cookie := &http.Cookie{Name: sessionCookieName, Value: "owner-session"}

		launcher := tenantHostRequest(h, http.MethodGet, "/", f.slug+".zillbill.com", "203.0.113.9:1234", "", nil)
		if launcher.Code != http.StatusServiceUnavailable || bytes.Contains(launcher.Body.Bytes(), []byte("accounts_unavailable")) {
			t.Fatalf("account lookup launcher = %d %s, want generic 503", launcher.Code, launcher.Body)
		}
		gate := tenantHostRequest(h, http.MethodGet, "/internal/tenant-gate?domain="+f.slug+".zillbill.com",
			"127.0.0.1", "127.0.0.1:1234", "", cookie)
		if gate.Code != http.StatusServiceUnavailable || bytes.Contains(gate.Body.Bytes(), []byte("accounts_unavailable")) {
			t.Fatalf("account lookup gate = %d %s, want generic 503", gate.Code, gate.Body)
		}
	})
}
