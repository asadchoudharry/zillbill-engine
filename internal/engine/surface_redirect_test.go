package engine

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Owner ruling 2026-12-14: no new restaurant system in Zill Bill.
// Role links open the existing restaurant management system
// (pos.rektrs.com) directly; tenant surface paths redirect there.
func TestSurfaceLinksOpenExistingRestaurantSystem(t *testing.T) {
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
		"/pos":     "https://pos.rektrs.com/pos/?tenant=demo-diner",
		"/kitchen": "https://pos.rektrs.com/kds/?tenant=demo-diner",
		"/waiter":  "https://pos.rektrs.com/kds/?tenant=demo-diner",
		"/pay":     "https://pos.rektrs.com/pos/?tenant=demo-diner",
		"/owner":   "https://pos.rektrs.com/admin/?tenant=demo-diner",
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
