package engine

import (
	"context"
	"net/http"
	"time"
)

func (s *Store) listAdminDemoPage(ctx context.Context, p adminDemoParams) ([]DemoRequest, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if s.pg != nil {
		rows, err := s.pg.Query(ctx, `SELECT id,full_name,business_email,phone,restaurant_name,business_type,
			locations,country,message,status,created_at FROM demo_requests
			WHERE ($1='' OR status=$1) AND ($2='' OR
				strpos(lower(full_name),lower($2))>0 OR
				strpos(lower(business_email),lower($2))>0 OR
				strpos(lower(restaurant_name),lower($2))>0 OR
				strpos(lower(country),lower($2))>0)
			ORDER BY created_at DESC,id COLLATE "C" DESC LIMIT $3 OFFSET $4`,
			p.Status, p.Search, p.Limit+1, p.Offset)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		items := []DemoRequest{}
		for rows.Next() {
			var d DemoRequest
			if err := rows.Scan(&d.ID, &d.FullName, &d.BusinessEmail, &d.Phone, &d.RestaurantName,
				&d.BusinessType, &d.Locations, &d.Country, &d.Message, &d.Status, &d.CreatedAt); err != nil {
				return nil, false, err
			}
			items = append(items, d)
		}
		if err := rows.Err(); err != nil {
			return nil, false, err
		}
		more := len(items) > p.Limit
		if more {
			items = items[:p.Limit]
		}
		return items, more, nil
	}
	items, err := s.copyAdminDemoMatches(ctx, p)
	if err != nil {
		return nil, false, err
	}
	page, more := sliceAdminDemoPage(items, p)
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return page, more, nil
}

func (s *Store) copyAdminDemoMatches(ctx context.Context, p adminDemoParams) ([]DemoRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := []DemoRequest{}
	for _, d := range s.DemoRequests {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if d == nil {
			return nil, errDemoPageData
		}
		if demoMatchesPage(*d, p) {
			items = append(items, *d)
		}
	}
	return items, ctx.Err()
}

func (s *Store) handleAdminDemoPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, err := parseAdminDemoParams(r.URL.Query())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid demo request filter or pagination"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	items, more, err := s.listAdminDemoPage(ctx, p)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Demo requests unavailable; retry the refresh"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"demo_requests": items, "count": len(items), "offset": p.Offset, "has_more": more,
	})
}
