package engine

import (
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
	// Signup over HTTP with a chosen plan carries that plan's amount.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/signup", strings.NewReader(
		`{"email":"pro@example.com","password":"password123","restaurant_name":"Pro Diner","plan":"pro","sendqon_addon":true}`))
	h.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("signup %d %s", rec.Code, rec.Body.String())
	}
	var signup struct {
		Subscription Subscription `json:"subscription"`
		Invoice      Invoice      `json:"invoice"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &signup); err != nil {
		t.Fatal(err)
	}
	if signup.Subscription.PlanID != "pro" || signup.Invoice.AmountPaisa != 2400000 {
		t.Fatalf("signup plan wrong: %+v invoice %+v", signup.Subscription, signup.Invoice)
	}
}
