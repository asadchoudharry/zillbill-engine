package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWorkspaceByEmailJSONSnapshotAndIntegrity(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	email := "workspace-owner@example.test"
	if _, err := s.WorkspaceByEmail(ctx, email); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Fatalf("unknown account: %v", err)
	}
	created, existed, err := s.Onboard(ctx, email, "Workspace Owner", "Workspace Diner", "growth", false,
		Onboarding{BranchName: "Main", MenuItems: []MenuItem{{Name: "Tea"}}, StaffPIN: "1234"}, now)
	if err != nil || existed {
		t.Fatalf("onboard: existed=%v err=%v", existed, err)
	}

	latestSub := *created.Subscription
	latestSub.ID = "zz-latest-subscription"
	latestSub.Status = "active"
	latestSub.CurrentPeriodEnd = now.AddDate(0, 1, 0)
	s.Subs[latestSub.ID] = &latestSub

	s.Tenants["tenant-branch"] = &Tenant{
		ID: "tenant-branch", AccountID: created.Account.ID, Slug: "aaa-branch",
		Status: "provisioned", Branch: "Branch A", MenuItems: []MenuItem{{Name: "Cake"}},
	}
	paidAt := now.Add(-time.Hour)
	s.Invoices["invoice-latest"] = &Invoice{
		ID: "invoice-latest", AccountID: created.Account.ID, AmountPaisa: 500,
		Status: "paid", Kind: "renewal", CreatedAt: now.Add(time.Hour), PaidAt: &paidAt,
	}

	ws, err := s.WorkspaceByEmail(ctx, email)
	if err != nil || ws == nil {
		t.Fatalf("workspace snapshot: %+v err=%v", ws, err)
	}
	if ws.Account.PasswordHash != "" || ws.Subscription.ID != latestSub.ID ||
		ws.Tenant.Slug != "aaa-branch" || ws.Invoice.ID != "invoice-latest" {
		t.Fatalf("workspace selection or secret projection wrong: %+v", ws)
	}

	ws.Account.Restaurant = "Mutated"
	ws.Subscription.Status = "expired"
	ws.Tenant.MenuItems[0].Name = "Mutated"
	*ws.Invoice.PaidAt = now.Add(time.Hour)
	if s.Accounts[created.Account.ID].Restaurant == "Mutated" ||
		s.Subs[latestSub.ID].Status == "expired" ||
		s.Tenants["tenant-branch"].MenuItems[0].Name == "Mutated" ||
		!s.Invoices["invoice-latest"].PaidAt.Equal(paidAt) {
		t.Fatal("workspace snapshot aliases stored records")
	}

	again, existed, err := s.Onboard(ctx, email, "Workspace Owner", "Another Restaurant", "pro", false, Onboarding{}, now)
	if err != nil || !existed || again == nil || again.Tenant.Slug != "aaa-branch" {
		t.Fatalf("idempotent onboarding: existed=%v workspace=%+v err=%v", existed, again, err)
	}

	s.Accounts["partial"] = &Account{ID: "partial", Email: "partial@example.test"}
	if _, err := s.WorkspaceByEmail(ctx, "partial@example.test"); !errors.Is(err, ErrWorkspaceUnavailable) {
		t.Fatalf("incomplete account must be integrity failure: %v", err)
	}
	before := len(s.Accounts)
	if _, _, err := s.Onboard(ctx, "partial@example.test", "Partial", "Partial Diner", "growth", false, Onboarding{}, now); !errors.Is(err, ErrWorkspaceUnavailable) {
		t.Fatalf("onboarding must not treat incomplete account as new: %v", err)
	}
	if len(s.Accounts) != before {
		t.Fatal("incomplete account caused duplicate onboarding writes")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.WorkspaceByEmail(cancelled, email); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled workspace lookup: %v", err)
	}
	s.Accounts["duplicate"] = &Account{ID: "duplicate", Email: email}
	if _, err := s.WorkspaceByEmail(ctx, email); !errors.Is(err, ErrWorkspaceUnavailable) {
		t.Fatalf("duplicate identity account must fail closed: %v", err)
	}
}

func TestWorkspaceDashboardNotFoundVersusUnavailable(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	cfg := OIDCConfig{AuthMode: "both", LoginRateLimit: -1, SignupRateLimit: -1}
	auth := newAuthService(cfg, newOIDCVerifier(cfg))
	h := handlerWithAuth(s, cfg, auth)

	sessionRec := httptest.NewRecorder()
	if _, err := auth.createSession(sessionRec, "ghost@example.test", "Ghost", 0); err != nil {
		t.Fatal(err)
	}
	cookie := sessionCookieValue(t, sessionRec)
	rec := ownAuthCall(t, h, http.MethodGet, "/api/v1/dashboard", "", cookie)
	var view map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &view) != nil ||
		view["authenticated"] != true || view["onboarded"] != false {
		t.Fatalf("genuinely new identity should retain onboarding response: %d %s", rec.Code, rec.Body.String())
	}

	s.Accounts["partial"] = &Account{ID: "partial", Email: "ghost@example.test"}
	rec = ownAuthCall(t, h, http.MethodGet, "/api/v1/dashboard", "", cookie)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "\"onboarded\":false") {
		t.Fatalf("workspace integrity failure must not masquerade as unonboarded: %d %s", rec.Code, rec.Body.String())
	}
	rec = ownAuthCall(t, h, http.MethodPost, "/api/v1/onboarding", "{\"restaurant_name\":\"Partial Diner\",\"plan\":\"growth\"}", cookie)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "partial") {
		t.Fatalf("onboarding must fail closed for incomplete existing account: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.Accounts) != 1 {
		t.Fatalf("incomplete account was duplicated: %d accounts", len(s.Accounts))
	}
}

func TestWorkspaceByEmailPostgresSnapshotAndRouteFailures(t *testing.T) {
	s, reader := billingTestStores(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	fixture := seedBillingFixture(t, s, "workspace-snapshot", now.Add(time.Hour))
	email := fixture.slug + "@example.test"

	ws, err := reader.WorkspaceByEmail(ctx, email)
	if err != nil || ws == nil || ws.Account.Email != email || ws.Tenant.Slug != fixture.slug ||
		ws.Subscription.ID != fixture.subscription || ws.Invoice.ID != fixture.invoice {
		t.Fatalf("PostgreSQL workspace snapshot: %+v err=%v", ws, err)
	}
	if ws.Account.PasswordHash != "" {
		t.Fatal("PostgreSQL workspace selected account password hash")
	}
	if _, err := reader.WorkspaceByEmail(ctx, "missing-workspace@example.test"); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Fatalf("missing PostgreSQL account: %v", err)
	}

	cfg := OIDCConfig{AuthMode: "both", LoginRateLimit: -1, SignupRateLimit: -1}
	auth := newAuthService(cfg, newOIDCVerifier(cfg))
	h := handlerWithAuth(reader, cfg, auth)
	sessionRec := httptest.NewRecorder()
	if _, err := auth.createSession(sessionRec, email, "Workspace Owner", 0); err != nil {
		t.Fatal(err)
	}
	cookie := sessionCookieValue(t, sessionRec)
	rec := ownAuthCall(t, h, http.MethodGet, "/api/v1/dashboard", "", cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "\"onboarded\":true") ||
		!strings.Contains(rec.Body.String(), fixture.slug) || strings.Contains(rec.Body.String(), "password_hash") {
		t.Fatalf("PostgreSQL dashboard snapshot: %d %s", rec.Code, rec.Body.String())
	}

	if _, err := s.pg.Exec(ctx, "UPDATE tenants SET menu_items='{\"invalid\":true}'::jsonb WHERE account_id=$1", fixture.account); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.WorkspaceByEmail(ctx, email); !errors.Is(err, ErrWorkspaceUnavailable) {
		t.Fatalf("malformed tenant menu JSON: %v", err)
	}
	rec = ownAuthCall(t, h, http.MethodGet, "/api/v1/dashboard", "", cookie)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("dashboard masked malformed tenant JSON: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := s.pg.Exec(ctx, "UPDATE tenants SET menu_items='[]'::jsonb WHERE account_id=$1", fixture.account); err != nil {
		t.Fatal(err)
	}

	if _, err := s.pg.Exec(ctx, "DELETE FROM tenants WHERE account_id=$1", fixture.account); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.WorkspaceByEmail(ctx, email); !errors.Is(err, ErrWorkspaceUnavailable) {
		t.Fatalf("missing required tenant relation: %v", err)
	}
	rec = ownAuthCall(t, h, http.MethodGet, "/api/v1/dashboard", "", cookie)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "\"onboarded\":false") {
		t.Fatalf("dashboard masked missing tenant: %d %s", rec.Code, rec.Body.String())
	}
	if _, _, err := reader.Onboard(ctx, email, "Workspace Owner", "Duplicate Diner", "growth", false, Onboarding{}, now); !errors.Is(err, ErrWorkspaceUnavailable) {
		t.Fatalf("onboarding ignored broken existing workspace: %v", err)
	}

	queryFixture := seedBillingFixture(t, s, "workspace-query-error", now.Add(2*time.Hour))
	queryEmail := queryFixture.slug + "@example.test"
	querySession := httptest.NewRecorder()
	if _, err := auth.createSession(querySession, queryEmail, "Query Owner", 0); err != nil {
		t.Fatal(err)
	}
	queryCookie := sessionCookieValue(t, querySession)
	if _, err := s.pg.Exec(ctx, "ALTER TABLE subscriptions RENAME TO subscriptions_unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.WorkspaceByEmail(ctx, queryEmail); !errors.Is(err, ErrWorkspaceUnavailable) {
		t.Fatalf("PostgreSQL subscription query failure: %v", err)
	}
	rec = ownAuthCall(t, h, http.MethodGet, "/api/v1/dashboard", "", queryCookie)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "\"onboarded\":false") {
		t.Fatalf("dashboard masked PostgreSQL query failure: %d %s", rec.Code, rec.Body.String())
	}
}

func TestDashboardProjectionRejectsIncompleteOrMismatchedWorkspace(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := s.Onboard(context.Background(), "owner@example.test", "Owner", "Workspace Cafe", "growth", false, Onboarding{}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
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
			if _, err := dashboardView(sess, &ws, time.Now().UTC()); !errors.Is(err, ErrWorkspaceUnavailable) {
				t.Fatalf("partial workspace projection error=%v, want ErrWorkspaceUnavailable", err)
			}
		})
	}
	// Optional invoice history stays optional.
	ws := *created
	ws.Invoice = nil
	view, err := dashboardView(sess, &ws, time.Now().UTC())
	if err != nil || view["onboarded"] != true || view["invoice"].(*Invoice) != nil {
		t.Fatalf("optional invoice projection=%v err=%v", view, err)
	}
}
