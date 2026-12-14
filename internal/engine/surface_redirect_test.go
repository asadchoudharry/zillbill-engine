package engine

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Owner ruling 2026-12-14: no new restaurant system in Zill Bill,
// and the customer always stays on zillbill.com. Role links point at
// the tenant subdomain; surface paths redirect same-host to the
// existing system's routes served there by Caddy.
func TestSurfaceLinksStayOnTenantDomain(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	ob := Onboarding{BranchName: "Main Branch", TablesCount: 12,
		MenuItems: []MenuItem{{Name: "Demo Karahi", PricePaisa: 145000}}, StaffPIN: "2468"}
	if _, _, _, _, err := s.SignupPlan("owner@example.com", "password123", "Demo Diner", "growth", false, ob, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	h := handlerWithAuth(s, OIDCConfig{}, newAuthService(OIDCConfig{}, nil))
	want := map[string]string{
		"/pos":     "/pos/",
		"/kitchen": "/kds/",
		"/waiter":  "/kds/",
		"/pay":     "/pos/",
		"/owner":   "/admin/",
	}
	for path, loc := range want {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = "demo-diner.zillbill.com"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != loc {
			t.Fatalf("%s: got %d %q want 302 %q", path, rec.Code, rec.Header().Get("Location"), loc)
		}
	}
}

func TestDashboardSurfaceURLsOnTenantDomain(t *testing.T) {
	for _, sf := range Surfaces {
		u := sf.URL("demo-diner")
		want := "https://demo-diner.zillbill.com" + sf.Path
		if u != want {
			t.Fatalf("%s: got %q want %q", sf.ID, u, want)
		}
	}
}
