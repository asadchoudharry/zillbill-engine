package engine

import (
	"bytes"
	"context"
	"net/http/httptest"
	"testing"
)

func TestLeadWebhook(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	h := HandlerWithConfig(s, OIDCConfig{LeadWebhookToken: "test-token-123", DemoRateLimit: -1})
	body := `{"referenceId":"ZB-TEST","inquiryType":"demo","fullName":"Test Owner","workEmail":"owner@example.com","businessName":"Test Diner","cityCountry":"Lahore, Pakistan","businessType":"restaurant","branchCount":"2","selectedPlan":"Growth","selectedModules":["POS"],"message":"hello","sourcePath":"/book-demo"}`

	// No token -> 401, nothing stored.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/lead-webhook", bytes.NewBufferString(body)))
	if rec.Code != 401 || testDemoRequestTotal(t, s) != 0 {
		t.Fatalf("no token: code=%d count=%d", rec.Code, testDemoRequestTotal(t, s))
	}
	// Wrong token -> 401.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/lead-webhook", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer wrong")
	h.ServeHTTP(rec, req)
	if rec.Code != 401 || testDemoRequestTotal(t, s) != 0 {
		t.Fatalf("wrong token: code=%d count=%d", rec.Code, testDemoRequestTotal(t, s))
	}
	// Correct token -> 201 and the lead is really stored, mapped.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/lead-webhook", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer test-token-123")
	h.ServeHTTP(rec, req)
	if rec.Code != 201 || testDemoRequestTotal(t, s) != 1 {
		t.Fatalf("good token: code=%d count=%d body=%s", rec.Code, testDemoRequestTotal(t, s), rec.Body.String())
	}
	leads, more, err := s.listAdminDemoPage(context.Background(), adminDemoParams{Limit: 1})
	if err != nil || more || len(leads) != 1 {
		t.Fatalf("mapped lead lookup: count=%d more=%v err=%v", len(leads), more, err)
	}
	lead := leads[0]
	if lead.RestaurantName != "Test Diner" || lead.Locations != 2 || lead.Phone != "not provided" {
		t.Fatalf("mapped lead wrong: %+v", lead)
	}
	// Token unset -> endpoint disabled.
	h2 := HandlerWithConfig(s, OIDCConfig{DemoRateLimit: -1})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/lead-webhook", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer test-token-123")
	h2.ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("unset token: code=%d", rec.Code)
	}
}
