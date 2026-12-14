package engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Owner bug 2026-12-14: dashboard role links bounced straight back
// because a surface page only offered "Open dashboard". Now an owner
// session or staff PIN opens the surface workspace itself.
func TestSurfaceWorkspaceAndPIN(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	ob := Onboarding{BranchName: "Main Branch", TablesCount: 12,
		MenuItems: []MenuItem{{Name: "Demo Karahi", PricePaisa: 145000}}, StaffPIN: "2468"}
	if _, _, _, _, err := s.SignupPlan("owner@example.com", "password123", "Demo Diner", "growth", false, ob, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	auth := newAuthService(OIDCConfig{}, nil)
	auth.sessions["owner-sess"] = &session{Email: "owner@example.com", ExpiresAt: time.Now().Add(time.Hour)}
	h := handlerWithAuth(s, OIDCConfig{}, auth)

	get := func(path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = "demo-diner.zillbill.com"
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	// No session: PIN form + owner sign-in with return to this surface,
	// never a lone "Open dashboard" bounce.
	rec := get("/pos")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Staff PIN") ||
		!strings.Contains(rec.Body.String(), "login=1&return=https://demo-diner.zillbill.com/pos") {
		t.Fatalf("unauth surface = %d %s", rec.Code, rec.Body)
	}
	// Owner session: every surface opens its workspace.
	for _, path := range []string{"/pos", "/kitchen", "/waiter", "/pay", "/owner"} {
		rec = get(path, &http.Cookie{Name: sessionCookieName, Value: "owner-sess"})
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "workspace") ||
			!strings.Contains(rec.Body.String(), "Demo Diner") {
			t.Fatalf("owner surface %s = %d %s", path, rec.Code, rec.Body)
		}
	}
	// Wrong PIN rejected; right PIN sets staff cookie scoped to domain.
	post := func(pin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/v1/tenant/pin", strings.NewReader(`{"pin":"`+pin+`"}`))
		req.Host = "demo-diner.zillbill.com"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec = post("0000"); rec.Code != 401 {
		t.Fatalf("wrong pin = %d %s", rec.Code, rec.Body)
	}
	rec = post("2468")
	if rec.Code != 200 {
		t.Fatalf("right pin = %d %s", rec.Code, rec.Body)
	}
	var staff *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == staffCookieName {
			staff = c
		}
	}
	if staff == nil || staff.Domain != "zillbill.com" || !staff.HttpOnly || !staff.Secure {
		t.Fatalf("staff cookie = %+v", staff)
	}
	rec = get("/kitchen", staff)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "workspace") {
		t.Fatalf("staff kitchen = %d %s", rec.Code, rec.Body)
	}
}
