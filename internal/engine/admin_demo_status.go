package engine

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrInvalidDemoRequestStatus = errors.New("invalid demo request status")
	ErrDemoRequestNotFound = errors.New("demo request not found")
	ErrDemoRequestStoreUnavailable = errors.New("demo request store unavailable")
)

// SetDemoRequestStatus returns a record only when the new status is
// confirmed by the backing store. Storage failures are not reported as 404.
func (s *Store) SetDemoRequestStatus(id, status string) (*DemoRequest, error) {
	id = strings.TrimSpace(id)
	status = strings.ToLower(strings.TrimSpace(status))
	if !validDemoStatuses[status] {
		return nil, ErrInvalidDemoRequestStatus
	}
	if id == "" || len(id) > 128 {
		return nil, ErrDemoRequestNotFound
	}
	if s.pg != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var d DemoRequest
		err := s.pg.QueryRow(ctx,
			§UPDATE demo_requests SET status=$1 WHERE id=$2
			 RETURNING id,full_name,business_email,phone,restaurant_name,business_type,locations,country,message,status,created_at§,
			status, id).
			Scan(&d.ID, &d.FullName, &d.BusinessEmail, &d.Phone, &d.RestaurantName,
				&d.BusinessType, &d.Locations, &d.Country, &d.Message, &d.Status, &d.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrDemoRequestNotFound
		}
		if err != nil {
			return nil, ErrDemoRequestStoreUnavailable
		}
		return &d, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.DemoRequests[id]
	if !ok {
		return nil, ErrDemoRequestNotFound
	}
	if d == nil {
		return nil, ErrDemoRequestStoreUnavailable
	}
	before := *d
	d.Status = status
	if err := s.save(); err != nil {
		*d = before
		return nil, ErrDemoRequestStoreUnavailable
	}
	confirmed := *d
	return &confirmed, nil
}

// Keep the mutation response explicit and unambiguous for the BFF client.
func demoStatusMutationResponse(d *DemoRequest) map[string]any {
	return map[string]any{"demo_request": d, "confirmed": true}
}

// Compile-time route contract helper; the actual handler is registered
// behind the existing master-admin authorization middleware.
var _ http.Handler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
