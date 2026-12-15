package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func workspaceTestHandler(s *Store, auth *authService) http.Handler {
	return handlerWithAuth(s, OIDCConfig{}, auth)
}

func workspaceTestCookie(auth *authService, email string) *http.Cookie {
	auth.mu.Lock()
	auth.sessions["workspace-test-session"] = &session{
		Email: email, Name: "Workspace Owner", ExpiresAt: time.Now().Add(time.Hour),
	}
	auth.mu.Unlock()
	return &http.Cookie{Name: sessionCookieName, Value: "workspace-test-session"}
}

func TestWorkspaceByEmailJSONMissingAndReturnsDetachedSnapshot(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	missing, err := s.WorkspaceByEmail(context.Background(), "not-onboarded@example.test")
	if err != nil || missing != nil {
		t.Fatalf("missing identity workspace=%+v err=%v, want nil,nil", missing, err)
	}

	created, _, err := s.Onboard(context.Background(), "owner@example.test", "Owner", "Workspace Cafe", "growth", false,
		Onboarding{BranchName: "Main", MenuItems: []MenuItem{{Name: "Tea", PricePaisa: 5000}}}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.WorkspaceByEmail(context.Background(), created.Account.Email)
	if err != nil || got == nil || got.Subscription == nil || got.Tenant == nil || got.Invoice == nil {
		t.Fatalf("workspace snapshot=%+v err=%v", got, err)
	}
	got.Account.OwnerName = "Mutated"
	got.Subscription.Status = "expired"
	got.Tenant.MenuItems[0].Name = "Mutated"
	got.Invoice.Status = "void"
	stored := s.Accounts[created.Account.ID]
	if stored.OwnerName == "Mutated" ||
		s.Subs[created.Subscription.ID].Status == "expired" ||
		s.Tenants[created.Tenant.ID].MenuItems[0].Name == "Mutated" ||
		s.Invoices[created.Invoice.ID].Status == "void" {
		t.Fatal("WorkspaceByEmail returned references into the JSON store")
	}
}

func TestWorkspaceByEmailJSONFailsClosedOnCorruptAndAmbiguousRecords(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*Store)
	}{
		{name: "nil account", setup: func(s *Store) { s.Accounts["nil"] = nil }},
		{name: "duplicate email", setup: func(s *Store) {
			s.Accounts["duplicate"] = &Account{ID: "duplicate", Email: "owner@example.test"}
		}},
		{name: "nil subscription", setup: func(s *Store) { s.Subs["nil"] = nil }},
		{name: "nil tenant", setup: func(s *Store) { s.Tenants["nil"] = nil }},
		{name: "nil invoice", setup: func(s *Store) { s.Invoices["nil"] = nil }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewStore("")
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = s.Onboard(context.Background(), "owner@example.test", "Owner", "Workspace Cafe", "growth", false, Onboarding{}, time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			tc.setup(s)
			if _, err := s.WorkspaceByEmail(context.Background(), "owner@example.test"); !errors.Is(err, ErrWorkspaceStoreUnavailable) {
				t.Fatalf("corrupt workspace lookup error=%v, want ErrWorkspaceStoreUnavailable", err)
			}
		})
	}
}

func TestWorkspaceByEmailAndDashboardHonorContextAndStorageFailures(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	auth := newAuthService(OIDCConfig{}, nil)
	cookie := workspaceTestCookie(auth, "owner@example.test")
	h := workspaceTestHandler(s, auth)

	// A signed-in identity with no account remains a successful not-onboarded dashboard.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard", nil)
	req.AddCookie(cookie)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"onboarded":false`) {
		t.Fatalf("not-onboarded dashboard contract changed: %d %s", rec.Code, rec.Body)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.WorkspaceByEmail(ctx, "owner@example.test"); !errors.Is(err, ErrWorkspaceStoreUnavailable) {
		t.Fatalf("canceled workspace lookup error=%v, want ErrWorkspaceStoreUnavailable", err)
	}

	s.Accounts["corrupt"] = nil
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/dashboard", nil)
	req.AddCookie(cookie)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "corrupt") {
		t.Fatalf("dashboard storage failure=%d %s, want generic 503", rec.Code, rec.Body)
	}

	// POST onboarding must not treat an uncertain existing-account lookup as
	// "new identity" and attempt to provision a duplicate account.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/onboarding",
		strings.NewReader(`{"restaurant_name":"Should Not Be Created"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("onboarding lookup failure=%d %s, want 503", rec.Code, rec.Body)
	}
	if len(s.Accounts) != 1 {
		t.Fatalf("onboarding proceeded after uncertain lookup; account records=%d", len(s.Accounts))
	}
}

func TestWorkspaceByEmailPostgresSnapshotMissingAndQueryFailures(t *testing.T) {
	t.Run("snapshot and absent identity", func(t *testing.T) {
		s, other := billingTestStores(t)
		f := seedBillingFixture(t, s, "workspace-snapshot", time.Now().UTC())
		ctx := context.Background()
		ws, err := other.WorkspaceByEmail(ctx, f.slug+"@example.test")
		if err != nil || ws == nil || ws.Account == nil || ws.Subscription == nil || ws.Tenant == nil || ws.Invoice == nil {
			t.Fatalf("PostgreSQL workspace=%+v err=%v", ws, err)
		}
		if ws.Tenant.Slug != f.slug || ws.Subscription.Status != "trial" {
			t.Fatalf("PostgreSQL workspace fields wrong: %+v", ws)
		}
		missing, err := other.WorkspaceByEmail(ctx, "missing@example.test")
		if err != nil || missing != nil {
			t.Fatalf("missing PostgreSQL identity workspace=%+v err=%v, want nil,nil", missing, err)
		}
	})

	for _, table := range []string{"accounts", "subscriptions", "tenants", "invoices"} {
		t.Run("query failure "+table, func(t *testing.T) {
			s, other := billingTestStores(t)
			f := seedBillingFixture(t, s, "workspace-query-"+table, time.Now().UTC())
			if _, err := s.pg.Exec(context.Background(), "ALTER TABLE "+table+" RENAME TO "+table+"_unavailable"); err != nil {
				t.Fatal(err)
			}
			if _, err := other.WorkspaceByEmail(context.Background(), f.slug+"@example.test"); !errors.Is(err, ErrWorkspaceStoreUnavailable) {
				t.Fatalf("%s query error=%v, want ErrWorkspaceStoreUnavailable", table, err)
			}
			if table == "accounts" {
				auth := newAuthService(OIDCConfig{}, nil)
				cookie := workspaceTestCookie(auth, f.slug+"@example.test")
				h := workspaceTestHandler(other, auth)
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard", nil)
				req.AddCookie(cookie)
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "accounts_unavailable") {
					t.Fatalf("PostgreSQL dashboard lookup failure=%d %s, want generic 503", rec.Code, rec.Body)
				}
				if _, _, err := other.Onboard(context.Background(), f.slug+"@example.test", "Owner", "Duplicate", "growth", false, Onboarding{}, time.Now().UTC()); !errors.Is(err, ErrWorkspaceStoreUnavailable) {
					t.Fatalf("Onboard must propagate uncertain existing-account lookup, got %v", err)
				}
			}
		})
	}

	t.Run("invalid menu JSON", func(t *testing.T) {
		s, other := billingTestStores(t)
		f := seedBillingFixture(t, s, "workspace-menu-json", time.Now().UTC())
		if _, err := s.pg.Exec(context.Background(), "UPDATE tenants SET menu_items='{}'::jsonb WHERE slug=$1", f.slug); err != nil {
			t.Fatal(err)
		}
		if _, err := other.WorkspaceByEmail(context.Background(), f.slug+"@example.test"); !errors.Is(err, ErrWorkspaceStoreUnavailable) {
			t.Fatalf("invalid menu JSON error=%v, want ErrWorkspaceStoreUnavailable", err)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		s, other := billingTestStores(t)
		f := seedBillingFixture(t, s, "workspace-canceled", time.Now().UTC())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := other.WorkspaceByEmail(ctx, f.slug+"@example.test"); !errors.Is(err, ErrWorkspaceStoreUnavailable) {
			t.Fatalf("canceled PostgreSQL lookup error=%v, want ErrWorkspaceStoreUnavailable", err)
		}
	})
}


func TestWorkspaceByEmailJSONRequiresExactlyOneSubscriptionAndTenant(t *testing.T) {
	tests := []struct {
		name string
		setup func(*Store, *Workspace)
	}{
		{name: "missing subscription", setup: func(s *Store, ws *Workspace) { delete(s.Subs, ws.Subscription.ID) }},
		{name: "duplicate subscription", setup: func(s *Store, ws *Workspace) {
			copy := *ws.Subscription
			copy.ID = "duplicate-subscription"
			s.Subs[copy.ID] = &copy
		}},
		{name: "missing tenant", setup: func(s *Store, ws *Workspace) { delete(s.Tenants, ws.Tenant.ID) }},
		{name: "duplicate tenant", setup: func(s *Store, ws *Workspace) {
			copy := *ws.Tenant
			copy.ID = "duplicate-tenant"
			copy.Slug = ws.Tenant.Slug + "-duplicate"
			s.Tenants[copy.ID] = &copy
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewStore("")
			if err != nil { t.Fatal(err) }
			created, _, err := s.Onboard(context.Background(), "owner@example.test", "Owner", "Workspace Cafe", "growth", false, Onboarding{}, time.Now().UTC())
			if err != nil { t.Fatal(err) }
			tc.setup(s, created)
			beforeAccounts, beforeTenants := len(s.Accounts), len(s.Tenants)
			if _, err := s.WorkspaceByEmail(context.Background(), created.Account.Email); !errors.Is(err, ErrWorkspaceStoreUnavailable) {
				t.Fatalf("workspace integrity error=%v, want ErrWorkspaceStoreUnavailable", err)
			}
			if _, _, err := s.Onboard(context.Background(), created.Account.Email, "Owner", "Second Workspace", "growth", false, Onboarding{}, time.Now().UTC()); !errors.Is(err, ErrWorkspaceStoreUnavailable) {
				t.Fatalf("Onboard should reject uncertain existing workspace, got %v", err)
			}
			if len(s.Accounts) != beforeAccounts || len(s.Tenants) != beforeTenants {
				t.Fatal("Onboard mutated records after detecting broken workspace relationships")
			}
		})
	}
}

func TestDashboardProjectionRejectsIncompleteOrMismatchedWorkspace(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	created, _, err := s.Onboard(context.Background(), "owner@example.test", "Owner", "Workspace Cafe", "growth", false, Onboarding{}, time.Now().UTC())
	if err != nil { t.Fatal(err) }
	sess := &session{Email: created.Account.Email, Name: "Owner"}
	notOnboarded, err := dashboardView(sess, nil, time.Now().UTC())
	if err != nil || notOnboarded["onboarded"] != false {
		t.Fatalf("genuinely absent workspace projection=%v err=%v", notOnboarded, err)
	}
	for _, tc := range []struct {
		name string
		edit func(*Workspace)
	}{
		{name: "missing subscription", edit: func(ws *Workspace) { ws.Subscription = nil }},
		{name: "missing tenant", edit: func(ws *Workspace) { ws.Tenant = nil }},
		{name: "subscription belongs to another account", edit: func(ws *Workspace) { ws.Subscription.AccountID = "other-account" }},
		{name: "tenant belongs to another account", edit: func(ws *Workspace) { ws.Tenant.AccountID = "other-account" }},
		{name: "invoice belongs to another account", edit: func(ws *Workspace) { ws.Invoice.AccountID = "other-account" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := *created
			account, sub, tenant, invoice := *created.Account, *created.Subscription, *created.Tenant, *created.Invoice
			ws.Account, ws.Subscription, ws.Tenant, ws.Invoice = &account, &sub, &tenant, &invoice
			tc.edit(&ws)
			if _, err := dashboardView(sess, &ws, time.Now().UTC()); !errors.Is(err, ErrWorkspaceStoreUnavailable) {
				t.Fatalf("partial workspace projection error=%v, want ErrWorkspaceStoreUnavailable", err)
			}
		})
	}
}

func TestWorkspaceByEmailJSONPreservesOptionalInvoice(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	created, _, err := s.Onboard(context.Background(), "owner@example.test", "Owner", "Workspace Cafe", "growth", false, Onboarding{}, time.Now().UTC())
	if err != nil { t.Fatal(err) }
	delete(s.Invoices, created.Invoice.ID)
	ws, err := s.WorkspaceByEmail(context.Background(), created.Account.Email)
	if err != nil || ws == nil || ws.Subscription == nil || ws.Tenant == nil || ws.Invoice != nil {
		t.Fatalf("optional invoice semantics changed: workspace=%+v err=%v", ws, err)
	}
	view, err := dashboardView(&session{Email: created.Account.Email}, ws, time.Now().UTC())
	invoice, invoiceTypeOK := view["invoice"].(*Invoice)
	if err != nil || view["onboarded"] != true || !invoiceTypeOK || invoice != nil {
		t.Fatalf("dashboard optional invoice projection=%v err=%v", view, err)
	}
}
