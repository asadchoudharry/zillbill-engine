package engine

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSignupTrialProvisioningInvoice(t *testing.T) {
	s, _ := NewStore("")
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	acc, sub, ten, inv, err := s.Signup("Owner@Example.com", "password123", "Salagon Restaurant", true, now)
	if err != nil {
		t.Fatal(err)
	}
	if acc.Slug != "salagon-restaurant" || ten.Slug != acc.Slug || ten.Status != "provisioned" {
		t.Fatalf("tenant provisioning wrong: %+v %+v", acc, ten)
	}
	if sub.Status != "trial" || sub.MonthlyPaisa != 1500000 {
		t.Fatalf("package wrong: %+v", sub)
	}
	if !sub.TrialEndsAt.Equal(now.AddDate(0, 0, 3)) {
		t.Fatalf("trial not 3 days: %v", sub.TrialEndsAt)
	}
	if inv.AmountPaisa != 1500000 || inv.Status != "unpaid" {
		t.Fatalf("invoice wrong: %+v", inv)
	}
	if _, _, _, _, err := s.Signup("owner@example.com", "password123", "Dup", false, now); err == nil {
		t.Fatal("duplicate signup accepted")
	}
	if _, err := s.Authenticate("owner@example.com", "password123"); err != nil {
		t.Fatal(err)
	}
	// payment verification activates
	if _, err := s.MarkInvoicePaid(inv.ID, now); err != nil {
		t.Fatal(err)
	}
	if sub.Status != "active" {
		t.Fatalf("not active after paid: %+v", sub)
	}
	// idempotent
	if _, err := s.MarkInvoicePaid(inv.ID, now); err != nil {
		t.Fatal(err)
	}
}

func TestTrialExpiryAndMasterAdmin(t *testing.T) {
	s, _ := NewStore("")
	now := time.Now().UTC()
	_, sub, _, _, err := s.Signup("a@b.com", "password123", "Cafe", false, now)
	if err != nil {
		t.Fatal(err)
	}
	if sub.MonthlyPaisa != PackagePricePaisa {
		t.Fatal("base price")
	}
	if n := s.ExpireTrials(now.AddDate(0, 0, 4)); n != 1 || sub.Status != "expired" {
		t.Fatalf("expiry failed n=%d status=%s", n, sub.Status)
	}
	if !IsMasterAdmin("asadchoudhary@rektrs.com") || IsMasterAdmin("a@b.com") {
		t.Fatal("master admin check")
	}
}

func TestHTTPAsUser(t *testing.T) {
	s, _ := NewStore("")
	h := Handler(s)
	// packages
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/packages", nil))
	if rec.Code != 200 {
		t.Fatalf("packages %d", rec.Code)
	}
	// signup as user
	body := bytes.NewBufferString(`{"email":"u@x.com","password":"password123","restaurant_name":"Test Diner","sendqon_addon":false}`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/signup", body))
	if rec.Code != 201 {
		t.Fatalf("signup %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Tenant struct{ Slug string } `json:"tenant"`
		Invoice struct{ ID string } `json:"invoice"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Tenant.Slug != "test-diner" {
		t.Fatalf("slug %s", out.Tenant.Slug)
	}
	// admin forbidden for non-master
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/admin/overview", nil)
	req.Header.Set("X-Admin-Email", "u@x.com")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin guard %d", rec.Code)
	}
	// master admin marks paid
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/admin/invoices/"+out.Invoice.ID+"/mark-paid", nil)
	req.Header.Set("X-Admin-Email", MasterAdminEmail)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("mark paid %d %s", rec.Code, rec.Body.String())
	}
}
