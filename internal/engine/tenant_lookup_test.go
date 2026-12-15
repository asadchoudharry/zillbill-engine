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

func TestTenantBySlugJSONLookupClassifiesMissingAndCanceledContext(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s.Tenants["tenant"] = &Tenant{
		ID: "tenant", AccountID: "account", Slug: "cafe",
		Status: "provisioned", Branch: "Main",
		MenuItems: []MenuItem{{Name: "Tea"}},
	}

	got, err := s.TenantBySlug(context.Background(), "  CAFE ")
	if err != nil {
		t.Fatalf("existing tenant lookup: %v", err)
	}
	if got == nil || got.Slug != "cafe" || len(got.MenuItems) != 1 {
		t.Fatalf("unexpected tenant result: %+v", got)
	}
	got.MenuItems[0].Name = "Mutated"
	if s.Tenants["tenant"].MenuItems[0].Name != "Tea" {
		t.Fatal("lookup result aliases the stored menu slice")
	}

	if _, err := s.TenantBySlug(context.Background(), "missing"); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("missing tenant error = %v, want ErrTenantNotFound", err)
	}
	if _, err := s.TenantBySlug(context.Background(), "APP"); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("reserved tenant error = %v, want ErrTenantNotFound", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.TenantBySlug(ctx, "cafe"); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("canceled lookup error = %v, want ErrTenantStoreUnavailable", err)
	}
}

func TestTenantBySlugJSONLookupFailsClosedOnCorruptOrAmbiguousRecords(t *testing.T) {
	t.Run("nil record", func(t *testing.T) {
		s, err := NewStore("")
		if err != nil {
			t.Fatal(err)
		}
		s.Tenants["valid"] = &Tenant{ID: "valid", Slug: "cafe"}
		s.Tenants["corrupt"] = nil
		if _, err := s.TenantBySlug(context.Background(), "cafe"); !errors.Is(err, ErrTenantStoreUnavailable) {
			t.Fatalf("nil record lookup error = %v, want ErrTenantStoreUnavailable", err)
		}
	})

	t.Run("duplicate slug", func(t *testing.T) {
		s, err := NewStore("")
		if err != nil {
			t.Fatal(err)
		}
		s.Tenants["one"] = &Tenant{ID: "one", Slug: "cafe"}
		s.Tenants["two"] = &Tenant{ID: "two", Slug: "cafe"}
		if _, err := s.TenantBySlug(context.Background(), "cafe"); !errors.Is(err, ErrTenantStoreUnavailable) {
			t.Fatalf("duplicate slug lookup error = %v, want ErrTenantStoreUnavailable", err)
		}
	})
}

func tenantLookupRequest(h http.Handler, path, host, remote string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = host
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTenantResolveAndTLSAskClassifyLookupFailures(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(s)

	if rec := tenantLookupRequest(h, "/api/v1/tenant/resolve?slug=ghost", "api.zillbill.com", "203.0.113.9:1234"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown public resolve = %d, want 404: %s", rec.Code, rec.Body)
	}
	if rec := tenantLookupRequest(h, "/internal/tls-ask?domain=ghost.zillbill.com", "127.0.0.1", "127.0.0.1:9999"); rec.Code != http.StatusForbidden {
		t.Fatalf("unknown TLS ask = %d, want 403: %s", rec.Code, rec.Body)
	}

	s.Tenants["corrupt"] = nil
	if rec := tenantLookupRequest(h, "/api/v1/tenant/resolve?slug=ghost", "api.zillbill.com", "203.0.113.9:1234"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable public resolve = %d, want 503: %s", rec.Code, rec.Body)
	}
	if rec := tenantLookupRequest(h, "/internal/tls-ask?domain=ghost.zillbill.com", "127.0.0.1", "127.0.0.1:9999"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable TLS ask = %d, want 503: %s", rec.Code, rec.Body)
	}
	if rec := tenantLookupRequest(h, "/internal/tls-ask?domain=ghost.zillbill.com", "127.0.0.1", "203.0.113.9:1234"); rec.Code != http.StatusForbidden {
		t.Fatalf("external TLS ask during store failure = %d, want 403: %s", rec.Code, rec.Body)
	}
}

func TestTenantBySlugPostgresClassifiesNoRowsAndMenuDecodeFailure(t *testing.T) {
	s, other := billingTestStores(t)
	f := seedBillingFixture(t, s, "tenant-lookup-decode", time.Now().UTC())
	ctx := context.Background()

	got, err := other.TenantBySlug(ctx, f.slug)
	if err != nil {
		t.Fatalf("existing PostgreSQL tenant lookup: %v", err)
	}
	if got == nil || got.Slug != f.slug || got.Status != "provisioned" {
		t.Fatalf("unexpected PostgreSQL tenant result: %+v", got)
	}
	if _, err := other.TenantBySlug(ctx, "missing-tenant"); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("missing PostgreSQL tenant error = %v, want ErrTenantNotFound", err)
	}

	if _, err := s.pg.Exec(ctx, "UPDATE tenants SET menu_items='{}'::jsonb WHERE slug=$1", f.slug); err != nil {
		t.Fatal(err)
	}
	if _, err := other.TenantBySlug(ctx, f.slug); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("invalid menu JSON shape error = %v, want ErrTenantStoreUnavailable", err)
	}
}

func TestTenantBySlugPostgresQueryFailureFailsClosedInRoutes(t *testing.T) {
	s, other := billingTestStores(t)
	f := seedBillingFixture(t, s, "tenant-lookup-down", time.Now().UTC())
	ctx := context.Background()
	if _, err := s.pg.Exec(ctx, "ALTER TABLE tenants RENAME TO tenants_unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.TenantBySlug(ctx, f.slug); !errors.Is(err, ErrTenantStoreUnavailable) {
		t.Fatalf("PostgreSQL query failure = %v, want ErrTenantStoreUnavailable", err)
	}

	h := Handler(other)
	resolve := tenantLookupRequest(h, "/api/v1/tenant/resolve?slug="+f.slug, "api.zillbill.com", "203.0.113.9:1234")
	if resolve.Code != http.StatusServiceUnavailable || strings.Contains(resolve.Body.String(), "tenants_unavailable") {
		t.Fatalf("storage failure resolve = %d %s", resolve.Code, resolve.Body)
	}
	tlsAsk := tenantLookupRequest(h, "/internal/tls-ask?domain="+f.slug+".zillbill.com", "127.0.0.1", "127.0.0.1:9999")
	if tlsAsk.Code != http.StatusServiceUnavailable || strings.Contains(tlsAsk.Body.String(), "tenants_unavailable") {
		t.Fatalf("storage failure TLS ask = %d %s", tlsAsk.Code, tlsAsk.Body)
	}
}
