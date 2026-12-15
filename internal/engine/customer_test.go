package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCustomerBillingAndUpgradeIsolation(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	runCustomerBilling(t, s)
}
func TestCustomerBillingPostgres(t *testing.T) {
	dsn := os.Getenv("ZILLBILL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires disposable Postgres database")
	}
	s, err := NewPostgresStore(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	runCustomerBilling(t, s)
}
func runCustomerBilling(t *testing.T, s *Store) {
	t.Helper()
	cfg := OIDCConfig{AuthMode: "both", AllowHeaderAdmin: true, LoginRateLimit: -1, SignupRateLimit: -1}
	a := newAuthService(cfg, newOIDCVerifier(cfg))
	h := handlerWithAuth(s, cfg, a)
	now := time.Now().UTC()
	newOwner := func(label string) (*Workspace, string) {
		email := label + "-" + newID() + "@example.test"
		ws, _, err := s.Onboard(context.Background(), email, label, label+"-"+newID(), "starter", false, Onboarding{BranchName: "Main", TablesCount: 3, MenuItems: []MenuItem{{Name: "Tea", PricePaisa: 5000}}, StaffPIN: "8421"}, now)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		if _, err = a.createSession(rec, email, label, 0); err != nil {
			t.Fatal(err)
		}
		return ws, sessionCookieValue(t, rec)
	}
	one, cookie1 := newOwner("ownerone")
	two, cookie2 := newOwner("ownertwo")
	call := func(method, path, body, cookie string, want int) *httptest.ResponseRecorder {
		t.Helper()
		rec := ownAuthCall(t, h, method, path, body, cookie)
		if rec.Code != want {
			t.Fatalf("%s %s want %d got %d %s", method, path, want, rec.Code, rec.Body)
		}
		return rec
	}
	call("GET", "/api/v1/customer/invoices", "", "", 401)
	rec := call("GET", "/api/v1/customer/invoices?limit=1", "", ""+cookie1, 200)
	if !strings.Contains(rec.Body.String(), one.Invoice.ID) || strings.Contains(rec.Body.String(), two.Invoice.ID) {
		t.Fatal("invoice isolation failed")
	}
	statementPath := "/api/v1/customer/invoices/" + one.Invoice.ID + "/statement"
	call("GET", statementPath, "", "", 401)
	rec = call("GET", statementPath, "", cookie2, 404)
	missing := call("GET", "/api/v1/customer/invoices/missing/statement", "", cookie2, 404)
	if rec.Body.String() != missing.Body.String() {
		t.Fatal("foreign invoice and missing invoice must be indistinguishable")
	}
	rec = call("GET", statementPath, "", cookie1, 200)
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") ||
		rec.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") ||
		rec.Header().Get("X-Robots-Tag") != "noindex, nofollow" ||
		rec.Header().Get("Content-Disposition") != "inline" {
		t.Fatalf("invoice statement headers wrong: %v", rec.Header())
	}
	body := rec.Body.String()
	if !strings.Contains(body, one.Invoice.ID) || !strings.Contains(body, "Unpaid") ||
		!strings.Contains(body, statementAmount(one.Invoice.AmountPaisa)) ||
		strings.Contains(body, two.Invoice.ID) || strings.Contains(body, one.Account.ID) ||
		strings.Contains(body, cookie1) {
		t.Fatal("incorrect or overexposed invoice statement")
	}
	call("GET", "/api/v1/customer/invoices?limit=101", "", cookie1, 400)
	call("GET", "/api/v1/customer/invoices?status=invalid", "", cookie1, 400)
	rec = call("GET", "/api/v1/dashboard", "", cookie1, 200)
	if !strings.Contains(rec.Body.String(), `"staff_pin_set":true`) || strings.Contains(rec.Body.String(), "staff_pin_hash") || !strings.Contains(rec.Body.String(), "Tea") {
		t.Fatal("onboarding public fields wrong")
	}
	if _, err := s.MarkInvoicePaid(one.Invoice.ID, now); err != nil {
		t.Fatal(err)
	}
	rec = call("GET", statementPath, "", cookie1, 200)
	if !strings.Contains(rec.Body.String(), ">Paid<") ||
		!strings.Contains(rec.Body.String(), "Payment is recorded as confirmed") {
		t.Fatal("statement did not reflect the confirmed invoice record")
	}
	rec = call("GET", "/api/v1/customer/invoices?status=paid", "", cookie1, 200)
	if !strings.Contains(rec.Body.String(), one.Invoice.ID) || !strings.Contains(rec.Body.String(), `"status":"paid"`) {
		t.Fatal("paid history missing")
	}
	rec = call("GET", "/api/v1/customer/invoices?status=paid", "", cookie2, 200)
	if strings.Contains(rec.Body.String(), one.Invoice.ID) {
		t.Fatal("cross-account paid history")
	}
	call("POST", "/api/v1/customer/plan-change", `{"plan_id":"starter"}`, cookie1, 400)
	rec = call("POST", "/api/v1/customer/plan-change", `{"plan_id":"growth"}`, cookie1, 201)
	var result struct {
		Request PlanChangeRequest `json:"request"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Request.Status != "pending" {
		t.Fatal("invalid plan request")
	}
	p := result.Request
	rec = call("POST", "/api/v1/customer/plan-change", `{"plan_id":"growth"}`, cookie1, 200)
	if !strings.Contains(rec.Body.String(), p.ID) {
		t.Fatal("duplicate request")
	}
	call("POST", "/api/v1/customer/plan-change", `{"plan_id":"pro"}`, cookie1, 409)
	rec = call("GET", "/api/v1/customer/plan-change", "", cookie2, 200)
	if strings.Contains(rec.Body.String(), p.ID) {
		t.Fatal("cross-account plan history")
	}
	call("POST", "/api/v1/customer/plan-change/"+p.ID+"/withdraw", `{}`, cookie2, 404)
	call("GET", "/api/v1/admin/plan-changes", "", cookie2, 403)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/plan-changes", nil)
	req.Header.Set("X-Admin-Email", MasterAdminEmail)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), p.ID) {
		t.Fatal("admin queue unavailable")
	}
	call("POST", "/api/v1/customer/plan-change/"+p.ID+"/withdraw", `{}`, cookie1, 200)
	call("POST", "/api/v1/customer/plan-change/"+p.ID+"/withdraw", `{}`, cookie1, 404)
	if ws, err := s.WorkspaceByEmail(context.Background(), one.Account.Email); err != nil || ws == nil || ws.Subscription == nil || ws.Subscription.PlanID != "starter" {
		t.Fatalf("request changed actual subscription: workspace=%+v err=%v", ws, err)
}
}
