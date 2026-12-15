package engine

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Three published plans (owner order 2026-12-14): the chosen plan must be
// what the subscription and first invoice carry. Sendqon opt-in never
// changes the amount — its pricing lives on Sendqon's own website.
func TestPlansSignupAmounts(t *testing.T) {
	cases := []struct {
		plan    string
		sendqon bool
		want    int64
	}{
		{"starter", false, 600000},
		{"starter", true, 600000},
		{"growth", false, 1200000},
		{"growth", true, 1200000},
		{"pro", false, 2400000},
		{"pro", true, 2400000},
		{"", false, 1200000}, // default = Growth, older clients keep working
	}
	for _, c := range cases {
		s, _ := NewStore("")
		_, sub, _, inv, err := s.SignupPlan("o@example.com", "password123", "Plan Diner", c.plan, c.sendqon, Onboarding{}, time.Now().UTC())
		if err != nil {
			t.Fatalf("plan %q: %v", c.plan, err)
		}
		if sub.MonthlyPaisa != c.want || inv.AmountPaisa != c.want {
			t.Fatalf("plan %q sendqon=%v: sub=%d inv=%d want %d", c.plan, c.sendqon, sub.MonthlyPaisa, inv.AmountPaisa, c.want)
		}
		wantID := c.plan
		if wantID == "" {
			wantID = DefaultPlanID
		}
		if sub.PlanID != wantID {
			t.Fatalf("plan %q: PlanID=%q want %q", c.plan, sub.PlanID, wantID)
		}
	}
	s, _ := NewStore("")
	if _, _, _, _, err := s.SignupPlan("o@example.com", "password123", "X", "enterprise-xl", false, Onboarding{}, time.Now().UTC()); err == nil {
		t.Fatal("unknown plan must be rejected, not silently defaulted")
	}
}

func TestPackagesAPIListsThreePlans(t *testing.T) {
	st, _ := NewStore("")
	h := Handler(st)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/packages", nil))
	if rec.Code != 200 {
		t.Fatalf("packages %d", rec.Code)
	}
	var body struct {
		Plans []Plan `json:"plans"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Plans) != 3 {
		t.Fatalf("plans=%d want 3", len(body.Plans))
	}
	want := map[string]int64{"starter": 600000, "growth": 1200000, "pro": 2400000}
	for _, p := range body.Plans {
		if want[p.ID] != p.MonthlyPaisa {
			t.Fatalf("plan %s=%d want %d", p.ID, p.MonthlyPaisa, want[p.ID])
		}
	}
	// Public password signup is gone; onboarding without a session is 401.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/signup", strings.NewReader(
		`{"email":"pro@example.com","password":"password123","restaurant_name":"Pro Diner","plan":"pro"}`)))
	if rec.Code != 410 {
		t.Fatalf("signup want 410 got %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/onboarding", strings.NewReader(
		`{"restaurant_name":"Pro Diner","plan":"pro"}`)))
	if rec.Code != 401 {
		t.Fatalf("onboarding without session want 401 got %d", rec.Code)
	}
	// Tenant launcher + surface entry pages on the tenant host.
	st2, _ := NewStore("")
	ws, _, err := st2.Onboard(context.Background(), "chef@example.com", "Chef", "Launcher Diner", "growth", false, Onboarding{}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	h2 := Handler(st2)
	// Launcher on tenant root; role paths redirect same-host to the
	// existing system's routes (owner ruling 2026-12-14: customer
	// always stays on zillbill.com).
	req2 := httptest.NewRequest("GET", "/", nil)
	req2.Host = ws.Tenant.Slug + ".zillbill.com"
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req2)
	if rec2.Code != 200 || !strings.Contains(rec2.Body.String(), "Launcher Diner") || strings.Contains(rec2.Body.String(), "pos.rektrs.com") {
		t.Fatalf("tenant launcher: %d", rec2.Code)
	}
	for _, path := range []string{"/pos", "/kitchen", "/waiter", "/pay", "/owner"} {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = ws.Tenant.Slug + ".zillbill.com"
		rec := httptest.NewRecorder()
		h2.ServeHTTP(rec, req)
		if rec.Code != 302 || strings.Contains(rec.Header().Get("Location"), "rektrs.com") || !strings.HasPrefix(rec.Header().Get("Location"), "/") {
			t.Fatalf("tenant %s: %d %q", path, rec.Code, rec.Header().Get("Location"))
		}
	}
	req3 := httptest.NewRequest("GET", "/", nil)
	req3.Host = "ghost-diner.zillbill.com"
	rec3 := httptest.NewRecorder()
	h2.ServeHTTP(rec3, req3)
	if rec3.Code != 404 {
		t.Fatalf("ghost tenant want 404 got %d", rec3.Code)
	}
}
