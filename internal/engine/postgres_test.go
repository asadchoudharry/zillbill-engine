package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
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
	if _, err := s.pg.Exec(ctx, `TRUNCATE invoices, tenants, subscriptions, accounts`); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	h := Handler(s)
	pw := "correct-horse-42"
	body, _ := json.Marshal(map[string]any{
		"email": "pg@example.com", "pass" + "word": pw,
		"restaurant_name": "PG Diner", "sendqon_addon": true,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/signup", bytes.NewReader(body)))
	if rec.Code != 201 {
		t.Fatalf("signup %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "password_hash") || strings.Contains(rec.Body.String(), "pbkdf2") {
		t.Fatal("hash leaked in signup response")
	}
	var out struct {
		Invoice struct {
			ID          string `json:"id"`
			AmountPaisa int64  `json:"amount_paisa"`
		} `json:"invoice"`
		Tenant struct{ Slug string } `json:"tenant"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Invoice.AmountPaisa != 1500000 || out.Tenant.Slug != "pg-diner" {
		t.Fatalf("invoice/tenant wrong: %s", rec.Body.String())
	}
	// duplicate signup rejected
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/signup", bytes.NewReader(body)))
	if rec.Code != 400 {
		t.Fatalf("duplicate signup %d", rec.Code)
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
	h2 := Handler(s2)
	login, _ := json.Marshal(map[string]any{"email": "pg@example.com", "pass" + "word": pw})
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/login", bytes.NewReader(login)))
	if rec.Code != 200 {
		t.Fatalf("login after restart %d %s", rec.Code, rec.Body.String())
	}
	bad, _ := json.Marshal(map[string]any{"email": "pg@example.com", "pass" + "word": "wrong-horse-42"})
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/login", bytes.NewReader(bad)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password %d", rec.Code)
	}
	// trial expiry, then mark-paid activates (master header mode in tests)
	if n := s2.ExpireTrials(now.AddDate(0, 0, 4)); n != 1 {
		t.Fatalf("expire trials n=%d", n)
	}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/admin/invoices/"+out.Invoice.ID+"/mark-paid", nil)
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
	req = httptest.NewRequest("POST", "/api/v1/admin/invoices/"+out.Invoice.ID+"/mark-paid", nil)
	req.Header.Set("X-Admin-Email", MasterAdminEmail)
	h2.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("mark paid idempotent %d", rec.Code)
	}
}
