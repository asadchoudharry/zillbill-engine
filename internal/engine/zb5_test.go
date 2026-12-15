package engine

import (
	"bytes"
	"context"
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

// Onboarding details are saved with the tenant; the staff PIN is stored
// only as a hash and never appears in any API response. Identity comes
// from the Keycloak session email (single flow).
func TestOnboardingSavedAndPINHashed(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	ws, existed, err := s.Onboard(context.Background(), "owner@zb5.example.com", "Test Owner", "ZB5 Diner", "growth", true, Onboarding{
		OwnerName: "Test Owner", BranchName: "Gulberg Branch", TablesCount: 14,
		MenuItems: []MenuItem{{Name: "Chicken Karahi", PricePaisa: 245000}, {Name: "Naan", PricePaisa: 6000}, {Name: "  "}},
		StaffPIN:  "1234",
	}, time.Now().UTC())
	if err != nil || existed {
		t.Fatalf("onboard err=%v existed=%v", err, existed)
	}
	view, viewErr := dashboardView(&session{Email: "owner@zb5.example.com", Name: "Test Owner"}, ws, time.Now().UTC())
	if viewErr != nil {
		t.Fatal(viewErr)
	}
	raw, _ := json.Marshal(view)
	if strings.Contains(string(raw), "staff_pin_hash") || strings.Contains(string(raw), "pbkdf2") {
		t.Fatalf("hash leaked in dashboard view: %s", raw)
	}
	ten := ws.Tenant.Public()
	if ws.Account.OwnerName != "Test Owner" || ten.Branch != "Gulberg Branch" ||
		ten.TablesCount != 14 || len(ten.MenuItems) != 2 || !ten.StaffPINSet {
		t.Fatalf("onboarding not saved: %+v", ten)
	}
	for _, t2 := range s.Tenants {
		if t2.StaffPINHash == "" || t2.StaffPINHash == "1234" || !strings.HasPrefix(t2.StaffPINHash, "pbkdf2-sha256$") {
			t.Fatalf("staff PIN not hashed at rest: %q", t2.StaffPINHash)
		}
		if ok, _ := verifyPassword(t2.StaffPINHash, "1234"); !ok {
			t.Fatal("staff PIN hash does not verify")
		}
	}
	// Duplicate onboarding returns the existing workspace, never a second tenant.
	ws2, existed, err := s.Onboard(context.Background(), "owner@zb5.example.com", "Test Owner", "Another Name", "pro", false, Onboarding{}, time.Now().UTC())
	if err != nil || !existed || ws2.Tenant.Slug != ws.Tenant.Slug || len(s.Tenants) != 1 {
		t.Fatalf("duplicate onboarding: existed=%v err=%v tenants=%d", existed, err, len(s.Tenants))
	}
	// Bad PIN / tables rejected, nothing stored.
	for _, ob := range []Onboarding{{StaffPIN: "12"}, {TablesCount: 9999}} {
		if _, _, err := s.Onboard(context.Background(), "a@b.example.com", "A", "X", "growth", false, ob, time.Now().UTC()); err == nil {
			t.Fatal("invalid onboarding accepted")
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
	if allowed, _, _, err := s.TenantAccess(context.Background(), ten.Slug, now); err != nil || !allowed {
		t.Fatalf("trial tenant access: allowed=%v err=%v", allowed, err)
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
	if allowed, ts, ss, err := s.TenantAccess(context.Background(), ten.Slug, after); err != nil || allowed || ts != "suspended" || ss != "expired" {
		t.Fatalf("expired tenant access: allowed=%v tenant=%s subscription=%s err=%v", allowed, ts, ss, err)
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
	if allowed, _, _, err := s.TenantAccess(context.Background(), ten.Slug, after); err != nil || !allowed {
		t.Fatalf("paid tenant access: allowed=%v err=%v", allowed, err)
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
