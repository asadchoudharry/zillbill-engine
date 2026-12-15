package engine

import (
	"context"
	"net/http"
	"sort"
	"time"
)

// Only explicit review evidence is returned. Never serialize Account,
// Tenant, Reminder, or credentials directly.
type billingDiagnosticView struct {
	SubscriptionID       string    `json:"subscription_id"`
	Restaurant           string    `json:"restaurant_name"`
	Slug                 string    `json:"slug"`
	PeriodEnd            time.Time `json:"period_end"`
	SubscriptionCount    int       `json:"subscription_count"`
	TenantCount          int       `json:"tenant_count"`
	UnsuspendedCount     int       `json:"unsuspended_tenant_count"`
	RenewalInvoiceCount  int       `json:"renewal_invoice_count"`
	RenewalInvoiceID     string    `json:"renewal_invoice_id,omitempty"`
	RenewalInvoiceStatus string    `json:"renewal_invoice_status,omitempty"`
	ReminderCount        int       `json:"expected_key_reminder_count"`
	Issues               []string  `json:"issues"`
}

func diagnosticView(f billingDiagnosticFacts, v billingDiagnosticView) billingDiagnosticView {
	v.SubscriptionCount = f.SubscriptionCount
	v.TenantCount = f.TenantCount
	v.UnsuspendedCount = f.UnsuspendedCount
	v.RenewalInvoiceCount = f.InvoiceCount
	v.ReminderCount = f.ReminderCount
	if f.InvoiceCount == 1 {
		v.RenewalInvoiceStatus = f.InvoiceStatus
	} else {
		v.RenewalInvoiceID = ""
	}
	v.Issues = billingDiagnosticIssues(f)
	return v
}

// One SELECT supplies a consistent PostgreSQL statement snapshot. The
// classifier is shared with JSON development mode. Filtering and pagination
// count matching findings, not scanned subscriptions. Stop once the next
// page is known; timeouts and row errors return a failure, never a clean bill.
func (s *Store) listBillingDiagnostics(ctx context.Context, filter string, limit, offset int) ([]billingDiagnosticView, bool, error) {
	out := []billingDiagnosticView{}
	matched := 0
	appendMatch := func(v billingDiagnosticView) bool {
		if !matchesBillingDiagnosticIssue(v.Issues, filter) {
			return false
		}
		if matched < offset {
			matched++
			return false
		}
		out = append(out, v)
		return len(out) > limit
	}
	if s.pg != nil {
		rows, err := s.pg.Query(ctx, `SELECT s.id,a.restaurant_name,a.slug,s.current_period_end,
			(SELECT count(*)::int FROM subscriptions other WHERE other.account_id=s.account_id),
			t.total,t.unsuspended,i.total,COALESCE(i.invoice_id,''),COALESCE(i.invoice_status,''),
			r.total,r.matches
			FROM subscriptions s JOIN accounts a ON a.id=s.account_id
			CROSS JOIN LATERAL (
				SELECT count(*)::int AS total,
					(count(*) FILTER (WHERE status<>'suspended'))::int AS unsuspended
				FROM tenants WHERE account_id=s.account_id
			) t
			CROSS JOIN LATERAL (
				SELECT count(*)::int AS total,min(id) AS invoice_id,min(status) AS invoice_status
				FROM invoices WHERE account_id=s.account_id AND kind='renewal'
					AND period_end=s.current_period_end
			) i
			CROSS JOIN LATERAL (
				SELECT count(*)::int AS total,COALESCE(bool_and(
					account_id=s.account_id AND kind='renewal_invoice' AND invoice_id=i.invoice_id),false) AS matches
				FROM reminders WHERE dedupe_key=s.account_id||'|renewal_invoice|'||
					to_char(s.current_period_end AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"')
			) r
			WHERE s.status='expired'
			ORDER BY s.current_period_end DESC,s.id DESC`)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		for rows.Next() {
			var v billingDiagnosticView
			var f billingDiagnosticFacts
			if err := rows.Scan(&v.SubscriptionID, &v.Restaurant, &v.Slug, &v.PeriodEnd,
				&f.SubscriptionCount, &f.TenantCount, &f.UnsuspendedCount,
				&f.InvoiceCount, &v.RenewalInvoiceID, &f.InvoiceStatus,
				&f.ReminderCount, &f.ReminderMatches); err != nil {
				return nil, false, err
			}
			if appendMatch(diagnosticView(f, v)) {
				break
			}
		}
		if err := rows.Err(); err != nil {
			return nil, false, err
		}
	} else {
		s.mu.Lock()
		defer s.mu.Unlock()
		type tenantCounts struct{ total, unsuspended int }
		subCounts := map[string]int{}
		tenCounts := map[string]tenantCounts{}
		type periodKey struct {
			account, period string
		}
		invoices := map[periodKey][]*Invoice{}
		reminders := map[string][]*Reminder{}
		var expired []*Subscription
		for _, sub := range s.Subs {
			subCounts[sub.AccountID]++
			if sub.Status == "expired" {
				expired = append(expired, sub)
			}
		}
		for _, t := range s.Tenants {
			n := tenCounts[t.AccountID]
			n.total++
			if t.Status != "suspended" {
				n.unsuspended++
			}
			tenCounts[t.AccountID] = n
		}
		for _, i := range s.Invoices {
			if i.Kind == "renewal" {
				key := periodKey{i.AccountID, i.PeriodEnd.UTC().Format(time.RFC3339Nano)}
				invoices[key] = append(invoices[key], i)
			}
		}
		for _, r := range s.Reminders {
			reminders[r.DedupeKey] = append(reminders[r.DedupeKey], r)
		}
		sort.Slice(expired, func(i, j int) bool {
			a, b := expired[i], expired[j]
			if a.CurrentPeriodEnd.Equal(b.CurrentPeriodEnd) {
				return a.ID > b.ID
			}
			return a.CurrentPeriodEnd.After(b.CurrentPeriodEnd)
		})
		for _, sub := range expired {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			acc := s.Accounts[sub.AccountID]
			if acc == nil {
				continue // PostgreSQL FK prevents this; no account to attribute.
			}
			v := billingDiagnosticView{SubscriptionID: sub.ID, Restaurant: acc.Restaurant, Slug: acc.Slug,
				PeriodEnd: sub.CurrentPeriodEnd.UTC()}
			tc := tenCounts[sub.AccountID]
			invs := invoices[periodKey{sub.AccountID, sub.CurrentPeriodEnd.UTC().Format(time.RFC3339Nano)}]
			rs := reminders[sub.AccountID+"|renewal_invoice|"+sub.CurrentPeriodEnd.UTC().Format(time.RFC3339)]
			f := billingDiagnosticFacts{SubscriptionCount: subCounts[sub.AccountID],
				TenantCount: tc.total, UnsuspendedCount: tc.unsuspended, InvoiceCount: len(invs), ReminderCount: len(rs)}
			if len(invs) == 1 {
				v.RenewalInvoiceID = invs[0].ID
				f.InvoiceStatus = invs[0].Status
				if len(rs) == 1 {
					r := rs[0]
					f.ReminderMatches = r.AccountID == sub.AccountID && r.Kind == "renewal_invoice" && r.InvoiceID == invs[0].ID
				}
			}
			if appendMatch(diagnosticView(f, v)) {
				break
			}
		}
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, nil
}

func registerBillingDiagnosticRoutes(mux *http.ServeMux, s *Store, admin func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /api/v1/admin/billing-diagnostics", admin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		limit, offset, ok := customerPage(r)
		filter := r.URL.Query().Get("issue")
		if !ok || !validBillingDiagnosticIssue(filter) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid diagnostic filter or pagination"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		items, more, err := s.listBillingDiagnostics(ctx, filter, limit, offset)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Billing diagnostics unavailable; retry the check"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"findings": items, "has_more": more, "checked_at": time.Now().UTC(), "scope": "current_expired_subscriptions",
		})
	}))
}
