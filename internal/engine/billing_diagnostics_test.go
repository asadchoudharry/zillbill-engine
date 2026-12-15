package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestBillingDiagnosticsJSONReadOnly(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	end := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	seed := func(label, status string, period time.Time) {
		s.Accounts[label] = &Account{ID: label, Restaurant: label, Slug: label,
			Email: label + "@example.test", PasswordHash: "private-hash"}
		s.Subs[label] = &Subscription{ID: label, AccountID: label, Status: status, CurrentPeriodEnd: period}
		s.Tenants[label] = &Tenant{ID: label, AccountID: label, Slug: label, Status: "suspended", StaffPINHash: "private-pin"}
	}
	seed("clean", "expired", end)
	seed("bad", "expired", end.Add(time.Hour))
	seed("missing", "expired", end.Add(2*time.Hour))
	seed("manual-suspension", "active", end.AddDate(0, 1, 0))
	s.Tenants["missing"].Status = "provisioned"
	for _, id := range []string{"clean", "bad"} {
		sub := s.Subs[id]
		s.Invoices[id] = &Invoice{ID: id, AccountID: id, Kind: "renewal", Status: "unpaid", PeriodEnd: sub.CurrentPeriodEnd}
		key := id + "|renewal_invoice|" + sub.CurrentPeriodEnd.Format(time.RFC3339)
		s.Reminders[id] = &Reminder{ID: id, AccountID: id, Kind: "renewal_invoice", InvoiceID: id, DedupeKey: key, Status: "sent"}
	}
	s.Reminders["bad"].InvoiceID = "clean" // wrong account's invoice
	before, err := json.Marshal([]any{s.Accounts, s.Subs, s.Tenants, s.Invoices, s.Reminders})
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(s)
	path := "/api/v1/admin/billing-diagnostics"
	for _, email := range []string{"", "ordinary@example.test"} {
		rec := adminReq(h, "GET", path, "", email)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("non-admin request returned %d", rec.Code)
		}
	}
	for _, suffix := range []string{"?issue=invalid", "?limit=0", "?offset=-1"} {
		if rec := adminReq(h, "GET", path+suffix, "", MasterAdminEmail); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad query %s returned %d", suffix, rec.Code)
		}
	}
	rec := adminReq(h, "GET", path+"?limit=1", "", MasterAdminEmail)
	var page struct {
		Findings []billingDiagnosticView `json:"findings"`
		HasMore  bool                    `json:"has_more"`
		Scope    string                  `json:"scope"`
	}
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" ||
		json.Unmarshal(rec.Body.Bytes(), &page) != nil || !page.HasMore || len(page.Findings) != 1 ||
		page.Findings[0].SubscriptionID != "missing" || page.Scope != "current_expired_subscriptions" {
		t.Fatalf("first page: %d %s", rec.Code, rec.Body.String())
	}
	rec = adminReq(h, "GET", path+"?limit=1&offset=1", "", MasterAdminEmail)
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &page) != nil || page.HasMore ||
		len(page.Findings) != 1 || page.Findings[0].SubscriptionID != "bad" ||
		!reflect.DeepEqual(page.Findings[0].Issues, []string{issueReminderLink}) {
		t.Fatalf("second page: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "private-hash") || strings.Contains(rec.Body.String(), "private-pin") ||
		strings.Contains(rec.Body.String(), "@example.test") || strings.Contains(rec.Body.String(), "dedupe_key") ||
		strings.Contains(rec.Body.String(), `"clean"`) {
		t.Fatalf("unexpected private/foreign fields: %s", rec.Body.String())
	}
	filtered, more, err := s.listBillingDiagnostics(context.Background(), issueMissingRenewal, 25, 0)
	if err != nil || more || len(filtered) != 1 || filtered[0].SubscriptionID != "missing" {
		t.Fatalf("filter: %+v %v", filtered, err)
	}
	after, err := json.Marshal([]any{s.Accounts, s.Subs, s.Tenants, s.Invoices, s.Reminders})
	if err != nil || string(before) != string(after) {
		t.Fatal("read-only check changed persisted records")
	}
}

func TestBillingDiagnosticsPostgres(t *testing.T) {
	s, other := billingTestStores(t)
	ctx := context.Background()
	end := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	clean := seedBillingFixture(t, s, "diag-clean", end)
	bad := seedBillingFixture(t, s, "diag-bad", end.Add(time.Minute))
	missing := seedBillingFixture(t, s, "diag-missing", end.Add(2*time.Minute))
	void := seedBillingFixture(t, s, "diag-void", end.Add(3*time.Minute))
	paid := seedBillingFixture(t, s, "diag-paid", end.Add(4*time.Minute))
	manual := seedBillingFixture(t, s, "diag-manual", end.AddDate(0, 1, 0))
	for _, f := range []billingFixture{clean, bad, missing, void, paid} {
		if _, err := s.pg.Exec(ctx, "UPDATE subscriptions SET status='expired' WHERE id=$1", f.subscription); err != nil {
			t.Fatal(err)
		}
		if f.account != missing.account {
			if _, err := s.pg.Exec(ctx, "UPDATE tenants SET status='suspended' WHERE id=$1", f.tenant); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s.pg.Exec(ctx, "UPDATE tenants SET status='suspended' WHERE id=$1", manual.tenant); err != nil {
		t.Fatal(err)
	}
	addRenewal := func(f billingFixture, status string) string {
		id := newID()
		if _, err := s.pg.Exec(ctx, `INSERT INTO invoices(id,account_id,amount_paisa,status,kind,period_start,period_end,created_at)
			VALUES($1,$2,1200000,$3,'renewal',$4,$4,$4)`, id, f.account, status, f.end); err != nil {
			t.Fatal(err)
		}
		return id
	}
	cleanID := addRenewal(clean, "unpaid")
	badID := addRenewal(bad, "unpaid")
	addRenewal(void, "void")
	addRenewal(paid, "paid")
	for _, row := range []struct {
		f billingFixture
		id string
	}{
		{clean, cleanID}, {bad, cleanID},
	} {
		key := row.f.account + "|renewal_invoice|" + row.f.end.UTC().Format(time.RFC3339)
		if _, err := s.pg.Exec(ctx, `INSERT INTO reminders(id,account_id,invoice_id,kind,dedupe_key,status,created_at)
			VALUES($1,$2,$3,'renewal_invoice',$4,'sent',$5)`, newID(), row.f.account, row.id, key, end); err != nil {
			t.Fatal(err)
		}
	}
	before := readBillingSnapshot(t, s, missing)
	rows, more, err := other.listBillingDiagnostics(ctx, "", 100, 0)
	if err != nil || more || len(rows) != 3 {
		t.Fatalf("postgres findings: %+v %v", rows, err)
	}
	if rows[0].SubscriptionID != paid.subscription || !reflect.DeepEqual(rows[0].Issues, []string{issuePaidRenewalExpired}) ||
		rows[1].SubscriptionID != missing.subscription || !reflect.DeepEqual(rows[1].Issues, []string{issueTenantNotSuspended, issueMissingRenewal}) ||
		rows[2].SubscriptionID != bad.subscription || rows[2].RenewalInvoiceID != badID ||
		!reflect.DeepEqual(rows[2].Issues, []string{issueReminderLink}) {
		t.Fatalf("wrong PostgreSQL findings: %+v", rows)
	}
	if readBillingSnapshot(t, s, missing) != before {
		t.Fatal("diagnostics modified a billing record")
	}
	page, more, err := other.listBillingDiagnostics(ctx, issueReminderLink, 1, 0)
	if err != nil || more || len(page) != 1 || page[0].SubscriptionID != bad.subscription {
		t.Fatalf("filtered PostgreSQL page: %+v %v", page, err)
	}
	// A missing source table must produce an error, not a healthy empty result.
	if _, err := s.pg.Exec(ctx, "ALTER TABLE reminders RENAME TO reminders_unavailable"); err != nil {
		t.Fatal(err)
	}
	rec := adminReq(Handler(other), "GET", "/api/v1/admin/billing-diagnostics", "", MasterAdminEmail)
	if rec.Code != 503 || strings.Contains(rec.Body.String(), "reminders_unavailable") {
		t.Fatalf("failure handling: %d %s", rec.Code, rec.Body.String())
	}
}
