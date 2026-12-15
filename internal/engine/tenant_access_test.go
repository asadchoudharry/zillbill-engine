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

func TestTenantAccessJSONDeterministicAndErrorAware(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	s.Tenants["tenant"] = &Tenant{ID: "tenant", AccountID: "account", Slug: "access-cafe", Status: "provisioned"}
	s.Subs["old"] = &Subscription{ID: "old", AccountID: "account", Status: "active", CurrentPeriodEnd: now.Add(24 * time.Hour)}
	s.Subs["latest"] = &Subscription{ID: "latest", AccountID: "account", Status: "expired", CurrentPeriodEnd: now.Add(48 * time.Hour)}
	allowed, tenantStatus, subStatus, err := s.TenantAccess(context.Background(), "ACCESS-CAFE", now)
	if err != nil || allowed || tenantStatus != "provisioned" || subStatus != "expired" {
		t.Fatalf("latest entitlement selection: allowed=%v tenant=%s sub=%s err=%v", allowed, tenantStatus, subStatus, err)
	}
	s.Subs["latest"].Status = "active"
	allowed, _, subStatus, err = s.TenantAccess(context.Background(), "access-cafe", now)
	if err != nil || !allowed || subStatus != "active" {
		t.Fatalf("active latest subscription: allowed=%v sub=%s err=%v", allowed, subStatus, err)
	}
	if _, _, _, err := s.TenantAccess(context.Background(), "missing", now); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("missing tenant: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := s.TenantAccess(ctx, "access-cafe", now); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled access lookup: %v", err)
	}
	s.Subs["broken"] = nil
	if _, _, _, err := s.TenantAccess(context.Background(), "access-cafe", now); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("invalid JSON store: %v", err)
	}
	rec := adminReq(Handler(s), "GET", "/api/v1/tenant/access-cafe/access", "", "")
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), `"allowed"`) {
		t.Fatalf("public access route returned partial data: %d %s", rec.Code, rec.Body.String())
	}
}

func TestWorkspaceByTenantJSONRequiresAccount(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	ten := &Tenant{ID: "tenant", AccountID: "account", Slug: "workspace-cafe"}
	if _, err := s.workspaceByTenant(context.Background(), ten); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("missing account relation: %v", err)
	}
	s.Accounts["account"] = &Account{ID: "account", Email: "owner@example.test", Restaurant: "Cafe"}
	ws, err := s.workspaceByTenant(context.Background(), ten)
	if err != nil || ws == nil || ws.Account.Email != "owner@example.test" {
		t.Fatalf("workspace lookup: %+v %v", ws, err)
	}
}

func TestTenantGateReturns503OnAccessStoreFailure(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	s.Tenants["tenant"] = &Tenant{ID: "tenant", AccountID: "account", Slug: "gate-cafe", Status: "provisioned"}
	s.Subs["sub"] = &Subscription{ID: "sub", AccountID: "account", Status: "active", CurrentPeriodEnd: now.Add(time.Hour)}
	s.Subs["broken"] = nil
	req := httptest.NewRequest("GET", "/internal/tenant-gate?domain=gate-cafe.zillbill.com&uri=/dashboard", nil)
	req.RemoteAddr = "127.0.0.1:9999"
	rec := httptest.NewRecorder()
	Handler(s).ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("tenant gate should surface store failure: %d %s", rec.Code, rec.Body.String())
	}
}

func TestTenantAccessPostgresParityAndFailures(t *testing.T) {
	s, reader := billingTestStores(t)
	now := time.Now().UTC().Truncate(time.Second)
	f := seedBillingFixture(t, s, "access-parity", now.Add(time.Hour))
	ctx := context.Background()
	allowed, tenantStatus, subStatus, err := reader.TenantAccess(ctx, f.slug, now)
	if err != nil || !allowed || tenantStatus != "provisioned" || subStatus != "trial" {
		t.Fatalf("PostgreSQL access: allowed=%v tenant=%s sub=%s err=%v", allowed, tenantStatus, subStatus, err)
	}
	ten, err := reader.TenantBySlug(ctx, f.slug)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := reader.workspaceByTenant(ctx, ten)
	if err != nil || ws == nil || ws.Account == nil || ws.Account.Email != f.slug+"@example.test" {
		t.Fatalf("PostgreSQL workspace: %+v %v", ws, err)
	}
	if _, err := s.pg.Exec(ctx, "ALTER TABLE subscriptions RENAME TO subscriptions_unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := reader.TenantAccess(ctx, f.slug, now); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("subscription query failure: %v", err)
	}
	req := httptest.NewRequest("GET", "/internal/tenant-gate?domain="+f.slug+".zillbill.com&uri=/dashboard", nil)
	req.RemoteAddr = "127.0.0.1:9999"
	rec := httptest.NewRecorder()
	Handler(reader).ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("PostgreSQL gate failure: %d %s", rec.Code, rec.Body.String())
	}
	accessRec := adminReq(Handler(reader), "GET", "/api/v1/tenant/"+f.slug+"/access", "", "")
	if accessRec.Code != http.StatusServiceUnavailable || strings.Contains(accessRec.Body.String(), `"allowed"`) {
		t.Fatalf("PostgreSQL public access failure: %d %s", accessRec.Code, accessRec.Body.String())
	}
	if _, err := s.pg.Exec(ctx, "ALTER TABLE accounts RENAME TO accounts_unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.workspaceByTenant(ctx, ten); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("PostgreSQL workspace query failure: %v", err)
	}
}
