package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

type demoPageResponseTest struct {
	Items   []DemoRequest `json:"demo_requests"`
	Count   int           `json:"count"`
	Offset  int           `json:"offset"`
	HasMore bool          `json:"has_more"`
}

func TestAdminDemoPaginationJSON(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 725; i++ {
		id := fmt.Sprintf("%04d", i)
		s.DemoRequests[id] = &DemoRequest{ID: id, RestaurantName: "Cafe %_", Status: "new", CreatedAt: at}
	}
	s.DemoRequests["other"] = &DemoRequest{ID: "other", RestaurantName: "Cafe other", Status: "closed", CreatedAt: at}
	checkAdminDemoPages(t, s)
	// Value copies must not permit a caller to mutate a stored lead.
	page, _, err := s.listAdminDemoPage(context.Background(), adminDemoParams{Limit: 1, Status: "new"})
	if err != nil || len(page) != 1 {
		t.Fatalf("copy: %v %v", page, err)
	}
	page[0].Status = "closed"
	if s.DemoRequests[page[0].ID].Status != "new" {
		t.Fatal("read changed stored record")
	}
	s.DemoRequests["nil"] = nil
	rec := adminReq(Handler(s), "GET", "/api/v1/admin/demo-requests", "", MasterAdminEmail)
	if rec.Code != 503 || strings.Contains(rec.Body.String(), "demo_requests") {
		t.Fatalf("invalid data returned list: %d %s", rec.Code, rec.Body.String())
	}
}

func checkAdminDemoPages(t *testing.T, s *Store) {
	t.Helper()
	h := Handler(s)
	path := "/api/v1/admin/demo-requests"
	if rec := adminReq(h, "GET", path, "", "ordinary@example.test"); rec.Code != 403 {
		t.Fatalf("authorization: %d", rec.Code)
	}
	for _, suffix := range []string{"?limit=0", "?limit=501", "?offset=-1", "?status=invalid", "?limit=1&limit=2"} {
		if rec := adminReq(h, "GET", path+suffix, "", MasterAdminEmail); rec.Code != 400 {
			t.Fatalf("invalid query %s: %d", suffix, rec.Code)
		}
	}
	rec := adminReq(h, "GET", path+"?limit=25&offset=700&status=new&q=CAFE+%25_", "", MasterAdminEmail)
	var page demoPageResponseTest
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" ||
		json.Unmarshal(rec.Body.Bytes(), &page) != nil || page.Offset != 700 || page.Count != 25 ||
		len(page.Items) != 25 || page.HasMore || page.Items[0].ID != "0024" {
		t.Fatalf("last page: %d %s", rec.Code, rec.Body.String())
	}
	rec = adminReq(h, "GET", path+"?status=new", "", MasterAdminEmail)
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &page) != nil || page.Count != 100 || !page.HasMore || page.Items[0].ID != "0724" {
		t.Fatalf("legacy default: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminDemoPaginationPostgres(t *testing.T) {
	s, _ := billingTestStores(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	if _, err := s.pg.Exec(ctx, `INSERT INTO demo_requests(id,full_name,business_email,phone,restaurant_name,locations,status,created_at)
		SELECT lpad(n::text,4,'0'),'Lead','lead@example.test','test','Cafe %_',1,'new',$1::timestamptz
		FROM generate_series(0,724) n`, at); err != nil {
		t.Fatal(err)
	}
	checkAdminDemoPages(t, s)
	if _, err := s.pg.Exec(ctx, "ALTER TABLE demo_requests RENAME TO demo_requests_unavailable"); err != nil {
		t.Fatal(err)
	}
	rec := adminReq(Handler(s), "GET", "/api/v1/admin/demo-requests", "", MasterAdminEmail)
	if rec.Code != 503 || strings.Contains(rec.Body.String(), "demo_requests_unavailable") || strings.Contains(rec.Body.String(), "demo_requests\"") {
		t.Fatalf("query error not surfaced: %d %s", rec.Code, rec.Body.String())
	}
}

// Cancellation must not become an empty successful page
// (from chatgpt/demo-request-list-retirement-20261215-1646).
func TestAdminDemoPageHonorsCanceledContext(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s.DemoRequests["lead"] = &DemoRequest{
		ID: "lead", RestaurantName: "Cafe", Status: "new",
		CreatedAt: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := s.listAdminDemoPage(ctx, adminDemoParams{Limit: 10}); err != context.Canceled {
		t.Fatalf("canceled list error = %v, want context.Canceled", err)
	}
}
