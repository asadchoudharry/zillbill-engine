package engine

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// Book-a-Demo cycle on the JSON dev store: valid lead -> 201 {id,status:new}
// and actually stored (survives reload); bad input -> 400, nothing stored.
func TestDemoRequestCycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	s, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	h := HandlerWithConfig(s, OIDCConfig{AllowHeaderAdmin: true, SignupRateLimit: -1, DemoRateLimit: -1, LoginRateLimit: -1})
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/demo-requests", bytes.NewBufferString(body)))
		return rec
	}

	valid := `{"full_name":"Test Owner","business_email":"Owner@TestDiner.example.com","phone":"+92 300 0000000","restaurant_name":"Test Diner","business_type":"Restaurant","locations":2,"country":"Pakistan","message":"Need a demo"}`
	rec := post(valid)
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid demo request %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ID == "" || out.Status != "new" {
		t.Fatalf("bad 201 body %s err=%v", rec.Body.String(), err)
	}
	stored, ok := s.DemoRequests[out.ID]
	if !ok || stored.BusinessEmail != "owner@testdiner.example.com" || stored.Locations != 2 || stored.Status != "new" {
		t.Fatalf("demo request not stored correctly: %+v", stored)
	}

	// Optional message/business_type/country may be omitted.
	rec = post(`{"full_name":"Second","business_email":"two@example.com","phone":"0300","restaurant_name":"Cafe Two","locations":1}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("minimal valid demo request %d %s", rec.Code, rec.Body.String())
	}

	invalid := []string{
		`{"business_email":"a@b.com","phone":"1","restaurant_name":"R","locations":1}`,                      // no full_name
		`{"full_name":"A","business_email":"not-an-email","phone":"1","restaurant_name":"R","locations":1}`, // bad email
		`{"full_name":"A","business_email":"a@b","phone":"1","restaurant_name":"R","locations":1}`,          // email without domain dot
		`{"full_name":"A","business_email":"a@b.com","restaurant_name":"R","locations":1}`,                  // no phone
		`{"full_name":"A","business_email":"a@b.com","phone":"1","locations":1}`,                            // no restaurant_name
		`{"full_name":"A","business_email":"a@b.com","phone":"1","restaurant_name":"R","locations":0}`,      // locations < 1
		`{"full_name":"  ","business_email":"a@b.com","phone":"1","restaurant_name":"R","locations":1}`,     // blank name
		`{"full_name":"A","business_email":"a@b.com","phone":"1","restaurant_name":"R","locations":"two"}`,  // locations not int
		`not json`,
	}
	for _, body := range invalid {
		if rec := post(body); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid demo request accepted: %d %s body=%s", rec.Code, rec.Body.String(), body)
		}
	}
	if got := testDemoRequestTotal(t, s); got != 2 {
		t.Fatalf("demo request count %d, want 2 (invalid must not store)", got)
	}

	// JSON store persistence: reload from disk keeps the leads.
	s2, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if testDemoRequestTotal(t, s2) != 2 {
		t.Fatalf("demo requests lost on reload: %d", testDemoRequestTotal(t, s2))
	}
	if _, ok := s2.DemoRequests[out.ID]; !ok {
		t.Fatal("demo request id missing after reload")
	}

	// Admin overview carries the demo_requests count.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/admin/overview", nil)
	req.Header.Set("X-Admin-Email", MasterAdminEmail)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("admin overview %d", rec.Code)
	}
	var overview struct {
		DemoRequests int `json:"demo_requests"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil || overview.DemoRequests != 2 {
		t.Fatalf("admin overview demo_requests wrong: %s", rec.Body.String())
	}
}
