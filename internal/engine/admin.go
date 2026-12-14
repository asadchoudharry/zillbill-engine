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
	"sort"
	"strings"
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

func (s *Store) adminTenantViews() []AdminTenantView {
	accounts, subs, tenants, invoices := s.AdminList()
	accByID := map[string]*Account{}
	for _, a := range accounts {
		accByID[a.ID] = a
	}
	subByAcc := map[string]*Subscription{}
	for _, v := range subs {
		if cur, ok := subByAcc[v.AccountID]; !ok || v.CurrentPeriodEnd.After(cur.CurrentPeriodEnd) {
			subByAcc[v.AccountID] = v
		}
	}
	invByAcc := map[string]*Invoice{}
	for _, v := range invoices {
		if cur, ok := invByAcc[v.AccountID]; !ok || v.CreatedAt.After(cur.CreatedAt) {
			invByAcc[v.AccountID] = v
		}
	}
	out := make([]AdminTenantView, 0, len(tenants))
	for _, ten := range tenants {
		acc := accByID[ten.AccountID]
		view := AdminTenantView{
			Slug: ten.Slug, Subdomain: ten.Slug + "." + TenantDomain,
			Branch: ten.Branch, TablesCount: ten.TablesCount,
			MenuCount: len(ten.MenuItems), MenuItems: ten.MenuItems,
			StaffPINSet: ten.StaffPINHash != "", TenantStatus: ten.Status,
		}
		if acc != nil {
			view.Restaurant, view.OwnerEmail, view.OwnerName, view.CreatedAt = acc.Restaurant, acc.Email, acc.OwnerName, acc.CreatedAt
		}
		if sub := subByAcc[ten.AccountID]; sub != nil {
			view.PlanID, view.MonthlyPaisa, view.SubStatus = sub.PlanID, sub.MonthlyPaisa, sub.Status
			view.TrialEndsAt, view.CurrentPeriodEnd = sub.TrialEndsAt, sub.CurrentPeriodEnd
			if plan, err := PlanByID(sub.PlanID); err == nil {
				view.PlanName = plan.Name
			}
		}
		if inv := invByAcc[ten.AccountID]; inv != nil {
			view.LatestInvoiceID, view.InvoiceStatus, view.InvoicePaisa = inv.ID, inv.Status, inv.AmountPaisa
		}
		out = append(out, view)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// AdminStats is the panel overview. ExpectedMonthlyPaisa sums the plan
// price of trial+active subscriptions (what this month should bring in
// if trials convert); unpaid/paid invoice totals are shown separately.
func (s *Store) AdminStats(now time.Time) map[string]any {
	views := s.adminTenantViews()
	stats := map[string]any{
		"tenants_total": len(views), "trial": 0, "active": 0,
		"expired": 0, "suspended": 0, "expected_monthly_paisa": int64(0),
		"unpaid_invoices": 0, "unpaid_paisa": int64(0), "paid_paisa": int64(0),
	}
	for _, v := range views {
		switch v.SubStatus {
		case "trial":
			stats["trial"] = stats["trial"].(int) + 1
		case "active":
			stats["active"] = stats["active"].(int) + 1
		case "expired":
			stats["expired"] = stats["expired"].(int) + 1
		}
		if v.TenantStatus == "suspended" {
			stats["suspended"] = stats["suspended"].(int) + 1
		}
		if v.SubStatus == "trial" || v.SubStatus == "active" {
			stats["expected_monthly_paisa"] = stats["expected_monthly_paisa"].(int64) + v.MonthlyPaisa
		}
	}
	_, _, _, invoices := s.AdminList()
	for _, inv := range invoices {
		switch inv.Status {
		case "unpaid":
			stats["unpaid_invoices"] = stats["unpaid_invoices"].(int) + 1
			stats["unpaid_paisa"] = stats["unpaid_paisa"].(int64) + inv.AmountPaisa
		case "paid":
			stats["paid_paisa"] = stats["paid_paisa"].(int64) + inv.AmountPaisa
		}
	}
	pending := 0
	for _, d := range s.DemoRequestList(500) {
		if d.Status == "new" {
			pending++
		}
	}
	stats["demo_requests_pending"] = pending
	stats["demo_requests_total"] = s.DemoRequestCount()
	return stats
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

func (s *Store) setTenantSuspendedPG(slug string, suspend bool, now time.Time) error {
	ctx := context.Background()
	status := "provisioned"
	if suspend {
		status = "suspended"
	}
	tag, err := s.pg.Exec(ctx, `UPDATE tenants SET status=$1 WHERE slug=$2`, status, slug)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrTenantNotFound
	}
	if !suspend {
		_, err = s.pg.Exec(ctx,
			`UPDATE subscriptions SET status='active', current_period_end=$1
			 WHERE account_id=(SELECT account_id FROM tenants WHERE slug=$2) AND status='expired'`,
			now.AddDate(0, 1, 0), slug)
	}
	return err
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

func (s *Store) extendTrialPG(slug string, days int, now time.Time) error {
	ctx := context.Background()
	tag, err := s.pg.Exec(ctx, `UPDATE tenants SET status='provisioned' WHERE slug=$1`, slug)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrTenantNotFound
	}
	_, err = s.pg.Exec(ctx,
		`UPDATE subscriptions
		 SET status='trial',
		     trial_ends_at = GREATEST(current_period_end, $1) + ($2 || ' days')::interval,
		     current_period_end = GREATEST(current_period_end, $1) + ($2 || ' days')::interval
		 WHERE account_id=(SELECT account_id FROM tenants WHERE slug=$3)`,
		now, days, slug)
	return err
}

var validDemoStatuses = map[string]bool{"new": true, "contacted": true, "closed": true}

// SetDemoRequestStatus moves a lead through new -> contacted -> closed.
func (s *Store) SetDemoRequestStatus(id, status string) (*DemoRequest, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	if !validDemoStatuses[status] {
		return nil, errors.New("status must be new, contacted or closed")
	}
	if s.pg != nil {
		var d DemoRequest
		err := s.pg.QueryRow(context.Background(),
			`UPDATE demo_requests SET status=$1 WHERE id=$2
			 RETURNING id,full_name,business_email,phone,restaurant_name,business_type,locations,country,message,status,created_at`,
			status, id).
			Scan(&d.ID, &d.FullName, &d.BusinessEmail, &d.Phone, &d.RestaurantName,
				&d.BusinessType, &d.Locations, &d.Country, &d.Message, &d.Status, &d.CreatedAt)
		if err != nil {
			return nil, errors.New("demo request not found")
		}
		return &d, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.DemoRequests[id]
	if !ok {
		return nil, errors.New("demo request not found")
	}
	d.Status = status
	return d, s.save()
}

// registerAdminRoutes adds the panel endpoints behind the admin check.
func registerAdminRoutes(mux *http.ServeMux, s *Store, admin func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /api/v1/admin/stats", admin(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, s.AdminStats(time.Now().UTC()))
	}))
	mux.HandleFunc("GET /api/v1/admin/tenants", admin(func(w http.ResponseWriter, r *http.Request) {
		views := s.adminTenantViews()
		writeJSON(w, 200, map[string]any{"tenants": views, "count": len(views)})
	}))
	tenantAction := func(fn func(w http.ResponseWriter, slug string, r *http.Request) error) http.HandlerFunc {
		return admin(func(w http.ResponseWriter, r *http.Request) {
			slug := r.PathValue("slug")
			if err := fn(w, slug, r); err != nil {
				code := 400
				if errors.Is(err, ErrTenantNotFound) {
					code = 404
				}
				writeJSON(w, code, map[string]string{"error": err.Error()})
				return
			}
			for _, v := range s.adminTenantViews() {
				if v.Slug == slug {
					writeJSON(w, 200, map[string]any{"tenant": v})
					return
				}
			}
			writeJSON(w, 404, map[string]string{"error": "tenant not found"})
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
		accounts, _, tenants, invoices := s.AdminList()
		accByID := map[string]*Account{}
		for _, a := range accounts {
			accByID[a.ID] = a
		}
		slugByAcc := map[string]string{}
		for _, t := range tenants {
			slugByAcc[t.AccountID] = t.Slug
		}
		type invoiceView struct {
			*Invoice
			Restaurant string `json:"restaurant_name"`
			Slug       string `json:"slug"`
			OwnerEmail string `json:"owner_email"`
			DueDate    string `json:"due_date"`
		}
		out := make([]invoiceView, 0, len(invoices))
		for _, inv := range invoices {
			v := invoiceView{Invoice: inv, Slug: slugByAcc[inv.AccountID],
				DueDate: inv.PeriodEnd.UTC().Format("2006-01-02")}
			if acc := accByID[inv.AccountID]; acc != nil {
				v.Restaurant, v.OwnerEmail = acc.Restaurant, acc.Email
			}
			out = append(out, v)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
		writeJSON(w, 200, map[string]any{"invoices": out, "count": len(out)})
	}))
	mux.HandleFunc("POST /api/v1/admin/demo-requests/{id}/status", admin(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Status string `json:"status"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		d, err := s.SetDemoRequestStatus(r.PathValue("id"), in.Status)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"demo_request": d})
	}))
}
