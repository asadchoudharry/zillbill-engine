package engine

import (
	"context"
	"errors"
	"math"
)

// AdminKPIs preserves the existing numeric JSON contract. Subscription
// counts and expected monthly revenue are per tenant, using its account's
// latest recorded subscription, including manually suspended tenants.
type AdminKPIs struct {
	TenantsTotal         int64 `json:"tenants_total"`
	Trial                int64 `json:"trial"`
	Active               int64 `json:"active"`
	Expired              int64 `json:"expired"`
	Suspended            int64 `json:"suspended"`
	ExpectedMonthlyPaisa int64 `json:"expected_monthly_paisa"`
	UnpaidInvoices       int64 `json:"unpaid_invoices"`
	UnpaidPaisa          int64 `json:"unpaid_paisa"`
	PaidPaisa            int64 `json:"paid_paisa"`
	DemoRequestsPending  int64 `json:"demo_requests_pending"`
	DemoRequestsTotal    int64 `json:"demo_requests_total"`
}

var errAdminKPIInvalid = errors.New("invalid or out-of-range KPI aggregate")

func addKPIAmount(total *int64, amount int64) error {
	if (amount > 0 && *total > math.MaxInt64-amount) ||
		(amount < 0 && *total < math.MinInt64-amount) {
		return errAdminKPIInvalid
	}
	*total += amount
	return nil
}

// The existing browser contract uses JSON numbers. Refuse values that the
// browser cannot represent exactly instead of displaying rounded money.
func (v AdminKPIs) validate() error {
	const maxSafeInteger = int64(1<<53 - 1)
	for _, n := range []int64{v.TenantsTotal, v.Trial, v.Active, v.Expired,
		v.Suspended, v.UnpaidInvoices, v.DemoRequestsPending, v.DemoRequestsTotal} {
		if n < 0 || n > maxSafeInteger {
			return errAdminKPIInvalid
		}
	}
	for _, n := range []int64{v.ExpectedMonthlyPaisa, v.UnpaidPaisa, v.PaidPaisa} {
		if n < -maxSafeInteger || n > maxSafeInteger {
			return errAdminKPIInvalid
		}
	}
	return nil
}

func (s *Store) AdminStats(ctx context.Context) (AdminKPIs, error) {
	if err := ctx.Err(); err != nil {
		return AdminKPIs{}, err
	}
	if s.pg != nil {
		return s.adminStatsPG(ctx)
	}
	return s.adminStatsJSON(ctx)
}

// All records are read under one existing store lock. Do not return
// pointers or call the paginated demo list from this snapshot.
func (s *Store) adminStatsJSON(ctx context.Context) (AdminKPIs, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return AdminKPIs{}, err
	}
	var v AdminKPIs
	latest := make(map[string]*Subscription, len(s.Subs))
	for _, sub := range s.Subs {
		if sub == nil {
			return AdminKPIs{}, errAdminKPIInvalid
		}
		cur := latest[sub.AccountID]
		if cur == nil || sub.CurrentPeriodEnd.After(cur.CurrentPeriodEnd) ||
			(sub.CurrentPeriodEnd.Equal(cur.CurrentPeriodEnd) && sub.ID > cur.ID) {
			latest[sub.AccountID] = sub
		}
	}
	for _, tenant := range s.Tenants {
		if tenant == nil {
			return AdminKPIs{}, errAdminKPIInvalid
		}
		v.TenantsTotal++
		if tenant.Status == "suspended" {
			v.Suspended++
		}
		if sub := latest[tenant.AccountID]; sub != nil {
			switch sub.Status {
			case "trial":
				v.Trial++
			case "active":
				v.Active++
			case "expired":
				v.Expired++
			}
			if sub.Status == "trial" || sub.Status == "active" {
				if err := addKPIAmount(&v.ExpectedMonthlyPaisa, sub.MonthlyPaisa); err != nil {
					return AdminKPIs{}, err
				}
			}
		}
	}
	for _, inv := range s.Invoices {
		if inv == nil {
			return AdminKPIs{}, errAdminKPIInvalid
		}
		switch inv.Status {
		case "unpaid":
			v.UnpaidInvoices++
			if err := addKPIAmount(&v.UnpaidPaisa, inv.AmountPaisa); err != nil {
				return AdminKPIs{}, err
			}
		case "paid":
			if err := addKPIAmount(&v.PaidPaisa, inv.AmountPaisa); err != nil {
				return AdminKPIs{}, err
			}
		}
	}
	for _, demo := range s.DemoRequests {
		if demo == nil {
			return AdminKPIs{}, errAdminKPIInvalid
		}
		v.DemoRequestsTotal++
		if demo.Status == "new" {
			v.DemoRequestsPending++
		}
	}
	if err := ctx.Err(); err != nil {
		return AdminKPIs{}, err
	}
	if err := v.validate(); err != nil {
		return AdminKPIs{}, err
	}
	return v, nil
}

// A single read-only SQL statement supplies one MVCC statement snapshot,
// including all demos, without transferring customer or credential data.
// The tie-break matches the JSON store (bytewise subscription ID order).
const adminKPIQuery = `WITH latest AS (
	SELECT DISTINCT ON (account_id) account_id,status,monthly_paisa
	FROM subscriptions
	ORDER BY account_id,current_period_end DESC,id COLLATE "C" DESC
), tenant_kpis AS (
	SELECT count(*) AS total,
		count(*) FILTER (WHERE s.status='trial') AS trial,
		count(*) FILTER (WHERE s.status='active') AS active,
		count(*) FILTER (WHERE s.status='expired') AS expired,
		count(*) FILTER (WHERE t.status='suspended') AS suspended,
		COALESCE(sum(s.monthly_paisa) FILTER (WHERE s.status IN ('trial','active')),0)::bigint AS monthly
	FROM tenants t LEFT JOIN latest s ON s.account_id=t.account_id
), invoice_kpis AS (
	SELECT count(*) FILTER (WHERE status='unpaid') AS unpaid_count,
		COALESCE(sum(amount_paisa) FILTER (WHERE status='unpaid'),0)::bigint AS unpaid,
		COALESCE(sum(amount_paisa) FILTER (WHERE status='paid'),0)::bigint AS paid
	FROM invoices
), demo_kpis AS (
	SELECT count(*) FILTER (WHERE status='new') AS pending,count(*) AS total
	FROM demo_requests
)
SELECT t.total,t.trial,t.active,t.expired,t.suspended,t.monthly,
	i.unpaid_count,i.unpaid,i.paid,d.pending,d.total
FROM tenant_kpis t CROSS JOIN invoice_kpis i CROSS JOIN demo_kpis d`

func (s *Store) adminStatsPG(ctx context.Context) (AdminKPIs, error) {
	var v AdminKPIs
	err := s.pg.QueryRow(ctx, adminKPIQuery).Scan(
		&v.TenantsTotal, &v.Trial, &v.Active, &v.Expired, &v.Suspended,
		&v.ExpectedMonthlyPaisa, &v.UnpaidInvoices, &v.UnpaidPaisa,
		&v.PaidPaisa, &v.DemoRequestsPending, &v.DemoRequestsTotal,
	)
	if err != nil {
		return AdminKPIs{}, err
	}
	if err := v.validate(); err != nil {
		return AdminKPIs{}, err
	}
	return v, nil
}
