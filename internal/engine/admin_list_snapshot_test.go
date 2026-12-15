package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func seedAdminListJSON(t *testing.T, s *Store, f billingFixture) {
	t.Helper()
	created := f.end.AddDate(0, 0, -3)
	s.Accounts[f.account] = &Account{ID: f.account, Email: "owner@example.test", OwnerName: "Owner",
		Restaurant: f.slug, Slug: f.slug, PasswordHash: "must-not-leak", CreatedAt: created}
	s.Subs[f.subscription] = &Subscription{ID: f.subscription, AccountID: f.account, Status: "trial",
		PlanID: "growth", MonthlyPaisa: 1200000, TrialEndsAt: f.end, CurrentPeriodEnd: f.end}
	s.Tenants[f.tenant] = &Tenant{ID: f.tenant, AccountID: f.account, Slug: f.slug,
		Status: "provisioned", Branch: "Main", TablesCount: 8, MenuItems: []MenuItem{{Name: "Tea", PricePaisa: 1200}},
		StaffPINHash: "must-not-leak"}
	s.Invoices[f.invoice] = &Invoice{ID: f.invoice, AccountID: f.account, AmountPaisa: 1200000,
		Status: "unpaid", Kind: "initial", PeriodStart: created, PeriodEnd: f.end, CreatedAt: created}
}

func TestAdminListSnapshotJSONViewsAndRoutes(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	f := billingFixture{account: "account-1", subscription: "subscription-1", tenant: "tenant-1", invoice: "invoice-1", slug: "snapshot-cafe", end: now}
	seedAdminListJSON(t, s, f)
	tenants, err := s.adminTenantViews(context.Background())
	if err != nil || len(tenants) != 1 {
		t.Fatalf("tenant views: %+v %v", tenants, err)
	}
	v := tenants[0]
	if v.Restaurant != f.slug || v.OwnerEmail != "owner@example.test" || v.PlanID != "growth" ||
		v.PlanName != "Growth" || v.MenuCount != 1 || !v.StaffPINSet || v.LatestInvoiceID != f.invoice {
		t.Fatalf("tenant view mismatch: %+v", v)
	}
	v.MenuItems[0].Name = "changed"
	if s.Tenants[f.tenant].MenuItems[0].Name != "Tea" {
		t.Fatal("tenant menu view aliases stored JSON data")
	}
	invoices, err := s.adminInvoiceViews(context.Background())
	if err != nil || len(invoices) != 1 || invoices[0].ID != f.invoice ||
		invoices[0].Restaurant != f.slug || invoices[0].Slug != f.slug || invoices[0].OwnerEmail != "owner@example.test" {
		t.Fatalf("invoice views: %+v %v", invoices, err)
	}
	invoices[0].AmountPaisa = 1
	if s.Invoices[f.invoice].AmountPaisa != 1200000 {
		t.Fatal("invoice view aliases stored JSON data")
	}

	h := Handler(s)
	for _, path := range []string{"/api/v1/admin/tenants", "/api/v1/admin/invoices", "/api/v1/admin/tenants/" + f.slug} {
		if rec := adminReq(h, "GET", path, "", "ordinary@example.test"); rec.Code != http.StatusForbidden {
			t.Fatalf("auth %s: %d", path, rec.Code)
		}
	}
	tenRec := adminReq(h, "GET", "/api/v1/admin/tenants", "", MasterAdminEmail)
	if tenRec.Code != http.StatusOK || tenRec.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(tenRec.Body.String(), f.slug) || strings.Contains(tenRec.Body.String(), "must-not-leak") {
		t.Fatalf("tenant response: %d %s", tenRec.Code, tenRec.Body.String())
	}
	invRec := adminReq(h, "GET", "/api/v1/admin/invoices", "", MasterAdminEmail)
	if invRec.Code != http.StatusOK || invRec.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(invRec.Body.String(), f.invoice) || strings.Contains(invRec.Body.String(), "must-not-leak") {
		t.Fatalf("invoice response: %d %s", invRec.Code, invRec.Body.String())
	}
	detail := adminReq(h, "GET", "/api/v1/admin/tenants/"+f.slug, "", MasterAdminEmail)
	if detail.Code != http.StatusOK || !strings.Contains(detail.Body.String(), f.invoice) {
		t.Fatalf("tenant detail: %d %s", detail.Code, detail.Body.String())
	}

	s.Accounts["broken"] = nil
	for _, path := range []string{"/api/v1/admin/tenants", "/api/v1/admin/invoices", "/api/v1/admin/tenants/" + f.slug} {
		rec := adminReq(h, "GET", path, "", MasterAdminEmail)
		if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), `"tenants"`) ||
			strings.Contains(rec.Body.String(), `"invoices"`) || strings.Contains(rec.Body.String(), "must-not-leak") {
			t.Fatalf("invalid JSON record returned partial success for %s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
}

func TestAdminListSnapshotJSONMissingRelationsFailClosed(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s.Tenants["orphan"] = &Tenant{ID: "orphan", AccountID: "missing-account", Slug: "orphan"}
	if _, err := s.adminTenantViews(context.Background()); err == nil {
		t.Fatal("orphan tenant produced an incomplete admin view")
	}
	delete(s.Tenants, "orphan")
	s.Invoices["orphan"] = &Invoice{ID: "orphan", AccountID: "missing-account"}
	if _, err := s.adminInvoiceViews(context.Background()); err == nil {
		t.Fatal("orphan invoice produced an incomplete admin view")
	}
}

func assertAdminJSONParity(t *testing.T, label string, got, want any) {
	t.Helper()
	gotJSON, gotErr := json.Marshal(got)
	wantJSON, wantErr := json.Marshal(want)
	if gotErr != nil || wantErr != nil || string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s JSON mismatch:\nPG=%s\nJSON=%s\npgMarshalErr=%v jsonMarshalErr=%v",
			label, gotJSON, wantJSON, gotErr, wantErr)
	}
}

func TestAdminListSnapshotPostgresParity(t *testing.T) {
	pgStore, reader := billingTestStores(t)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	f := seedBillingFixture(t, pgStore, "snapshot-parity", now)
	ctx := context.Background()
	if _, err := pgStore.pg.Exec(ctx, "UPDATE accounts SET owner_name='Owner' WHERE id=$1", f.account); err != nil {
		t.Fatal(err)
	}
	if _, err := pgStore.pg.Exec(ctx, `UPDATE tenants SET tables_count=8,menu_items=$1::jsonb,staff_pin_hash='configured' WHERE id=$2`,
		`[{"name":"Tea","price_paisa":1200}]`, f.tenant); err != nil {
		t.Fatal(err)
	}
	latestSubID := newID()
	latestEnd := now.Add(48 * time.Hour)
	if _, err := pgStore.pg.Exec(ctx, `INSERT INTO subscriptions(id,account_id,status,plan_id,sendqon_addon,monthly_paisa,trial_ends_at,current_period_end)
		VALUES($1,$2,'active','pro',false,2400000,$3,$3)`, latestSubID, f.account, latestEnd); err != nil {
		t.Fatal(err)
	}
	latestInvoiceID := newID()
	latestCreated := now.Add(time.Hour)
	if _, err := pgStore.pg.Exec(ctx, `INSERT INTO invoices(id,account_id,amount_paisa,status,kind,period_start,period_end,created_at)
		VALUES($1,$2,2400000,'unpaid','renewal',$3,$4,$5)`, latestInvoiceID, f.account, now, latestEnd, latestCreated); err != nil {
		t.Fatal(err)
	}

	jsonStore, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	seedAdminListJSON(t, jsonStore, f)
	jsonStore.Accounts[f.account].Email = f.slug + "@example.test"
	jsonStore.Subs[latestSubID] = &Subscription{ID: latestSubID, AccountID: f.account, Status: "active", PlanID: "pro",
		MonthlyPaisa: 2400000, TrialEndsAt: latestEnd, CurrentPeriodEnd: latestEnd}
	jsonStore.Tenants[f.tenant].TablesCount = 8
	jsonStore.Tenants[f.tenant].MenuItems = []MenuItem{{Name: "Tea", PricePaisa: 1200}}
	jsonStore.Tenants[f.tenant].StaffPINHash = "configured"
	jsonStore.Invoices[latestInvoiceID] = &Invoice{ID: latestInvoiceID, AccountID: f.account, AmountPaisa: 2400000,
		Status: "unpaid", Kind: "renewal", PeriodStart: now, PeriodEnd: latestEnd, CreatedAt: latestCreated}

	wantTenants, err := jsonStore.adminTenantViews(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotTenants, err := reader.adminTenantViews(ctx)
	if err != nil {
		t.Fatalf("PostgreSQL tenant view: %v", err)
	}
	assertAdminJSONParity(t, "tenant parity", gotTenants, wantTenants)
	wantInvoices, err := jsonStore.adminInvoiceViews(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotInvoices, err := reader.adminInvoiceViews(ctx)
	if err != nil {
		t.Fatalf("PostgreSQL invoice view: %v", err)
	}
	assertAdminJSONParity(t, "invoice parity", gotInvoices, wantInvoices)
	encoded, err := json.Marshal(gotTenants)
	if err != nil || strings.Contains(string(encoded), "configured") || strings.Contains(string(encoded), "password_hash") {
		t.Fatalf("tenant view leaked internal hash marker: %s %v", encoded, err)
	}
}

func TestAdminListSnapshotPostgresQueryAndScanFailures(t *testing.T) {
	t.Run("query failure returns 503 for both lists", func(t *testing.T) {
		s, _ := billingTestStores(t)
		f := seedBillingFixture(t, s, "query-failure", time.Now().UTC())
		ctx := context.Background()
		if _, err := s.pg.Exec(ctx, "ALTER TABLE accounts RENAME TO accounts_unavailable"); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/api/v1/admin/tenants", "/api/v1/admin/invoices", "/api/v1/admin/tenants/" + f.slug} {
			rec := adminReq(Handler(s), "GET", path, "", MasterAdminEmail)
			if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "accounts_unavailable") ||
				strings.Contains(rec.Body.String(), `"tenants"`) || strings.Contains(rec.Body.String(), `"invoices"`) {
				t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
			}
		}
	})
	t.Run("invalid tenant JSON scan returns 503", func(t *testing.T) {
		s, _ := billingTestStores(t)
		f := seedBillingFixture(t, s, "scan-failure", time.Now().UTC())
		if _, err := s.pg.Exec(context.Background(), `UPDATE tenants SET menu_items='{"invalid":true}'::jsonb WHERE id=$1`, f.tenant); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/api/v1/admin/tenants", "/api/v1/admin/invoices"} {
			rec := adminReq(Handler(s), "GET", path, "", MasterAdminEmail)
			if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "invalid") ||
				strings.Contains(rec.Body.String(), `"tenants"`) || strings.Contains(rec.Body.String(), `"invoices"`) {
				t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
			}
		}
	})
	t.Run("invoice scan failure returns 503", func(t *testing.T) {
		s, _ := billingTestStores(t)
		seedBillingFixture(t, s, "invoice-scan-failure", time.Now().UTC())
		if _, err := s.pg.Exec(context.Background(), "ALTER TABLE invoices ALTER COLUMN amount_paisa TYPE TEXT USING amount_paisa::text"); err != nil {
			t.Fatal(err)
		}
		rec := adminReq(Handler(s), "GET", "/api/v1/admin/invoices", "", MasterAdminEmail)
		if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), `"invoices"`) ||
			strings.Contains(rec.Body.String(), "amount_paisa") {
			t.Fatalf("invoice scan failure: %d %s", rec.Code, rec.Body.String())
		}
	})
}
