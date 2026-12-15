package engine

// Super admin panel backend (owner order 2026-12-14): the panel at
// app.zillbill.com/admin reads/writes through these endpoints only.
// Every route sits behind the master-admin check in http.go, which now
// accepts the BFF session cookie (master_admin session) as well as a
// Keycloak Bearer JWT. Actions mutate the real store; nothing here
// reports success without the write landing.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// AdminTenantView joins account + tenant + subscription + latest invoice
// into the one row the panel lists.
type AdminTenantView struct {
	Restaurant       string     `json:"restaurant_name"`
	Slug             string     `json:"slug"`
	Subdomain        string     `json:"subdomain"`
	OwnerEmail       string     `json:"owner_email"`
	OwnerName        string     `json:"owner_name,omitempty"`
	Branch           string     `json:"branch_name"`
	TablesCount      int        `json:"tables_count"`
	MenuCount        int        `json:"menu_count"`
	MenuItems        []MenuItem `json:"menu_items,omitempty"`
	StaffPINSet      bool       `json:"staff_pin_set"`
	TenantStatus     string     `json:"tenant_status"`
	PlanID           string     `json:"plan_id"`
	PlanName         string     `json:"plan_name"`
	MonthlyPaisa     int64      `json:"monthly_paisa"`
	SubStatus        string     `json:"subscription_status"`
	TrialEndsAt      time.Time  `json:"trial_ends_at"`
	CurrentPeriodEnd time.Time  `json:"current_period_end"`
	LatestInvoiceID  string     `json:"latest_invoice_id,omitempty"`
	InvoiceStatus    string     `json:"invoice_status,omitempty"`
	InvoicePaisa     int64      `json:"invoice_amount_paisa,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
}

var ErrTenantNotFound = errors.New("tenant not found")

// SetTenantSuspended suspends or reactivates a tenant. Reactivating an
// expired subscription restarts it as active for one month from now
// (admin discretion, e.g. payment received offline without an invoice
// mark-paid); trial/active subscriptions keep their period.
func (s *Store) SetTenantSuspended(slug string, suspend bool, now time.Time) error {
	if s.pg != nil {
		return s.setTenantSuspendedPG(slug, suspend, now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ten := range s.Tenants {
		if ten.Slug != slug {
			continue
		}
		if suspend {
			ten.Status = "suspended"
		} else {
			ten.Status = "provisioned"
			for _, sub := range s.Subs {
				if sub.AccountID == ten.AccountID && sub.Status == "expired" {
					sub.Status = "active"
					sub.CurrentPeriodEnd = now.AddDate(0, 1, 0)
				}
			}
		}
		return s.save()
	}
	return ErrTenantNotFound
}

// ExtendTrial adds days to a tenant's trial/period from the later of now
// and the current period end, puts the subscription back on trial and
// unsuspends the tenant.
func (s *Store) ExtendTrial(slug string, days int, now time.Time) error {
	if days < 1 || days > 365 {
		return errors.New("days must be between 1 and 365")
	}
	if s.pg != nil {
		return s.extendTrialPG(slug, days, now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ten := range s.Tenants {
		if ten.Slug != slug {
			continue
		}
		ten.Status = "provisioned"
		for _, sub := range s.Subs {
			if sub.AccountID == ten.AccountID {
				base := now
				if sub.CurrentPeriodEnd.After(now) {
					base = sub.CurrentPeriodEnd
				}
				sub.Status = "trial"
				sub.TrialEndsAt = base.AddDate(0, 0, days)
				sub.CurrentPeriodEnd = sub.TrialEndsAt
			}
		}
		return s.save()
	}
	return ErrTenantNotFound
}

var validDemoStatuses = map[string]bool{"new": true, "contacted": true, "closed": true}

// registerAdminRoutes adds the panel endpoints behind the admin check.
func registerAdminRoutes(mux *http.ServeMux, s *Store, admin func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /api/v1/admin/stats", admin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		stats, err := s.AdminStats(ctx)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Admin statistics unavailable; retry the refresh"})
			return
		}
		writeJSON(w, http.StatusOK, stats)
	}))
	mux.HandleFunc("GET /api/v1/admin/tenants", admin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		views, err := s.adminTenantViews(ctx)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Admin tenant list unavailable; retry the refresh"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tenants": views, "count": len(views)})
	}))
	tenantAction := func(fn func(w http.ResponseWriter, slug string, r *http.Request) error) http.HandlerFunc {
		return admin(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			slug := r.PathValue("slug")
			if err := fn(w, slug, r); err != nil {
				code := 400
				if errors.Is(err, ErrTenantNotFound) {
					code = 404
				}
				writeJSON(w, code, map[string]string{"error": err.Error()})
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			defer cancel()
			views, err := s.adminTenantViews(ctx)
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Admin tenant detail unavailable; retry the refresh"})
				return
			}
			for _, v := range views {
				if v.Slug == slug {
					writeJSON(w, http.StatusOK, map[string]any{"tenant": v})
					return
				}
			}
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "tenant not found"})
		})
	}
	mux.HandleFunc("GET /api/v1/admin/tenants/{slug}", tenantAction(func(http.ResponseWriter, string, *http.Request) error { return nil }))
	mux.HandleFunc("POST /api/v1/admin/tenants/{slug}/suspend", tenantAction(func(_ http.ResponseWriter, slug string, r *http.Request) error {
		return s.SetTenantSuspended(slug, true, time.Now().UTC())
	}))
	mux.HandleFunc("POST /api/v1/admin/tenants/{slug}/activate", tenantAction(func(_ http.ResponseWriter, slug string, r *http.Request) error {
		return s.SetTenantSuspended(slug, false, time.Now().UTC())
	}))
	mux.HandleFunc("POST /api/v1/admin/tenants/{slug}/extend-trial", tenantAction(func(w http.ResponseWriter, slug string, r *http.Request) error {
		var in struct {
			Days int `json:"days"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in)
		if in.Days == 0 {
			in.Days = 7
		}
		return s.ExtendTrial(slug, in.Days, time.Now().UTC())
	}))
	mux.HandleFunc("GET /api/v1/admin/invoices", admin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		out, err := s.adminInvoiceViews(ctx)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Admin invoice list unavailable; retry the refresh"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"invoices": out, "count": len(out)})
	}))
	mux.HandleFunc("POST /api/v1/admin/demo-requests/{id}/status", admin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var in struct {
			Status string `json:"status"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		d, err := s.SetDemoRequestStatus(r.PathValue("id"), in.Status)
		if err != nil {
			switch {
			case errors.Is(err, ErrInvalidDemoRequestStatus):
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Status must be new, contacted or closed"})
			case errors.Is(err, ErrDemoRequestNotFound):
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "Demo request not found"})
			default:
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Demo request status unavailable; refresh before retrying"})
			}
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"demo_request": d, "confirmed": true})
	}))
}
