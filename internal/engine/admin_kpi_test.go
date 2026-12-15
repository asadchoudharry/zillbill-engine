package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAdminKPIRouteJSON(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(s)
	path := "/api/v1/admin/stats"
	rec := adminReq(h, "GET", path, "", MasterAdminEmail)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("empty snapshot: %d %s", rec.Code, rec.Body.String())
	}
	var got AdminKPIs
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got != (AdminKPIs{}) {
		t.Fatalf("empty snapshot: %+v %v", got, err)
	}
	s.DemoRequests["invalid"] = nil
	rec = adminReq(h, "GET", path, "", MasterAdminEmail)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "tenants_total") ||
		!strings.Contains(rec.Body.String(), "Admin statistics unavailable") {
		t.Fatalf("misleading success on invalid data: %d %s", rec.Code, rec.Body.String())
	}
	if rec := adminReq(h, "GET", path, "", "ordinary@example.test"); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin status %d", rec.Code)
	}
}

func TestAdminKPIPostgresSnapshot(t *testing.T) {
	a, b := billingTestStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	f := seedBillingFixture(t, a, "stats", now.Add(time.Hour))
	if _, err := a.pg.Exec(ctx, `INSERT INTO tenants(id,account_id,slug,status,branch_name)
		VALUES($1,$2,'stats-branch','suspended','Branch')`, newID(), f.account); err != nil {
		t.Fatal(err)
	}
	if _, err := a.pg.Exec(ctx, `INSERT INTO demo_requests(id,full_name,business_email,phone,restaurant_name,locations,status,created_at)
		SELECT 'lead-'||n,'Test','lead@example.test','test','Test',1,
		CASE WHEN n<=620 THEN 'new' ELSE 'closed' END,$1::timestamptz + n*interval '1 second'
		FROM generate_series(1,725) n`, now); err != nil {
		t.Fatal(err)
	}
	before := AdminKPIs{TenantsTotal: 2, Trial: 2, Suspended: 1, ExpectedMonthlyPaisa: 2400000,
		UnpaidInvoices: 1, UnpaidPaisa: 1200000, DemoRequestsPending: 620, DemoRequestsTotal: 725}
	got, err := b.AdminStats(ctx)
	if err != nil || got != before {
		t.Fatalf("PG snapshot: %+v %v, expected %+v", got, err, before)
	}
	// An uncommitted multi-table change must be invisible to the reader.
	tx, err := a.pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{"UPDATE subscriptions SET status='expired' WHERE account_id=$1", []any{f.account}},
		{"UPDATE tenants SET status='suspended' WHERE account_id=$1", []any{f.account}},
		{"UPDATE invoices SET status='paid' WHERE id=$1", []any{f.invoice}},
		{"UPDATE demo_requests SET status='contacted' WHERE status='new'", nil},
	} {
		if _, err := tx.Exec(ctx, step.sql, step.args...); err != nil {
			t.Fatal(err)
		}
	}
	got, err = b.AdminStats(ctx)
	if err != nil || got != before {
		t.Fatalf("uncommitted state escaped: %+v %v", got, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	after := AdminKPIs{TenantsTotal: 2, Expired: 2, Suspended: 2, PaidPaisa: 1200000, DemoRequestsTotal: 725}
	got, err = b.AdminStats(ctx)
	if err != nil || got != after {
		t.Fatalf("postcommit snapshot: %+v %v, expected %+v", got, err, after)
	}
	// Drop no data: rename only a table in the isolated test schema.
	if _, err := a.pg.Exec(ctx, "ALTER TABLE demo_requests RENAME TO demo_requests_unavailable"); err != nil {
		t.Fatal(err)
	}
	if got, err := b.AdminStats(ctx); err == nil || got != (AdminKPIs{}) {
		t.Fatalf("failed query returned data: %+v %v", got, err)
	}
	rec := adminReq(Handler(b), "GET", "/api/v1/admin/stats", "", MasterAdminEmail)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "tenants_total") ||
		strings.Contains(rec.Body.String(), "demo_requests_unavailable") {
		t.Fatalf("failed query exposed internal data: %d %s", rec.Code, rec.Body.String())
	}
}
