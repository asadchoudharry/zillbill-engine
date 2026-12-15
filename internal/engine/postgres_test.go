package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// Integration test against a real Postgres. Env-gated: set
// ZILLBILL_TEST_DATABASE_URL to a throwaway database; tables are truncated
// at start so never point it at production data.
func TestPostgresStoreCycle(t *testing.T) {
	dsn := os.Getenv("ZILLBILL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ZILLBILL_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	s, err := NewPostgresStore(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.pg.Exec(ctx, `TRUNCATE customer_plan_changes, customer_profiles, reminders, demo_requests, invoices, tenants, subscriptions, accounts`); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	ws, existed, err := s.Onboard(ctx, "pg@example.com", "PG Owner", "PG Diner", "growth", true, Onboarding{
		OwnerName: "PG Owner", BranchName: "PG Branch", TablesCount: 9,
		MenuItems: []MenuItem{{Name: "Karahi", PricePaisa: 245000}}, StaffPIN: "4321",
	}, now)
	if err != nil || existed {
		t.Fatalf("onboard err=%v existed=%v", err, existed)
	}
	view, viewErr := dashboardView(&session{Email: "pg@example.com", Name: "PG Owner"}, ws, now)
	if viewErr != nil { t.Fatal(viewErr) }
	raw, _ := json.Marshal(view)
	if strings.Contains(string(raw), "password_hash") || strings.Contains(string(raw), "pbkdf2") ||
		strings.Contains(string(raw), "staff_pin_hash") {
		t.Fatal("hash leaked in dashboard view")
	}
	var branch string
	var tables int
	var pinHash string
	if err := s.pg.QueryRow(ctx, `SELECT branch_name, tables_count, staff_pin_hash FROM tenants`).Scan(&branch, &tables, &pinHash); err != nil ||
		branch != "PG Branch" || tables != 9 || !strings.HasPrefix(pinHash, "pbkdf2-sha256$") {
		t.Fatalf("onboarding rows wrong: %q %d %q err=%v", branch, tables, pinHash, err)
	}
	if ws.Invoice.AmountPaisa != 1200000 || ws.Tenant.Slug != "pg-diner" || ws.Subscription.PlanID != "growth" {
		t.Fatalf("invoice/tenant wrong: %+v", ws)
	}
	// Duplicate onboarding returns existing workspace, no second tenant.
	if _, existed, err := s.Onboard(ctx, "pg@example.com", "PG Owner", "PG Diner", "pro", false, Onboarding{}, now); err != nil || !existed {
		t.Fatalf("duplicate onboarding existed=%v err=%v", existed, err)
	}
	// rows really in Postgres
	for _, tbl := range []string{"accounts", "subscriptions", "tenants", "invoices"} {
		var n int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM "+tbl).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s rows=%d err=%v", tbl, n, err)
		}
	}
	// restart simulation: new store, same DB
	s2, err := NewPostgresStore(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	h2 := zb5Handler(s2)
	rec := httptest.NewRecorder()
	// Workspace survives restart via Postgres; public password login is gone.
	if ws2, err := s2.WorkspaceByEmail(ctx, "pg@example.com"); err != nil || ws2 == nil || ws2.Tenant == nil || ws2.Tenant.Slug != "pg-diner" {
		t.Fatalf("workspace after restart: %+v err=%v", ws2, err)
	}
	h2.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/login", bytes.NewBufferString(`{}`)))
	if rec.Code != 410 {
		t.Fatalf("login want 410 got %d", rec.Code)
	}
	// ZB-5 billing cycle on PG: expiry suspends tenant, generates one
	// renewal invoice + queued reminder, second run is a no-op.
	after := time.Now().UTC().AddDate(0, 0, 4)
	res := s2.RunBilling(after)
	if res.Expired != 1 || res.RenewalInvoices != 1 || res.RemindersQueued < 1 || res.TenantsSuspended != 1 {
		t.Fatalf("billing run: %+v", res)
	}
	if res := s2.RunBilling(after); res != (BillingResult{}) {
		t.Fatalf("billing run not idempotent: %+v", res)
	}
	if allowed, ts, ss, err := s2.TenantAccess(ctx, "pg-diner", after); err != nil || allowed || ts != "suspended" || ss != "expired" {
		t.Fatalf("expired PG tenant access: allowed=%v tenant=%s subscription=%s err=%v", allowed, ts, ss, err)
	}
	var renewalID string
	if err := s2.pg.QueryRow(ctx, `SELECT id FROM invoices WHERE kind='renewal'`).Scan(&renewalID); err != nil {
		t.Fatalf("renewal invoice missing: %v", err)
	}
	// Two separate pools cannot claim the same reminder, including after a
	// worker interruption. The existing disposable DB has exactly one renewal.
	claim, err := s2.claimReminder(after)
	if err != nil || claim == nil || claim.Status != "sending" || claim.InvoiceID != renewalID {
		t.Fatalf("claim renewal: %+v, %v", claim, err)
	}
	other, err := s.claimReminder(after)
	if err != nil || other != nil {
		t.Fatalf("duplicate claim across pools: %+v, %v", other, err)
	}
	if err := s.recoverReminderClaims(after.Add(reminderReviewAfter)); err != nil {
		t.Fatal(err)
	}
	other, err = s.claimReminder(after.Add(reminderReviewAfter))
	if err != nil || other != nil {
		t.Fatalf("interrupted claim automatically resent: %+v, %v", other, err)
	}
	// A late definitive rejection may safely release this same attempt.
	retry := reminderFinished(claim.Reminder, errTestReminderRejected, after.Add(reminderReviewAfter))
	if err := s2.finishReminder(retry); err != nil {
		t.Fatal(err)
	}
	if other, err = s.claimReminder(after); err != nil || other != nil {
		t.Fatalf("retry before due: %+v, %v", other, err)
	}
	// Paying the renewal reactivates + unsuspends.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/admin/invoices/"+renewalID+"/mark-paid", nil)
	req.Header.Set("X-Admin-Email", MasterAdminEmail)
	h2.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("mark renewal paid %d %s", rec.Code, rec.Body.String())
	}
	suppressed, err := s.claimReminder(*retry.NextAttemptAt)
	if err != nil || suppressed == nil || suppressed.Status != "suppressed" {
		t.Fatalf("paid reminder was not suppressed: %+v, %v", suppressed, err)
	}
	if allowed, _, _, err := s2.TenantAccess(ctx, "pg-diner", after); err != nil || !allowed {
		t.Fatalf("paid PG tenant access: allowed=%v err=%v", allowed, err)
	}
	_ = now
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/admin/invoices/"+ws.Invoice.ID+"/mark-paid", nil)
	req.Header.Set("X-Admin-Email", MasterAdminEmail)
	h2.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("mark paid %d %s", rec.Code, rec.Body.String())
	}
	var status string
	if err := s2.pg.QueryRow(ctx, `SELECT status FROM subscriptions`).Scan(&status); err != nil || status != "active" {
		t.Fatalf("subscription status %q err=%v", status, err)
	}
	// idempotent
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/admin/invoices/"+ws.Invoice.ID+"/mark-paid", nil)
	req.Header.Set("X-Admin-Email", MasterAdminEmail)
	h2.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("mark paid idempotent %d", rec.Code)
	}
}


func TestWorkspaceByEmailPostgresRequiresExactlyOneSubscriptionAndTenant(t *testing.T) {
	tests := []struct {
		name string
		mutate func(*testing.T, *Store, billingFixture)
	}{
		{name: "missing subscription", mutate: func(t *testing.T, s *Store, f billingFixture) {
			if _, err := s.pg.Exec(context.Background(), "DELETE FROM subscriptions WHERE account_id=$1", f.account); err != nil { t.Fatal(err) }
		}},
		{name: "duplicate subscription", mutate: func(t *testing.T, s *Store, f billingFixture) {
			if _, err := s.pg.Exec(context.Background(), `INSERT INTO subscriptions(id,account_id,status,monthly_paisa,trial_ends_at,current_period_end)
				VALUES($1,$2,'trial',1200000,$3,$3)`, newID(), f.account, f.end); err != nil { t.Fatal(err) }
		}},
		{name: "missing tenant", mutate: func(t *testing.T, s *Store, f billingFixture) {
			if _, err := s.pg.Exec(context.Background(), "DELETE FROM tenants WHERE account_id=$1", f.account); err != nil { t.Fatal(err) }
		}},
		{name: "duplicate tenant", mutate: func(t *testing.T, s *Store, f billingFixture) {
			if _, err := s.pg.Exec(context.Background(), `INSERT INTO tenants(id,account_id,slug,status,branch_name)
				VALUES($1,$2,$3,'provisioned','Duplicate')`, newID(), f.account, f.slug+"-duplicate"); err != nil { t.Fatal(err) }
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, other := billingTestStores(t)
			f := seedBillingFixture(t, s, "workspace-integrity", time.Now().UTC())
			tc.mutate(t, s, f)
			if _, err := other.WorkspaceByEmail(context.Background(), f.slug+"@example.test"); !errors.Is(err, ErrWorkspaceStoreUnavailable) {
				t.Fatalf("workspace integrity error=%v, want ErrWorkspaceStoreUnavailable", err)
			}
		})
	}
}

func TestWorkspaceByEmailPostgresKeepsInvoiceOptional(t *testing.T) {
	s, other := billingTestStores(t)
	f := seedBillingFixture(t, s, "workspace-no-invoice", time.Now().UTC())
	if _, err := s.pg.Exec(context.Background(), "DELETE FROM invoices WHERE account_id=$1", f.account); err != nil {
		t.Fatal(err)
	}
	ws, err := other.WorkspaceByEmail(context.Background(), f.slug+"@example.test")
	if err != nil || ws == nil || ws.Subscription == nil || ws.Tenant == nil || ws.Invoice != nil {
		t.Fatalf("optional invoice semantics changed: workspace=%+v err=%v", ws, err)
	}
	view, err := dashboardView(&session{Email: f.slug+"@example.test"}, ws, time.Now().UTC())
	invoice, invoiceTypeOK := view["invoice"].(*Invoice)
	if err != nil || view["onboarded"] != true || !invoiceTypeOK || invoice != nil {
		t.Fatalf("dashboard optional invoice projection=%v err=%v", view, err)
	}
}
