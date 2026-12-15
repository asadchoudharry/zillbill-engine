package engine

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestAdminDemoPageParams(t *testing.T) {
	p, err := parseAdminDemoParams(url.Values{})
	if err != nil || p != (adminDemoParams{Limit: 100}) {
		t.Fatalf("legacy default: %+v %v", p, err)
	}
	p, err = parseAdminDemoParams(url.Values{"limit": {"25"}, "offset": {"500"}, "status": {"new"}, "q": {" Cafe %_ "}})
	if err != nil || p != (adminDemoParams{Limit: 25, Offset: 500, Status: "new", Search: "Cafe %_"}) {
		t.Fatalf("params: %+v %v", p, err)
	}
	for _, q := range []url.Values{
		{"limit": {"0"}}, {"limit": {"501"}}, {"limit": {"x"}}, {"offset": {"-1"}},
		{"offset": {"1000001"}}, {"status": {"invalid"}}, {"limit": {"1", "2"}},
		{"q": {strings.Repeat("a", 257)}}, {"q": {"a\x00b"}},
	} {
		if _, err := parseAdminDemoParams(q); err == nil {
			t.Fatalf("invalid query accepted: %v", q)
		}
	}
}

func TestAdminDemoPageOrderingAndSearch(t *testing.T) {
	at := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	items := []DemoRequest{}
	for i := 0; i < 725; i++ {
		items = append(items, DemoRequest{ID: fmt.Sprintf("%04d", i), FullName: "Lead",
			RestaurantName: "Cafe %_", Status: "new", CreatedAt: at})
	}
	p := adminDemoParams{Limit: 25, Offset: 700, Status: "new", Search: "CAFE %_"}
	for _, d := range items {
		if !demoMatchesPage(d, p) {
			t.Fatal("literal, case-insensitive match failed")
		}
	}
	if demoMatchesPage(DemoRequest{RestaurantName: "Cafe xx", Status: "new"}, p) ||
		demoMatchesPage(DemoRequest{RestaurantName: "Cafe %_", Status: "closed"}, p) {
		t.Fatal("wildcard or status incorrectly matched")
	}
	page, more := sliceAdminDemoPage(items, p)
	if more || len(page) != 25 || page[0].ID != "0024" || page[24].ID != "0000" {
		t.Fatalf("last page wrong: %d %v", len(page), more)
	}
	p.Offset = 0
	page, more = sliceAdminDemoPage(items, p)
	if !more || len(page) != 25 || page[0].ID != "0724" {
		t.Fatal("first page wrong")
	}
	p.Offset = 725
	page, more = sliceAdminDemoPage(items, p)
	if page == nil || len(page) != 0 || more {
		t.Fatal("empty page wrong")
	}
}
