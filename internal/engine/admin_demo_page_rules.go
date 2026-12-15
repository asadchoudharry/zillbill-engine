package engine

import (
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

var errInvalidDemoPage = errors.New("invalid demo request page")
var errDemoPageData = errors.New("invalid demo request data")

type adminDemoParams struct {
	Limit, Offset  int
	Status, Search string
}

func parseAdminDemoParams(q url.Values) (adminDemoParams, error) {
	p := adminDemoParams{Limit: 100, Status: q.Get("status"), Search: strings.TrimSpace(q.Get("q"))}
	for _, key := range []string{"limit", "offset", "status", "q"} {
		if len(q[key]) > 1 {
			return adminDemoParams{}, errInvalidDemoPage
		}
	}
	if q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > 500 {
			return adminDemoParams{}, errInvalidDemoPage
		}
		p.Limit = n
	}
	if q.Has("offset") {
		n, err := strconv.Atoi(q.Get("offset"))
		if err != nil || n < 0 || n > 1000000 {
			return adminDemoParams{}, errInvalidDemoPage
		}
		p.Offset = n
	}
	switch p.Status {
	case "", "new", "contacted", "closed":
	default:
		return adminDemoParams{}, errInvalidDemoPage
	}
	if len(p.Search) > 256 || !utf8.ValidString(p.Search) || strings.ContainsRune(p.Search, 0) {
		return adminDemoParams{}, errInvalidDemoPage
	}
	return p, nil
}

func demoMatchesPage(d DemoRequest, p adminDemoParams) bool {
	if p.Status != "" && d.Status != p.Status {
		return false
	}
	if p.Search == "" {
		return true
	}
	q := strings.ToLower(p.Search)
	for _, value := range []string{d.FullName, d.BusinessEmail, d.RestaurantName, d.Country} {
		if strings.Contains(strings.ToLower(value), q) {
			return true
		}
	}
	return false
}

// Input records are value copies made under the JSON store mutex.
func sliceAdminDemoPage(items []DemoRequest, p adminDemoParams) ([]DemoRequest, bool) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].ID > items[j].ID
		}
		return items[i].CreatedAt.After(items[j].CreatedAt)
	})
	if p.Offset >= len(items) {
		return []DemoRequest{}, false
	}
	items = items[p.Offset:]
	more := len(items) > p.Limit
	if more {
		items = items[:p.Limit]
	}
	return items, more
}
