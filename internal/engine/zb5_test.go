package engine

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func zb5Handler(s *Store) http.Handler {
	return HandlerWithConfig(s, OIDCConfig{AllowHeaderAdmin: true, SignupRateLimit: -1, DemoRateLimit: -1, LoginRateLimit: -1})
}

// Onboarding wizard details are saved with the tenant; the staff PIN is
// stored only as a hash and never appears in any API response.
func TestOnboardingSavedAndPINHashed(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	h := zb5Handler(s)
	body := `{"email":"owner@zb5.example.com","password":"password123","restaurant_name":"ZB5 Diner","sendqon_addon":true,
		"onboarding":{"owner_name":"Test Owner","branch_name":"Gulberg Branch","tables_count":14,
		"menu_items":[{"name":"Chicken Karahi","price_paisa":245000},{"name":"Naan","price_paisa":6000},{"name":"  "}],
		"staff_pin":"1234"}}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/signup", bytes.NewBufferString(body)))
	if rec.Code != 201 {
		t.Fatalf("signup %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "1234") && !strings.Contains(rec.Body.String(), "245000") {
		t.Fatalf("staff PIN leaked in response: %s", rec.Body.String())
	}
	var out struct {
		Account struct {
			OwnerName string `json:"owner_name"`
		} `json:"account"`
		Tenant TenantView `json:"tenant"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Account.OwnerName != "Test Owner" || out.Tenant.Branch != "Gulberg Branch" ||
		out.Tenant.TablesCount != 14 || len(out.Tenant.MenuItems) != 2 || !out.Tenant.StaffPINSet {
		t.Fatalf("onboarding not saved in response: %+v", out)
	}
	for _, ten := range s.Tenants {
		if ten.StaffPINHash == "" || ten.StaffPINHash == "1234" || !strings.HasPrefix(ten.StaffPINHash, "pbkdf2-sha256$") {
			t.Fatalf("staff PIN not hashed at rest: %q", ten.StaffPINHash)
		}
		if ok, _ := verifyPassword(ten.StaffPINHash, "1234"); !ok {
			t.Fatal("staff PIN hash does not verify")
		}
	}
	// Bad PIN / tables rejected, nothing stored.
	for _, bad := range []string{
		`{"email":"a@b.example.com","password":"password123","restaurant_name":"X","onboarding":{"staff_pin":"12"}}`,
		`{"email":"a@b.example.com","password":"password123","restaurant_name":"X","onboarding":{"tables_count":9999}}`,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/signup", bytes.NewBufferString(bad)))
		if rec.Code != 400 {
			t.Fatalf("invalid onboarding accepted: %d %s", rec.Code, rec.Body.String())
		}
	}
	if len(s.Accounts) != 1 {
		t.Fatalf("invalid onboarding stored accounts: %d", len(s.Accounts))
	}
}

// Full billing cycle: signup -> trial -> pre-expiry reminder -> expire
// (tenant suspended, renewal invoice + reminder, idempotent) -> mark paid
// (active, tenant restored, period extended) -> second mark-paid no-op.
func TestBillingCycle(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	_, sub, ten, inv, err := s.Signup("bill@zb5.example.com", "password123", "Billing Diner", true, now)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Kind != "initial" || inv.AmountPaisa != 1200000 {
		t.Fatalf("initial invoice wrong: %+v", inv)
	}
	if allowed, _, _, _ := s.TenantAccess(ten.Slug, now); !allowed {
		t.Fatal("trial tenant should be allowed")
	}
	// 12h before trial end: one trial_ending reminder, no expiry. Idempotent.
	r := s.RunBilling(now.AddDate(0, 0, 3).Add(-12 * time.Hour))
	if r.Expired != 0 || r.RemindersQueued != 1 {
		t.Fatalf("pre-expiry run: %+v", r)
	}
	if r := s.RunBilling(now.AddDate(0, 0, 3).Add(-12 * time.Hour)); r.RemindersQueued != 0 {
		t.Fatalf("pre-expiry reminder not idempotent: %+v", r)
	}
	// After trial end: expire + suspend + renewal invoice + reminder.
	after := now.AddDate(0, 0, 4)
	r = s.RunBilling(after)
	if r.Expired != 1 || r.RenewalInvoices != 1 || r.RemindersQueued != 1 || r.TenantsSuspended != 1 {
		t.Fatalf("expiry run: %+v", r)
	}
	if sub.Status != "expired" || ten.Status != "suspended" {
		t.Fatalf("sub/tenant not expired/suspended: %s %s", sub.Status, ten.Status)
	}
	if allowed, ts, ss, _ := s.TenantAccess(ten.Slug, after); allowed || ts != "suspended" || ss != "expired" {
		t.Fatalf("expired tenant still allowed: %v %s %s", allowed, ts, ss)
	}
	// Idempotent: second run changes nothing.
	if r := s.RunBilling(after); r != (BillingResult{}) {
		t.Fatalf("billing run not idempotent: %+v", r)
	}
	var renewal *Invoice
	for _, v := range s.Invoices {
		if v.Kind == "renewal" {
			renewal = v
		}
	}
	if renewal == nil || renewal.AmountPaisa != 1200000 || renewal.Status != "unpaid" {
		t.Fatalf("renewal invoice wrong: %+v", renewal)
	}
	// Pay renewal: active again, tenant restored, period = pay date + 1 month.
	paid, err := s.MarkInvoicePaid(renewal.ID, after)
	if err != nil || paid.Status != "paid" {
		t.Fatalf("mark paid: %+v %v", paid, err)
	}
	if sub.Status != "active" || ten.Status != "provisioned" {
		t.Fatalf("not reactivated: %s %s", sub.Status, ten.Status)
	}
	if want := after.AddDate(0, 1, 0); !sub.CurrentPeriodEnd.Equal(want) {
		t.Fatalf("period end %v want %v", sub.CurrentPeriodEnd, want)
	}
	if allowed, _, _, _ := s.TenantAccess(ten.Slug, after); !allowed {
		t.Fatal("paid tenant should be allowed again")
	}
	// Second mark-paid is a no-op (period unchanged).
	end := sub.CurrentPeriodEnd
	if _, err := s.MarkInvoicePaid(renewal.ID, after.AddDate(0, 0, 5)); err != nil {
		t.Fatal(err)
	}
	if !sub.CurrentPeriodEnd.Equal(end) {
		t.Fatal("idempotent mark-paid extended the period")
	}
	// Paying the initial invoice early extends from trial end, not pay date.
	s2, _ := NewStore("")
	_, sub2, _, inv2, err := s2.Signup("early@zb5.example.com", "password123", "Early Diner", false, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.MarkInvoicePaid(inv2.ID, now); err != nil {
		t.Fatal(err)
	}
	if want := sub2.TrialEndsAt.AddDate(0, 1, 0); !sub2.CurrentPeriodEnd.Equal(want) {
		t.Fatalf("early pay period %v want %v", sub2.CurrentPeriodEnd, want)
	}
}

// Demo request admin list: master admin sees leads newest-first,
// non-master is refused.
func TestDemoAdminList(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	for i, name := range []string{"First", "Second"} {
		if _, err := s.CreateDemoRequest(DemoRequest{
			FullName: name, BusinessEmail: "lead@example.com", Phone: "0300",
			RestaurantName: "R", Locations: 1,
		}, now.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	h := zb5Handler(s)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/admin/demo-requests", nil))
	if rec.Code != 403 {
		t.Fatalf("unauthenticated demo list %d, want 403", rec.Code)
	}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/admin/demo-requests", nil)
	req.Header.Set("X-Admin-Email", "someone@else.example.com")
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("non-master demo list %d, want 403", rec.Code)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/admin/demo-requests", nil)
	req.Header.Set("X-Admin-Email", MasterAdminEmail)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("master demo list %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		DemoRequests []*DemoRequest `json:"demo_requests"`
		Count        int            `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Count != 2 ||
		out.DemoRequests[0].FullName != "Second" {
		t.Fatalf("demo list wrong: %s", rec.Body.String())
	}
}

// Public write endpoints are rate limited per IP.
func TestRateLimit(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	h := HandlerWithConfig(s, OIDCConfig{AllowHeaderAdmin: true, SignupRateLimit: 2, DemoRateLimit: 1, LoginRateLimit: -1})
	demo := `{"full_name":"A","business_email":"a@b.com","phone":"1","restaurant_name":"R","locations":1}`
	for i, want := range []int{201, 429} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/v1/demo-requests", bytes.NewBufferString(demo))
		req.RemoteAddr = "203.0.113.9:1234"
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("demo attempt %d: %d want %d", i, rec.Code, want)
		}
	}
	// A different IP is not limited by the first IP's hits.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/demo-requests", bytes.NewBufferString(demo))
	req.RemoteAddr = "203.0.113.10:1234"
	h.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("other IP demo %d, want 201", rec.Code)
	}
	// Tenant access endpoint: unknown slug 404.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/tenant/nope/access", nil))
	if rec.Code != 404 {
		t.Fatalf("unknown tenant access %d, want 404", rec.Code)
	}
}
