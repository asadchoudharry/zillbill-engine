package engine

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

var errAdminListInvalid = errors.New("invalid admin list record")

type adminListSnapshot struct {
	accounts     []*Account
	subs         []*Subscription
	tenants      []*Tenant
	invoices     []*Invoice
	demoRequests int64
	staffPINSet  map[string]bool
}

type AdminOverviewView struct {
	Accounts      []AccountView   `json:"accounts"`
	Subscriptions []*Subscription `json:"subscriptions"`
	Tenants       []TenantView    `json:"tenants"`
	Invoices      []*Invoice      `json:"invoices"`
	DemoRequests  int64           `json:"demo_requests"`
}

// adminOverviewView preserves the original five-key overview contract while
// reading all required collections and the demo count from one store snapshot.
func (s *Store) adminOverviewView(ctx context.Context) (AdminOverviewView, error) {
	snapshot, err := s.adminListSnapshot(ctx)
	if err != nil {
		return AdminOverviewView{}, err
	}
	out := AdminOverviewView{
		Accounts: make([]AccountView, 0, len(snapshot.accounts)),
		Tenants: make([]TenantView, 0, len(snapshot.tenants)),
		DemoRequests: snapshot.demoRequests,
	}
	if len(snapshot.subs) > 0 {
		out.Subscriptions = snapshot.subs
	}
	if len(snapshot.invoices) > 0 {
		out.Invoices = snapshot.invoices
	}
	for _, account := range snapshot.accounts {
		out.Accounts = append(out.Accounts, account.Public())
	}
	for _, tenant := range snapshot.tenants {
		view := tenant.Public()
		view.StaffPINSet = snapshot.staffPINSet[tenant.ID]
		out.Tenants = append(out.Tenants, view)
	}
	return out, nil
}
type AdminInvoiceView struct {
	*Invoice
	Restaurant string `json:"restaurant_name"`
	Slug       string `json:"slug"`
	OwnerEmail string `json:"owner_email"`
	DueDate    string `json:"due_date"`
}

func (s *Store) adminListSnapshot(ctx context.Context) (adminListSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return adminListSnapshot{}, err
	}
	if s.pg != nil {
		return s.adminListSnapshotPG(ctx)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return adminListSnapshot{}, err
	}
	out := adminListSnapshot{staffPINSet: make(map[string]bool, len(s.Tenants))}
	for _, v := range s.Accounts {
		if v == nil {
			return adminListSnapshot{}, errAdminListInvalid
		}
		out.accounts = append(out.accounts, &Account{ID: v.ID, Email: v.Email, OwnerName: v.OwnerName,
			Restaurant: v.Restaurant, Slug: v.Slug, CreatedAt: v.CreatedAt})
	}
	for _, v := range s.Subs {
		if v == nil {
			return adminListSnapshot{}, errAdminListInvalid
		}
		copy := *v
		out.subs = append(out.subs, &copy)
	}
	for _, v := range s.Tenants {
		if v == nil {
			return adminListSnapshot{}, errAdminListInvalid
		}
		copy := *v
		copy.MenuItems = append([]MenuItem(nil), v.MenuItems...)
		copy.StaffPINHash = ""
		out.staffPINSet[v.ID] = v.StaffPINHash != ""
		out.tenants = append(out.tenants, &copy)
	}
	for _, v := range s.Invoices {
		if v == nil {
			return adminListSnapshot{}, errAdminListInvalid
		}
		copy := *v
		if v.PaidAt != nil {
			paidAt := *v.PaidAt
			copy.PaidAt = &paidAt
		}
		out.invoices = append(out.invoices, &copy)
	}
	for _, v := range s.DemoRequests {
		if v == nil {
			return adminListSnapshot{}, errAdminListInvalid
		}
	}
	out.demoRequests = int64(len(s.DemoRequests))
	if out.demoRequests > (1<<53)-1 {
		return adminListSnapshot{}, errAdminListInvalid
	}
	if err := ctx.Err(); err != nil {
		return adminListSnapshot{}, err
	}
	sortAdminSnapshot(&out)
	return out, nil
}

func sortAdminSnapshot(s *adminListSnapshot) {
	sort.Slice(s.accounts, func(i, j int) bool {
		if s.accounts[i].CreatedAt.Equal(s.accounts[j].CreatedAt) {
			return s.accounts[i].ID < s.accounts[j].ID
		}
		return s.accounts[i].CreatedAt.Before(s.accounts[j].CreatedAt)
	})
	sort.Slice(s.subs, func(i, j int) bool {
		if s.subs[i].AccountID == s.subs[j].AccountID {
			if s.subs[i].CurrentPeriodEnd.Equal(s.subs[j].CurrentPeriodEnd) {
				return s.subs[i].ID > s.subs[j].ID
			}
			return s.subs[i].CurrentPeriodEnd.After(s.subs[j].CurrentPeriodEnd)
		}
		return s.subs[i].AccountID < s.subs[j].AccountID
	})
	sort.Slice(s.tenants, func(i, j int) bool {
		if s.tenants[i].AccountID == s.tenants[j].AccountID {
			return s.tenants[i].Slug < s.tenants[j].Slug
		}
		return s.tenants[i].AccountID < s.tenants[j].AccountID
	})
	sort.Slice(s.invoices, func(i, j int) bool {
		if s.invoices[i].CreatedAt.Equal(s.invoices[j].CreatedAt) {
			return s.invoices[i].ID > s.invoices[j].ID
		}
		return s.invoices[i].CreatedAt.After(s.invoices[j].CreatedAt)
	})
}

func (s *Store) adminTenantViews(ctx context.Context) ([]AdminTenantView, error) {
	snapshot, err := s.adminListSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	accByID := make(map[string]*Account, len(snapshot.accounts))
	for _, a := range snapshot.accounts {
		accByID[a.ID] = a
	}
	subByAcc := make(map[string]*Subscription, len(snapshot.subs))
	for _, sub := range snapshot.subs {
		cur := subByAcc[sub.AccountID]
		if cur == nil || sub.CurrentPeriodEnd.After(cur.CurrentPeriodEnd) ||
			(sub.CurrentPeriodEnd.Equal(cur.CurrentPeriodEnd) && sub.ID > cur.ID) {
			subByAcc[sub.AccountID] = sub
		}
	}
	invByAcc := make(map[string]*Invoice, len(snapshot.invoices))
	for _, inv := range snapshot.invoices {
		cur := invByAcc[inv.AccountID]
		if cur == nil || inv.CreatedAt.After(cur.CreatedAt) ||
			(inv.CreatedAt.Equal(cur.CreatedAt) && inv.ID > cur.ID) {
			invByAcc[inv.AccountID] = inv
		}
	}
	out := make([]AdminTenantView, 0, len(snapshot.tenants))
	for _, ten := range snapshot.tenants {
		acc := accByID[ten.AccountID]
		if acc == nil {
			return nil, errAdminListInvalid
		}
		view := AdminTenantView{
			Slug: ten.Slug, Subdomain: ten.Slug + "." + TenantDomain,
			Branch: ten.Branch, TablesCount: ten.TablesCount,
			MenuCount: len(ten.MenuItems), MenuItems: ten.MenuItems,
			StaffPINSet: snapshot.staffPINSet[ten.ID], TenantStatus: ten.Status,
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
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].Slug < out[j].Slug
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

func (s *Store) adminInvoiceViews(ctx context.Context) ([]AdminInvoiceView, error) {
	snapshot, err := s.adminListSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	accByID := make(map[string]*Account, len(snapshot.accounts))
	for _, a := range snapshot.accounts {
		accByID[a.ID] = a
	}
	slugByAcc := make(map[string]string, len(snapshot.tenants))
	for _, ten := range snapshot.tenants {
		if current, ok := slugByAcc[ten.AccountID]; !ok || ten.Slug < current {
			slugByAcc[ten.AccountID] = ten.Slug
		}
	}
	out := make([]AdminInvoiceView, 0, len(snapshot.invoices))
	for _, inv := range snapshot.invoices {
		acc := accByID[inv.AccountID]
		if acc == nil {
			return nil, errAdminListInvalid
		}
		view := AdminInvoiceView{Invoice: inv, Slug: slugByAcc[inv.AccountID],
			DueDate: inv.PeriodEnd.UTC().Format("2006-01-02")}
		view.Restaurant, view.OwnerEmail = acc.Restaurant, acc.Email
		out = append(out, view)
	}
	return out, nil
}

func collectAdminRows[T any](rows pgx.Rows, scan func(pgx.Rows) (T, error)) ([]T, error) {
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) adminListSnapshotPG(ctx context.Context) (adminListSnapshot, error) {
	tx, err := s.pg.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return adminListSnapshot{}, err
	}
	defer tx.Rollback(context.Background())
	out := adminListSnapshot{staffPINSet: map[string]bool{}}

	rows, err := tx.Query(ctx, `SELECT id,email,owner_name,restaurant_name,slug,created_at FROM accounts ORDER BY created_at,id COLLATE "C"`)
	if err != nil {
		return adminListSnapshot{}, err
	}
	out.accounts, err = collectAdminRows(rows, func(rows pgx.Rows) (*Account, error) {
		a := &Account{}
		err := rows.Scan(&a.ID, &a.Email, &a.OwnerName, &a.Restaurant, &a.Slug, &a.CreatedAt)
		return a, err
	})
	if err != nil {
		return adminListSnapshot{}, err
	}

	rows, err = tx.Query(ctx, `SELECT id,account_id,status,plan_id,sendqon_addon,monthly_paisa,trial_ends_at,current_period_end FROM subscriptions ORDER BY account_id,current_period_end DESC,id COLLATE "C" DESC`)
	if err != nil {
		return adminListSnapshot{}, err
	}
	out.subs, err = collectAdminRows(rows, func(rows pgx.Rows) (*Subscription, error) {
		v := &Subscription{}
		err := rows.Scan(&v.ID, &v.AccountID, &v.Status, &v.PlanID, &v.SendqonAddon, &v.MonthlyPaisa, &v.TrialEndsAt, &v.CurrentPeriodEnd)
		return v, err
	})
	if err != nil {
		return adminListSnapshot{}, err
	}

	rows, err = tx.Query(ctx, `SELECT id,account_id,slug,status,branch_name,tables_count,menu_items,(staff_pin_hash <> '') FROM tenants ORDER BY account_id,slug COLLATE "C"`)
	if err != nil {
		return adminListSnapshot{}, err
	}
	out.tenants, err = collectAdminRows(rows, func(rows pgx.Rows) (*Tenant, error) {
		v := &Tenant{}
		var menuJSON []byte
		var pinSet bool
		if err := rows.Scan(&v.ID, &v.AccountID, &v.Slug, &v.Status, &v.Branch, &v.TablesCount, &menuJSON, &pinSet); err != nil {
			return nil, err
		}
		if len(menuJSON) > 0 {
			if err := json.Unmarshal(menuJSON, &v.MenuItems); err != nil {
				return nil, err
			}
		}
		out.staffPINSet[v.ID] = pinSet
		return v, nil
	})
	if err != nil {
		return adminListSnapshot{}, err
	}

	rows, err = tx.Query(ctx, `SELECT id,account_id,amount_paisa,status,kind,period_start,period_end,created_at,paid_at FROM invoices ORDER BY created_at DESC,id COLLATE "C" DESC`)
	if err != nil {
		return adminListSnapshot{}, err
	}
	out.invoices, err = collectAdminRows(rows, func(rows pgx.Rows) (*Invoice, error) {
		v := &Invoice{}
		var ps, pe *time.Time
		if err := rows.Scan(&v.ID, &v.AccountID, &v.AmountPaisa, &v.Status, &v.Kind, &ps, &pe, &v.CreatedAt, &v.PaidAt); err != nil {
			return nil, err
		}
		if ps != nil {
			v.PeriodStart = *ps
		}
		if pe != nil {
			v.PeriodEnd = *pe
		}
		return v, nil
	})
	if err != nil {
		return adminListSnapshot{}, err
	}

	if err := tx.QueryRow(ctx, "SELECT count(*) FROM demo_requests").Scan(&out.demoRequests); err != nil {
		return adminListSnapshot{}, err
	}
	if out.demoRequests < 0 || out.demoRequests > (1<<53)-1 {
		return adminListSnapshot{}, errAdminListInvalid
	}
	if err := tx.Commit(ctx); err != nil {
		return adminListSnapshot{}, err
	}
	sortAdminSnapshot(&out)
	return out, nil
}
