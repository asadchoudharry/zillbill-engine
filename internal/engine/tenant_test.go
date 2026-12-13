package engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTenantSlugFromHost(t *testing.T) {
	cases := map[string]string{
		"salagon.zillbill.com":     "salagon",
		"salagon.zillbill.com:443": "salagon",
		"SALAGON.ZILLBILL.COM":     "salagon",
		"app.zillbill.com":         "",
		"api.zillbill.com":         "",
		"www.zillbill.com":         "",
		"zillbill.com":             "",
		"a.b.zillbill.com":         "",
		"salagon.example.com":      "",
		"127.0.0.1:18100":          "",
		"login.rektrs.com":         "",
	}
	for host, want := range cases {
		if got := TenantSlugFromHost(host); got != want {
			t.Errorf("TenantSlugFromHost(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestTenantResolveAndTLSAsk(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := s.Signup("owner@example.com", "password123", "Salagon Restaurant", false, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	h := Handler(s)

	get := func(path, host, remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = host
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Resolve by host and by query.
	for _, rec := range []*httptest.ResponseRecorder{
		get("/api/v1/tenant/resolve", "salagon-restaurant.zillbill.com", "203.0.113.9:1234"),
		get("/api/v1/tenant/resolve?slug=salagon-restaurant", "api.zillbill.com", "203.0.113.9:1234"),
	} {
		if rec.Code != 200 {
			t.Fatalf("resolve = %d %s", rec.Code, rec.Body)
		}
		var body struct {
			Tenant map[string]any `json:"tenant"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Tenant["slug"] != "salagon-restaurant" {
			t.Fatalf("slug = %v", body.Tenant["slug"])
		}
		if _, leaked := body.Tenant["account_id"]; leaked {
			t.Fatal("account_id leaked in public tenant view")
		}
	}
	// Unknown + reserved slugs 404.
	if rec := get("/api/v1/tenant/resolve?slug=nope", "api.zillbill.com", "203.0.113.9:1"); rec.Code != 404 {
		t.Fatalf("unknown resolve = %d", rec.Code)
	}
	if rec := get("/api/v1/tenant/resolve?slug=app", "api.zillbill.com", "203.0.113.9:1"); rec.Code != 404 {
		t.Fatalf("reserved resolve = %d", rec.Code)
	}
	// Tenant host root identifies tenant; unknown tenant host 404.
	if rec := get("/", "salagon-restaurant.zillbill.com", "203.0.113.9:1"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "salagon-restaurant") {
		t.Fatalf("tenant root = %d %s", rec.Code, rec.Body)
	}
	if rec := get("/", "ghost.zillbill.com", "203.0.113.9:1"); rec.Code != 404 {
		t.Fatalf("ghost root = %d", rec.Code)
	}
	// TLS ask: loopback + real tenant only.
	if rec := get("/internal/tls-ask?domain=salagon-restaurant.zillbill.com", "127.0.0.1", "127.0.0.1:9999"); rec.Code != 200 {
		t.Fatalf("tls-ask real = %d", rec.Code)
	}
	if rec := get("/internal/tls-ask?domain=ghost.zillbill.com", "127.0.0.1", "127.0.0.1:9999"); rec.Code != 403 {
		t.Fatalf("tls-ask ghost = %d", rec.Code)
	}
	if rec := get("/internal/tls-ask?domain=app.zillbill.com", "127.0.0.1", "127.0.0.1:9999"); rec.Code != 403 {
		t.Fatalf("tls-ask reserved = %d", rec.Code)
	}
	if rec := get("/internal/tls-ask?domain=salagon-restaurant.zillbill.com", "api.zillbill.com", "203.0.113.9:1"); rec.Code != 403 {
		t.Fatalf("tls-ask public caller = %d", rec.Code)
	}
	// Reserved restaurant name never claims the platform slug.
	_, _, ten, _, err := s.Signup("api@example.com", "password123", "API", false, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if ten.Slug == "api" || !strings.HasPrefix(ten.Slug, "api-") {
		t.Fatalf("reserved slug assigned: %q", ten.Slug)
	}
	// CORS preflight from website origin; foreign origin gets no header.
	req := httptest.NewRequest("OPTIONS", "/api/v1/packages", nil)
	req.Header.Set("Origin", "https://zillbill.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "https://zillbill.com" {
		t.Fatalf("cors preflight = %d %q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}
	req = httptest.NewRequest("GET", "/api/v1/packages", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("foreign origin allowed")
	}
}
