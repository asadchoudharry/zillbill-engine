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
	"io"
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

var (
	ErrTenantNotFound = errors.New("tenant not found")
	ErrTenantStoreUnavailable = errors.New("tenant store unavailable")
	ErrInvalidTrialDays = errors.New("trial days must be between 1 and 365")
	ErrInvalidTenantActionRequest = errors.New("invalid tenant action request")
	ErrTenantSubscriptionNotFound = errors.New("tenant subscription not found")
)

// SetTenantSuspended suspends or reactivates a tenant. Reactivating an
// expired subscription restarts it as active for one month from now.
func (s *Store) SetTenantSuspended(slug string, suspend bool, now time.Time) error {
	if s.pg != nil {
		return s.setTenantSuspendedPG(slug, suspend, now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var target *Tenant
	for _, ten := range s.Tenants {
		if ten == nil {
			return ErrTenantStoreUnavailable
		}
		if ten.Slug == slug {
			if target != nil {
				return ErrTenantStoreUnavailable
			}
			target = ten
		}
	}
	if target == nil {
		return ErrTenantNotFound
	}

	tenantBefore := *target
	subscriptionBefore := make(map[*Subscription]Subscription)
	if !suspend {
		for _, sub := range s.Subs {
			if sub == nil {
				return ErrTenantStoreUnavailable
			}
			if sub.AccountID == target.AccountID && sub.Status == "expired" {
				subscriptionBefore[sub] = *sub
			}
		}
	}
	if suspend {
		target.Status = "suspended"
	} else {
		target.Status = "provisioned"
		for sub := range subscriptionBefore {
			sub.Status = "active"
			sub.CurrentPeriodEnd = now.AddDate(0, 1, 0)
		}
	}
	if err := s.save(); err != nil {
		*target = tenantBefore
		for sub, before := range subscriptionBefore {
			*sub = before
		}
		return ErrTenantStoreUnavailable
	}
	return nil
}

// ExtendTrial adds days from the later of now and the current period end.
// A tenant without a subscription is not partially provisioned.
func (s *Store) ExtendTrial(slug string, days int, now time.Time) error {
	if days < 1 || days > 365 {
		return ErrInvalidTrialDays
	}
	if s.pg != nil {
		return s.extendTrialPG(slug, days, now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var target *Tenant
	for _, ten := range s.Tenants {
		if ten == nil {
			return ErrTenantStoreUnavailable
		}
		if ten.Slug == slug {
			if target != nil {
				return ErrTenantStoreUnavailable
			}
			target = ten
		}
	}
	if target == nil {
		return ErrTenantNotFound
	}
	var matching []*Subscription
	for _, sub := range s.Subs {
		if sub == nil {
			return ErrTenantStoreUnavailable
		}
		if sub.AccountID == target.AccountID {
			matching = append(matching, sub)
		}
	}
	if len(matching) == 0 {
		return ErrTenantSubscriptionNotFound
	}

	tenantBefore := *target
	subscriptionBefore := make(map[*Subscription]Subscription, len(matching))
	for _, sub := range matching {
		subscriptionBefore[sub] = *sub
	}
	target.Status = "provisioned"
	for _, sub := range matching {
		base := now
		if sub.CurrentPeriodEnd.After(now) {
			base = sub.CurrentPeriodEnd
		}
		sub.Status = "trial"
		sub.TrialEndsAt = base.AddDate(0, 0, days)
		sub.CurrentPeriodEnd = sub.TrialEndsAt
	}
	if err := s.save(); err != nil {
		*target = tenantBefore
		for sub, before := range subscriptionBefore {
			*sub = before
		}
		return ErrTenantStoreUnavailable
	}
	return nil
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
	tenantAction := func(confirmed bool, fn func(w http.ResponseWriter, slug string, r *http.Request) error) http.HandlerFunc {
		return admin(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			slug := r.PathValue("slug")
			if err := fn(w, slug, r); err != nil {
				switch {
				case errors.Is(err, ErrTenantNotFound):
					writeJSON(w, http.StatusNotFound, map[string]string{"error": "Tenant not found"})
				case errors.Is(err, ErrInvalidTrialDays), errors.Is(err, ErrInvalidTenantActionRequest):
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid trial extension request; days must be a whole number from 1 to 365"})
				case errors.Is(err, ErrTenantSubscriptionNotFound):
					writeJSON(w, http.StatusConflict, map[string]string{"error": "Tenant has no subscription to extend"})
				default:
					writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Tenant update unavailable; refresh before retrying"})
				}
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			defer cancel()
			views, err := s.adminTenantViews(ctx)
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Tenant update may have committed; refresh before retrying"})
				return
			}
			for _, v := range views {
				if v.Slug == slug {
					response := map[string]any{"tenant": v}
					if confirmed {
						response["confirmed"] = true
					}
					writeJSON(w, http.StatusOK, response)
					return
				}
			}
			if !confirmed {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "Tenant not found"})
				return
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Tenant update may have committed; refresh before retrying"})
		})
	}
	mux.HandleFunc("GET /api/v1/admin/tenants/{slug}", tenantAction(false, func(http.ResponseWriter, string, *http.Request) error { return nil }))
	mux.HandleFunc("POST /api/v1/admin/tenants/{slug}/suspend", tenantAction(true, func(_ http.ResponseWriter, slug string, r *http.Request) error {
		return s.SetTenantSuspended(slug, true, time.Now().UTC())
	}))
	mux.HandleFunc("POST /api/v1/admin/tenants/{slug}/activate", tenantAction(true, func(_ http.ResponseWriter, slug string, r *http.Request) error {
		return s.SetTenantSuspended(slug, false, time.Now().UTC())
	}))
	mux.HandleFunc("POST /api/v1/admin/tenants/{slug}/extend-trial", tenantAction(true, func(w http.ResponseWriter, slug string, r *http.Request) error {
		var in map[string]json.RawMessage
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		if err := decoder.Decode(&in); err != nil {
			if err == io.EOF {
				return s.ExtendTrial(slug, 7, time.Now().UTC())
			}
			return ErrInvalidTenantActionRequest
		}
		if in == nil {
			return ErrInvalidTenantActionRequest
		}
		for key := range in {
			if key != "days" {
				return ErrInvalidTenantActionRequest
			}
		}
		days := 7
		if raw, ok := in["days"]; ok {
			if string(raw) == "null" || json.Unmarshal(raw, &days) != nil {
				return ErrInvalidTenantActionRequest
			}
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			return ErrInvalidTenantActionRequest
		}
		return s.ExtendTrial(slug, days, time.Now().UTC())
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
