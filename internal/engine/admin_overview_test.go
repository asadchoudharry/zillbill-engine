package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAdminOverviewJSONContractAndFailure(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	f := billingFixture{account: "account-1", subscription: "subscription-1", tenant: "tenant-1", invoice: "invoice-1", slug: "overview-cafe", end: now}
	seedAdminListJSON(t, s, f)
	s.DemoRequests["lead-1"] = &DemoRequest{ID: "lead-1", FullName: "Lead One", BusinessEmail: "lead@example.test", Phone: "123", RestaurantName: "Lead Cafe", Locations: 1, Status: "new", CreatedAt: now}
	s.DemoRequests["lead-2"] = &DemoRequest{ID: "lead-2", FullName: "Lead Two", BusinessEmail: "lead2@example.test", Phone: "456", RestaurantName: "Lead Two Cafe", Locations: 2, Status: "closed", CreatedAt: now.Add(time.Second)}

	got, err := s.adminOverviewView(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Accounts) != 1 || len(got.Subscriptions) != 1 || len(got.Tenants) != 1 ||
		len(got.Invoices) != 1 || got.DemoRequests != 2 || !got.Tenants[0].StaffPINSet {
		t.Fatalf("overview snapshot incorrect: %+v", got)
	}
	h := Handler(s)
	if rec := adminReq(h, "GET", "/api/v1/admin/overview", "", "ordinary@example.test"); rec.Code != http.StatusForbidden {
		t.Fatalf("non-master access: %d", rec.Code)
	}
	rec := adminReq(h, "GET", "/api/v1/admin/overview", "", MasterAdminEmail)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("overview response: %d %s", rec.Code, rec.Body.String())
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope) != 5 {
		t.Fatalf("overview contract keys changed: %v", envelope)
	}
	for _, key := range []string{"accounts", "subscriptions", "tenants", "invoices", "demo_requests"} {
		if _, ok := envelope[key]; !ok {
			t.Fatalf("overview missing key %q", key)
		}
	}
	var count int64
	if err := json.Unmarshal(envelope["demo_requests"], &count); err != nil || count != 2 {
		t.Fatalf("demo count: %d %v", count, err)
	}
	if strings.Contains(rec.Body.String(), "must-not-leak") || strings.Contains(rec.Body.String(), "password_hash") {
		t.Fatal("overview leaked account password or staff PIN hash")
	}

	s.DemoRequests["broken"] = nil
	rec = adminReq(h, "GET", "/api/v1/admin/overview", "", MasterAdminEmail)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), `"accounts"`) ||
		strings.Contains(rec.Body.String(), `"subscriptions"`) || strings.Contains(rec.Body.String(), `"invoices"`) {
		t.Fatalf("invalid JSON snapshot returned partial success: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminOverviewPostgresParity(t *testing.T) {
	pgStore, reader := billingTestStores(t)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	f := seedBillingFixture(t, pgStore, "overview-cafe", now)
	ctx := context.Background()
	if _, err := pgStore.pg.Exec(ctx, "UPDATE accounts SET owner_name='Owner' WHERE id=$1", f.account); err != nil {
		t.Fatal(err)
	}
	if _, err := pgStore.pg.Exec(ctx, `UPDATE tenants SET tables_count=8,menu_items=$1::jsonb,staff_pin_hash='configured' WHERE id=$2`,
		`[{"name":"Tea","price_paisa":1200}]`, f.tenant); err != nil {
		t.Fatal(err)
	}
	for _, lead := range []struct {
		id, name, email, restaurant, status string
		created                             time.Time
	}{
		{"lead-1", "Lead One", "lead@example.test", "Lead Cafe", "new", now},
		{"lead-2", "Lead Two", "lead2@example.test", "Lead Two Cafe", "closed", now.Add(time.Second)},
	} {
		if _, err := pgStore.pg.Exec(ctx, `INSERT INTO demo_requests(id,full_name,business_email,phone,restaurant_name,locations,status,created_at)
			VALUES($1,$2,$3,'123',$4,1,$5,$6)`, lead.id, lead.name, lead.email, lead.restaurant, lead.status, lead.created); err != nil {
			t.Fatal(err)
		}
	}

	jsonStore, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	seedAdminListJSON(t, jsonStore, f)
	jsonStore.Accounts[f.account].Email = "overview-cafe@example.test"
	jsonStore.Accounts[f.account].OwnerName = "Owner"
	jsonStore.Tenants[f.tenant].TablesCount = 8
	jsonStore.Tenants[f.tenant].MenuItems = []MenuItem{{Name: "Tea", PricePaisa: 1200}}
	jsonStore.Tenants[f.tenant].StaffPINHash = "configured"
	jsonStore.DemoRequests["lead-1"] = &DemoRequest{ID: "lead-1", FullName: "Lead One", BusinessEmail: "lead@example.test", Phone: "123", RestaurantName: "Lead Cafe", Locations: 1, Status: "new", CreatedAt: now}
	jsonStore.DemoRequests["lead-2"] = &DemoRequest{ID: "lead-2", FullName: "Lead Two", BusinessEmail: "lead2@example.test", Phone: "123", RestaurantName: "Lead Two Cafe", Locations: 1, Status: "closed", CreatedAt: now.Add(time.Second)}

	want, err := jsonStore.adminOverviewView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reader.adminOverviewView(ctx)
	gotJSON, gotJSONErr := json.Marshal(got)
	wantJSON, wantJSONErr := json.Marshal(want)
	if err != nil || gotJSONErr != nil || wantJSONErr != nil || string(gotJSON) != string(wantJSON) {
		t.Fatalf("overview JSON/PostgreSQL mismatch:\nPG=%s\nJSON=%s\nqueryErr=%v pgMarshalErr=%v jsonMarshalErr=%v",
			gotJSON, wantJSON, err, gotJSONErr, wantJSONErr)
	}
}

func TestAdminOverviewPostgresReadFailureReturns503(t *testing.T) {
	t.Run("demo count query failure", func(t *testing.T) {
		s, _ := billingTestStores(t)
		seedBillingFixture(t, s, "overview-demo-failure", time.Now().UTC())
		if _, err := s.pg.Exec(context.Background(), "ALTER TABLE demo_requests RENAME TO demo_requests_unavailable"); err != nil {
			t.Fatal(err)
		}
		rec := adminReq(Handler(s), "GET", "/api/v1/admin/overview", "", MasterAdminEmail)
		if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "demo_requests_unavailable") ||
			strings.Contains(rec.Body.String(), `"accounts"`) || strings.Contains(rec.Body.String(), `"invoices"`) {
			t.Fatalf("demo count query failure: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("required collection query failure", func(t *testing.T) {
		s, _ := billingTestStores(t)
		seedBillingFixture(t, s, "overview-invoice-failure", time.Now().UTC())
		if _, err := s.pg.Exec(context.Background(), "ALTER TABLE invoices RENAME TO invoices_unavailable"); err != nil {
			t.Fatal(err)
		}
		rec := adminReq(Handler(s), "GET", "/api/v1/admin/overview", "", MasterAdminEmail)
		if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "invoices_unavailable") ||
			strings.Contains(rec.Body.String(), `"accounts"`) || strings.Contains(rec.Body.String(), `"demo_requests"`) {
			t.Fatalf("invoice query failure: %d %s", rec.Code, rec.Body.String())
		}
	})
}
