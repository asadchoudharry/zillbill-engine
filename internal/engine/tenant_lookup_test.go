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

func TestTenantLookupJSONErrorsCopyAndRoutes(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s.Tenants["tenant"] = &Tenant{ID: "tenant", AccountID: "account", Slug: "lookup-cafe",
		Status: "provisioned", Branch: "Main", StaffPINHash: "private-pin",
		MenuItems: []MenuItem{{Name: "Tea", PricePaisa: 1200}}}
	got, err := s.TenantBySlug(context.Background(), "LOOKUP-CAFE")
	if err != nil || got == nil || got.Slug != "lookup-cafe" {
		t.Fatalf("lookup: %+v %v", got, err)
	}
	got.MenuItems[0].Name = "Changed"
	if s.Tenants["tenant"].MenuItems[0].Name != "Tea" {
		t.Fatal("lookup result aliases the stored menu")
	}
	if _, err := s.TenantBySlug(context.Background(), "missing"); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("unknown slug: %v", err)
	}
	if _, err := s.TenantBySlug(context.Background(), "app"); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("reserved slug: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.TenantBySlug(ctx, "lookup-cafe"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled lookup: %v", err)
	}

	h := Handler(s)
	rec := adminReq(h, "GET", "/api/v1/tenant/resolve?slug=lookup-cafe", "", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "private-pin") ||
		strings.Contains(rec.Body.String(), "staff_pin_hash") {
		t.Fatalf("public resolve leaked or failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := adminReq(h, "GET", "/api/v1/tenant/resolve?slug=missing", "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown resolve status %d", rec.Code)
	}

	s.Tenants["broken"] = nil
	rec = adminReq(h, "GET", "/api/v1/tenant/resolve?slug=lookup-cafe", "", "")
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), `"tenant"`) {
		t.Fatalf("invalid JSON store returned a false 404/partial tenant: %d %s", rec.Code, rec.Body.String())
	}
	req := httptest.NewRequest("GET", "/internal/tls-ask?domain=lookup-cafe.zillbill.com", nil)
	req.RemoteAddr = "127.0.0.1:9999"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("TLS ask storage failure must fail closed with 503: %d %s", rec.Code, rec.Body.String())
	}
}

func TestTenantLookupPostgresErrorPropagation(t *testing.T) {
	s, reader := billingTestStores(t)
	f := seedBillingFixture(t, s, "tenant-lookup", time.Now().UTC())
	ctx := context.Background()
	got, err := reader.TenantBySlug(ctx, f.slug)
	if err != nil || got == nil || got.Slug != f.slug {
		t.Fatalf("PostgreSQL lookup: %+v %v", got, err)
	}
	if _, err := reader.TenantBySlug(ctx, "missing-tenant"); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("PostgreSQL missing slug: %v", err)
	}
	if _, err := s.pg.Exec(ctx, `UPDATE tenants SET menu_items='{"invalid":true}'::jsonb WHERE id=$1`, f.tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.TenantBySlug(ctx, f.slug); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("malformed menu JSON: %v", err)
	}
	if _, err := s.pg.Exec(ctx, "ALTER TABLE tenants RENAME TO tenants_unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.TenantBySlug(ctx, f.slug); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("query failure: %v", err)
	}
	rec := adminReq(Handler(reader), "GET", "/api/v1/tenant/resolve?slug="+f.slug, "", "")
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "tenants_unavailable") {
		t.Fatalf("public resolve did not surface store failure: %d %s", rec.Code, rec.Body.String())
	}
	req := httptest.NewRequest("GET", "/internal/tls-ask?domain="+f.slug+".zillbill.com", nil)
	req.RemoteAddr = "127.0.0.1:9999"
	rec = httptest.NewRecorder()
	Handler(reader).ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "tenants_unavailable") {
		t.Fatalf("TLS ask did not fail closed: %d %s", rec.Code, rec.Body.String())
	}
}

// Nil contexts must fail closed as store-unavailable, never panic
// (extracted from chatgpt/tenant-access-reliability-20261215-1710).
func TestTenantLookupNilContextFailsClosed(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	//lint:ignore SA1012 deliberate nil-context guard test
	if _, err := s.TenantBySlug(nil, "lookup-cafe"); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("TenantBySlug nil ctx err = %v", err)
	}
	//lint:ignore SA1012 deliberate nil-context guard test
	if _, _, _, err := s.TenantAccess(nil, "lookup-cafe", time.Now().UTC()); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("TenantAccess nil ctx err = %v", err)
	}
}
