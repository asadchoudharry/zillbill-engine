package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func adminReq(h http.Handler, method, path, body, adminEmail string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if adminEmail != "" {
		req.Header.Set("X-Admin-Email", adminEmail)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Panel backend: stats/tenants/invoices views, suspend/activate cycle,
// trial extend, demo status, mark-paid idempotent — all behind the
// master-admin check.
func TestAdminPanelEndpoints(t *testing.T) {
	store, _ := NewStore("")
	now := time.Now().UTC()
	_, _, ten, inv, err := store.SignupPlan("owner@example.com", "password123", "Panel Test Kitchen",
		"growth", false, Onboarding{BranchName: "Main", TablesCount: 12,
			MenuItems: []MenuItem{{Name: "Biryani", PricePaisa: 45000}}}, now)
	if err != nil {
		t.Fatal(err)
	}
	demo, err := store.CreateDemoRequest(DemoRequest{
		FullName: "Lead One", BusinessEmail: "lead@example.com", Phone: "0300",
		RestaurantName: "Lead Restaurant", Locations: 1}, now)
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(store) // dev header-admin mode

	// Non-master and anonymous are refused everywhere.
	for _, path := range []string{"/api/v1/admin/stats", "/api/v1/admin/tenants", "/api/v1/admin/invoices", "/api/v1/admin/reminder-delivery"} {
		if rec := adminReq(h, "GET", path, "", "owner@example.com"); rec.Code != 403 {
			t.Fatalf("%s non-master: got %d want 403", path, rec.Code)
		}
		if rec := adminReq(h, "GET", path, "", ""); rec.Code != 403 {
			t.Fatalf("%s anonymous(dev): got %d want 403", path, rec.Code)
		}
	}
	if rec := adminReq(h, "POST", "/api/v1/admin/tenants/"+ten.Slug+"/suspend", "", "owner@example.com"); rec.Code != 403 {
		t.Fatalf("suspend non-master: got %d want 403", rec.Code)
	}

	// Stats reflect the trial tenant + pending demo.
	rec := adminReq(h, "GET", "/api/v1/admin/stats", "", MasterAdminEmail)
	if rec.Code != 200 {
		t.Fatalf("stats: %d %s", rec.Code, rec.Body)
	}
	var stats map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &stats)
	if stats["tenants_total"] != float64(1) || stats["trial"] != float64(1) ||
		stats["expected_monthly_paisa"] != float64(1200000) ||
		stats["demo_requests_pending"] != float64(1) || stats["unpaid_invoices"] != float64(1) {
		t.Fatalf("stats wrong: %v", stats)
	}

	// Tenant list/detail joined view.
	rec = adminReq(h, "GET", "/api/v1/admin/tenants/"+ten.Slug, "", MasterAdminEmail)
	var detail struct {
		Tenant AdminTenantView `json:"tenant"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &detail)
	if rec.Code != 200 || detail.Tenant.Subdomain != ten.Slug+".zillbill.com" ||
		detail.Tenant.PlanName != "Growth" || detail.Tenant.TablesCount != 12 ||
		detail.Tenant.MenuCount != 1 || detail.Tenant.InvoiceStatus != "unpaid" {
		t.Fatalf("tenant detail wrong: %d %+v", rec.Code, detail.Tenant)
	}
	if strings.Contains(rec.Body.String(), "password") || strings.Contains(rec.Body.String(), "staff_pin_hash") {
		t.Fatal("secret material leaked in tenant view")
	}

	// Suspend blocks access; activate restores it.
	if rec := adminReq(h, "POST", "/api/v1/admin/tenants/"+ten.Slug+"/suspend", "", MasterAdminEmail); rec.Code != 200 {
		t.Fatalf("suspend: %d %s", rec.Code, rec.Body)
	}
	if allowed, _, _, err := store.TenantAccess(context.Background(), ten.Slug, now); err != nil || allowed {
		t.Fatalf("suspended tenant access: allowed=%v err=%v", allowed, err)
	}
	if rec := adminReq(h, "POST", "/api/v1/admin/tenants/"+ten.Slug+"/activate", "", MasterAdminEmail); rec.Code != 200 {
		t.Fatalf("activate: %d %s", rec.Code, rec.Body)
	}
	if allowed, _, _, err := store.TenantAccess(context.Background(), ten.Slug, now); err != nil || !allowed {
		t.Fatalf("activated tenant access: allowed=%v err=%v", allowed, err)
	}
	if rec := adminReq(h, "POST", "/api/v1/admin/tenants/ghost-xyz/suspend", "", MasterAdminEmail); rec.Code != 404 {
		t.Fatalf("ghost suspend: got %d want 404", rec.Code)
	}

	// Trial extend pushes the period end out.
	before := detail.Tenant.CurrentPeriodEnd
	rec = adminReq(h, "POST", "/api/v1/admin/tenants/"+ten.Slug+"/extend-trial", `{"days":10}`, MasterAdminEmail)
	_ = json.Unmarshal(rec.Body.Bytes(), &detail)
	if rec.Code != 200 || !detail.Tenant.CurrentPeriodEnd.After(before.AddDate(0, 0, 9)) ||
		detail.Tenant.SubStatus != "trial" {
		t.Fatalf("extend-trial wrong: %d %+v", rec.Code, detail.Tenant)
	}
	if rec := adminReq(h, "POST", "/api/v1/admin/tenants/"+ten.Slug+"/extend-trial", `{"days":9999}`, MasterAdminEmail); rec.Code != 400 {
		t.Fatalf("extend-trial bad days: got %d want 400", rec.Code)
	}

	// Invoices list + mark-paid idempotent.
	rec = adminReq(h, "GET", "/api/v1/admin/invoices", "", MasterAdminEmail)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), inv.ID) ||
		!strings.Contains(rec.Body.String(), `"slug":"`+ten.Slug+`"`) {
		t.Fatalf("invoices wrong: %d %s", rec.Code, rec.Body)
	}
	for i := 0; i < 2; i++ {
		rec = adminReq(h, "POST", "/api/v1/admin/invoices/"+inv.ID+"/mark-paid", "", MasterAdminEmail)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"paid"`) {
			t.Fatalf("mark-paid #%d: %d %s", i, rec.Code, rec.Body)
		}
	}

	// Demo request status flow + validation.
	rec = adminReq(h, "POST", "/api/v1/admin/demo-requests/"+demo.ID+"/status", `{"status":"contacted"}`, MasterAdminEmail)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"contacted"`) {
		t.Fatalf("demo status: %d %s", rec.Code, rec.Body)
	}
	if rec := adminReq(h, "POST", "/api/v1/admin/demo-requests/"+demo.ID+"/status", `{"status":"bogus"}`, MasterAdminEmail); rec.Code != 400 {
		t.Fatalf("demo bad status: got %d want 400", rec.Code)
	}
}

// The panel logs in through the BFF session cookie: master session gets
// in, another user's session is 403, no session (issuer configured) 401.
func TestAdminSessionCookieGate(t *testing.T) {
	store, _ := NewStore("")
	cfg := OIDCConfig{Issuer: "https://login.example/realms/zillbill", ClientID: "zillbill-engine"}
	// Build the handler the same way HandlerWithConfig does, but keep a
	// handle on the auth service to inject sessions.
	verifier := newOIDCVerifier(cfg)
	auth := newAuthService(cfg, verifier)
	auth.sessions["master-sess"] = &session{Email: MasterAdminEmail, MasterAdmin: true, ExpiresAt: time.Now().Add(time.Hour)}
	auth.sessions["user-sess"] = &session{Email: "owner@example.com", ExpiresAt: time.Now().Add(time.Hour)}

	h := handlerWithAuth(store, cfg, auth)
	if rec := adminReq(h, "GET", "/api/v1/admin/stats", "", ""); rec.Code != 401 {
		t.Fatalf("anonymous with issuer: got %d want 401", rec.Code)
	}
	for cookie, want := range map[string]int{"master-sess": 200, "user-sess": 403} {
		req := httptest.NewRequest("GET", "/api/v1/admin/stats", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("session %s: got %d want %d (%s)", cookie, rec.Code, want, rec.Body)
		}
	}
}
