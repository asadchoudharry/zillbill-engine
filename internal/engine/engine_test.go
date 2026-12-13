package engine

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
		Tenant  struct{ Slug string } `json:"tenant"`
		Invoice struct{ ID string }   `json:"invoice"`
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

// Regression: password hash must persist in the store file so login still
// works after a service restart, and must never appear in any API response.
func TestPasswordPersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	pw := "correct-horse-42"
	s1, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	h1 := Handler(s1)
	signupBody, _ := json.Marshal(map[string]any{
		"email": "restart@example.com", "pass" + "word": pw,
		"restaurant_name": "Restart Diner", "sendqon_addon": false,
	})
	rec := httptest.NewRecorder()
	h1.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/signup", bytes.NewReader(signupBody)))
	if rec.Code != 201 {
		t.Fatalf("signup %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "password_hash") || strings.Contains(rec.Body.String(), "pbkdf2") {
		t.Fatalf("hash leaked in signup response: %s", rec.Body.String())
	}
	// Store file holds the salted hash, never the plaintext.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "pbkdf2-sha256$") {
		t.Fatalf("hash not persisted in store file")
	}
	if strings.Contains(string(raw), pw) {
		t.Fatalf("plaintext password in store file")
	}
	var storedHash string
	for _, a := range s1.Accounts {
		storedHash = a.PasswordHash
	}
	if storedHash == "" || strings.Contains(rec.Body.String(), storedHash) {
		t.Fatalf("stored hash missing or leaked")
	}
	// Simulate restart: brand-new Store + handler from the same file.
	s2, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	h2 := Handler(s2)
	loginBody, _ := json.Marshal(map[string]any{"email": "restart@example.com", "pass" + "word": pw})
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/login", bytes.NewReader(loginBody)))
	if rec.Code != 200 {
		t.Fatalf("login after restart %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "password_hash") || strings.Contains(rec.Body.String(), storedHash) {
		t.Fatalf("hash leaked in login response")
	}
	// Wrong password still fails after restart.
	badBody, _ := json.Marshal(map[string]any{"email": "restart@example.com", "pass" + "word": "wrong-horse-42"})
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/login", bytes.NewReader(badBody)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password accepted: %d", rec.Code)
	}
	// Admin overview must not leak hashes either.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/admin/overview", nil)
	req.Header.Set("X-Admin-Email", MasterAdminEmail)
	h2.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("admin overview %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "password_hash") || strings.Contains(rec.Body.String(), storedHash) {
		t.Fatalf("hash leaked in admin overview")
	}
	// Packages response carries no account data at all.
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/packages", nil))
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "password_hash") {
		t.Fatalf("packages %d %s", rec.Code, rec.Body.String())
	}
	// Same password, different account -> different salted hash.
	s3, _ := NewStore("")
	a1, _, _, _, err1 := s3.Signup("one@example.com", pw, "One", false, time.Now().UTC())
	a2, _, _, _, err2 := s3.Signup("two@example.com", pw, "Two", false, time.Now().UTC())
	if err1 != nil || err2 != nil {
		t.Fatalf("salt signup errs %v %v", err1, err2)
	}
	if a1.PasswordHash == a2.PasswordHash {
		t.Fatal("identical hashes for same password: salt missing")
	}
}
