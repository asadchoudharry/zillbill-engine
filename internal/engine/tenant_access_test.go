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

func TestTenantAccessJSONClassifiesAllowedDeniedAndMissing(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	s.Tenants["tenant"] = &Tenant{ID: "tenant", AccountID: "account", Slug: "cafe", Status: "provisioned"}
	s.Subs["subscription"] = &Subscription{
		ID: "subscription", AccountID: "account", Status: "trial",
		CurrentPeriodEnd: now.Add(time.Hour),
	}

	allowed, tenantStatus, subStatus, err := s.TenantAccess(context.Background(), " CAFE ", now)
	if err != nil || !allowed || tenantStatus != "provisioned" || subStatus != "trial" {
		t.Fatalf("trial access: allowed=%v tenant=%s subscription=%s err=%v", allowed, tenantStatus, subStatus, err)
	}

	s.Tenants["tenant"].Status = "suspended"
	allowed, tenantStatus, subStatus, err = s.TenantAccess(context.Background(), "cafe", now)
	if err != nil || allowed || tenantStatus != "suspended" || subStatus != "trial" {
		t.Fatalf("suspended access: allowed=%v tenant=%s subscription=%s err=%v", allowed, tenantStatus, subStatus, err)
	}

	s.Tenants["tenant"].Status = "provisioned"
	s.Subs["subscription"].Status = "expired"
	allowed, tenantStatus, subStatus, err = s.TenantAccess(context.Background(), "cafe", now)
	if err != nil || allowed || tenantStatus != "provisioned" || subStatus != "expired" {
		t.Fatalf("expired access: allowed=%v tenant=%s subscription=%s err=%v", allowed, tenantStatus, subStatus, err)
	}

	delete(s.Subs, "subscription")
	allowed, tenantStatus, subStatus, err = s.TenantAccess(context.Background(), "cafe", now)
	if err != nil || allowed || tenantStatus != "provisioned" || subStatus != "" {
		t.Fatalf("tenant without subscription: allowed=%v tenant=%s subscription=%s err=%v", allowed, tenantStatus, subStatus, err)
	}
	if _, _, _, err := s.TenantAccess(context.Background(), "missing", now); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("missing tenant error = %v, want ErrTenantNotFound", err)
	}
	if _, _, _, err := s.TenantAccess(context.Background(), "app", now); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("reserved tenant error = %v, want ErrTenantNotFound", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := s.TenantAccess(ctx, "cafe", now); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("canceled context error = %v, want ErrTenantStoreUnavailable", err)
	}
}

func TestTenantAccessJSONFailsClosedOnCorruptRecords(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*Store)
	}{
		{
			name: "nil tenant record",
			setup: func(s *Store) {
				s.Tenants["nil"] = nil
				s.Tenants["target"] = &Tenant{ID: "target", AccountID: "account", Slug: "cafe", Status: "provisioned"}
			},
		},
		{
			name: "duplicate tenant slug",
			setup: func(s *Store) {
				s.Tenants["one"] = &Tenant{ID: "one", AccountID: "account", Slug: "cafe", Status: "provisioned"}
				s.Tenants["two"] = &Tenant{ID: "two", AccountID: "account", Slug: "cafe", Status: "provisioned"}
			},
		},
		{
			name: "nil subscription record",
			setup: func(s *Store) {
				s.Tenants["target"] = &Tenant{ID: "target", AccountID: "account", Slug: "cafe", Status: "provisioned"}
				s.Subs["nil"] = nil
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewStore("")
			if err != nil {
				t.Fatal(err)
			}
			tc.setup(s)
			if _, _, _, err := s.TenantAccess(context.Background(), "cafe", time.Now().UTC()); !errors.Is(err, ErrTenantStoreUnavailable) {
				t.Fatalf("corrupt store error = %v, want ErrTenantStoreUnavailable", err)
			}
		})
	}
}

func tenantAccessRequest(h http.Handler, path, remote string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTenantAccessRoutesPreserveDeniedAndReportStorageFailure(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s.Tenants["denied"] = &Tenant{ID: "tenant", AccountID: "account", Slug: "denied", Status: "suspended"}
	s.Subs["subscription"] = &Subscription{
		ID: "subscription", AccountID: "account", Status: "expired",
		CurrentPeriodEnd: time.Now().UTC().Add(-time.Hour),
	}
	h := Handler(s)

	// A real but suspended/expired tenant is denied by the loopback gate (403).
	gate := tenantAccessRequest(h, "/internal/tenant-gate?domain=denied.zillbill.com", "127.0.0.1:1234")
	if gate.Code != http.StatusForbidden {
		t.Fatalf("denied tenant gate = %d %s, want 403", gate.Code, gate.Body)
	}
	// The public access resource retains its existing found-but-not-allowed 200 contract.
	access := tenantAccessRequest(h, "/api/v1/tenant/denied/access", "203.0.113.9:1234")
	var payload struct {
		Slug              string `json:"slug"`
		Allowed           bool   `json:"allowed"`
		TenantStatus      string `json:"tenant_status"`
		SubscriptionStatus string `json:"subscription_status"`
	}
	if access.Code != http.StatusOK || json.Unmarshal(access.Body.Bytes(), &payload) != nil ||
		payload.Slug != "denied" || payload.Allowed || payload.TenantStatus != "suspended" || payload.SubscriptionStatus != "expired" {
		t.Fatalf("denied access response changed: %d %s", access.Code, access.Body)
	}

	if missing := tenantAccessRequest(h, "/api/v1/tenant/missing/access", "203.0.113.9:1234"); missing.Code != http.StatusNotFound {
		t.Fatalf("missing access route = %d %s, want 404", missing.Code, missing.Body)
	}
	if missing := tenantAccessRequest(h, "/internal/tenant-gate?domain=missing.zillbill.com", "127.0.0.1:1234"); missing.Code != http.StatusForbidden {
		t.Fatalf("missing tenant gate = %d %s, want 403", missing.Code, missing.Body)
	}

	// A corrupt JSON store is unavailable, not a false not-found/denied result.
	s.Tenants["corrupt"] = nil
	for _, tc := range []struct {
		name, path, remote string
	}{
		{"public access", "/api/v1/tenant/denied/access", "203.0.113.9:1234"},
		{"internal gate", "/internal/tenant-gate?domain=denied.zillbill.com", "127.0.0.1:1234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := tenantAccessRequest(h, tc.path, tc.remote)
			if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "corrupt") {
				t.Fatalf("storage failure response = %d %s, want generic 503", rec.Code, rec.Body)
			}
		})
	}
}

func TestTenantAccessPostgresClassifiesMissingDeniedAndUnavailable(t *testing.T) {
	s, other := billingTestStores(t)
	now := time.Now().UTC()
	f := seedBillingFixture(t, s, "tenant-access-pg", now.Add(24*time.Hour))
	ctx := context.Background()

	allowed, tenantStatus, subStatus, err := other.TenantAccess(ctx, f.slug, now)
	if err != nil || !allowed || tenantStatus != "provisioned" || subStatus != "trial" {
		t.Fatalf("PostgreSQL allowed tenant: allowed=%v tenant=%s subscription=%s err=%v", allowed, tenantStatus, subStatus, err)
	}
	if _, _, _, err := other.TenantAccess(ctx, "missing-tenant", now); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("PostgreSQL missing tenant error = %v, want ErrTenantNotFound", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, err := other.tenantAccessPG(canceled, f.slug, now); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("PostgreSQL canceled query error = %v, want ErrTenantStoreUnavailable", err)
	}

	if _, err := s.pg.Exec(ctx, "UPDATE tenants SET status='suspended' WHERE slug=$1", f.slug); err != nil {
		t.Fatal(err)
	}
	allowed, tenantStatus, subStatus, err = other.TenantAccess(ctx, f.slug, now)
	if err != nil || allowed || tenantStatus != "suspended" || subStatus != "trial" {
		t.Fatalf("PostgreSQL denied tenant: allowed=%v tenant=%s subscription=%s err=%v", allowed, tenantStatus, subStatus, err)
	}
	h := Handler(other)
	gate := tenantAccessRequest(h, "/internal/tenant-gate?domain="+f.slug+".zillbill.com", "127.0.0.1:1234")
	if gate.Code != http.StatusForbidden {
		t.Fatalf("PostgreSQL denied tenant gate = %d %s, want 403", gate.Code, gate.Body)
	}

	if _, err := s.pg.Exec(ctx, "ALTER TABLE tenants RENAME TO tenants_unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := other.TenantAccess(ctx, f.slug, now); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("PostgreSQL query failure = %v, want ErrTenantStoreUnavailable", err)
	}
	access := tenantAccessRequest(h, "/api/v1/tenant/"+f.slug+"/access", "203.0.113.9:1234")
	if access.Code != http.StatusServiceUnavailable || strings.Contains(access.Body.String(), "tenants_unavailable") {
		t.Fatalf("PostgreSQL public access failure = %d %s", access.Code, access.Body)
	}
	gate = tenantAccessRequest(h, "/internal/tenant-gate?domain="+f.slug+".zillbill.com", "127.0.0.1:1234")
	if gate.Code != http.StatusServiceUnavailable || strings.Contains(gate.Body.String(), "tenants_unavailable") {
		t.Fatalf("PostgreSQL gate failure = %d %s", gate.Code, gate.Body)
	}
}
