package engine

// SaaS billing management only. No restaurant operational data or native POS
// identities are created, mutated or inferred by these routes.
import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type PlanChangeRequest struct {
	ID                 string     `json:"id"`
	AccountID          string     `json:"account_id"`
	FromPlan           string     `json:"from_plan"`
	ToPlan             string     `json:"to_plan"`
	QuotedMonthlyPaisa int64      `json:"quoted_monthly_paisa"`
	Status             string     `json:"status"`
	CreatedAt          time.Time  `json:"created_at"`
	ResolvedAt         *time.Time `json:"resolved_at,omitempty"`
	Resolution         string     `json:"resolution,omitempty"`
}

type customerInvoices struct {
	Invoices []Invoice `json:"invoices"`
	HasMore  bool      `json:"has_more"`
}

var (
	errCustomerNotFound         = errors.New("customer workspace not found")
	errCustomerStoreUnavailable = errors.New("customer store unavailable")
	errPlanNotUpgrade           = errors.New("choose a higher published plan")
	errPlanPending              = errors.New("another plan change is pending; withdraw it before requesting a different plan")
	errPlanRequestNotFound      = errors.New("pending plan request not found")
)

type customerAccountQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// customerAccountByEmailQuery resolves one account row from a query source.
// Case-insensitive duplicate legacy emails are an integrity failure, not an
// arbitrary first-row match. A genuinely absent account is nil,nil.
func customerAccountByEmailQuery(ctx context.Context, q customerAccountQueryer, email string) (*Account, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errCustomerStoreUnavailable
	}
	rows, err := q.Query(ctx,
		`SELECT id,email,COALESCE(owner_name,''),restaurant_name,slug,created_at
		 FROM accounts WHERE lower(email)=$1 ORDER BY id LIMIT 2`, email)
	if err != nil {
		return nil, errCustomerStoreUnavailable
	}
	defer rows.Close()
	if !rows.Next() {
		if rows.Err() != nil {
			return nil, errCustomerStoreUnavailable
		}
		return nil, nil
	}
	account := &Account{}
	if err := rows.Scan(&account.ID, &account.Email, &account.OwnerName, &account.Restaurant, &account.Slug, &account.CreatedAt); err != nil {
		return nil, errCustomerStoreUnavailable
	}
	if account.ID == "" || normalizeEmail(account.Email) != email || rows.Next() {
		return nil, errCustomerStoreUnavailable
	}
	if rows.Err() != nil || ctx.Err() != nil {
		return nil, errCustomerStoreUnavailable
	}
	return account, nil
}

// customerAccountByEmailJSONLocked resolves an account while the JSON store
// mutex is held. Nil records and duplicate normalized emails fail closed.
func customerAccountByEmailJSONLocked(s *Store, email string) (*Account, error) {
	var found *Account
	for _, candidate := range s.Accounts {
		if candidate == nil {
			return nil, errCustomerStoreUnavailable
		}
		if normalizeEmail(candidate.Email) != email {
			continue
		}
		if found != nil || candidate.ID == "" {
			return nil, errCustomerStoreUnavailable
		}
		copy := *candidate
		found = &copy
	}
	return found, nil
}

func (s *Store) customerAccountByEmail(ctx context.Context, email string) (*Account, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errCustomerStoreUnavailable
	}
	email = normalizeEmail(email)
	if email == "" {
		return nil, nil
	}
	if s.pg != nil {
		return customerAccountByEmailQuery(ctx, s.pg, email)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return nil, errCustomerStoreUnavailable
	}
	return customerAccountByEmailJSONLocked(s, email)
}

func customerPage(r *http.Request) (int, int, bool) {
	limit, offset := 25, 0
	var err error
	if value := r.URL.Query().Get("limit"); value != "" {
		limit, err = strconv.Atoi(value)
		if err != nil || limit < 1 || limit > 100 {
			return 0, 0, false
		}
	}
	if value := r.URL.Query().Get("offset"); value != "" {
		offset, err = strconv.Atoi(value)
		if err != nil || offset < 0 || offset > 1000000 {
			return 0, 0, false
		}
	}
	return limit, offset, true
}

func (s *Store) listCustomerInvoices(ctx context.Context, email, status string, limit, offset int) (customerInvoices, error) {
	out := customerInvoices{Invoices: []Invoice{}}
	if ctx == nil || ctx.Err() != nil {
		return out, errCustomerStoreUnavailable
	}
	email = normalizeEmail(email)
	if email == "" {
		return out, nil
	}

	if s.pg != nil {
		tx, err := s.pg.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return out, errCustomerStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		account, err := customerAccountByEmailQuery(ctx, tx, email)
		if err != nil {
			return out, err
		}
		if account == nil {
			if err := tx.Commit(ctx); err != nil {
				return out, errCustomerStoreUnavailable
			}
			return out, nil
		}
		rows, err := tx.Query(ctx, `SELECT id,account_id,amount_paisa,status,kind,
			COALESCE(period_start,created_at),COALESCE(period_end,created_at),created_at,paid_at
			FROM invoices WHERE account_id=$1 AND ($2='' OR status=$2)
			ORDER BY created_at DESC,id DESC LIMIT $3 OFFSET $4`, account.ID, status, limit+1, offset)
		if err != nil {
			return out, errCustomerStoreUnavailable
		}
		for rows.Next() {
			var inv Invoice
			if err := rows.Scan(&inv.ID, &inv.AccountID, &inv.AmountPaisa, &inv.Status, &inv.Kind, &inv.PeriodStart, &inv.PeriodEnd, &inv.CreatedAt, &inv.PaidAt); err != nil {
				rows.Close()
				return out, errCustomerStoreUnavailable
			}
			if inv.ID == "" || inv.AccountID != account.ID {
				rows.Close()
				return out, errCustomerStoreUnavailable
			}
			out.Invoices = append(out.Invoices, inv)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return out, errCustomerStoreUnavailable
		}
		rows.Close()
		if ctx.Err() != nil {
			return out, errCustomerStoreUnavailable
		}
		if len(out.Invoices) > limit {
			out.HasMore = true
			out.Invoices = out.Invoices[:limit]
		}
		if err := tx.Commit(ctx); err != nil {
			return customerInvoices{Invoices: []Invoice{}}, errCustomerStoreUnavailable
		}
		return out, nil
	}

	account, err := s.customerAccountByEmail(ctx, email)
	if err != nil {
		return out, err
	}
	if account == nil {
		return out, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return out, errCustomerStoreUnavailable
	}
	for _, inv := range s.Invoices {
		if inv == nil {
			return out, errCustomerStoreUnavailable
		}
		if inv.AccountID != account.ID || (status != "" && inv.Status != status) {
			continue
		}
		if inv.ID == "" {
			return out, errCustomerStoreUnavailable
		}
		out.Invoices = append(out.Invoices, *inv)
	}
	sort.Slice(out.Invoices, func(i, j int) bool {
		if out.Invoices[i].CreatedAt.Equal(out.Invoices[j].CreatedAt) {
			return out.Invoices[i].ID > out.Invoices[j].ID
		}
		return out.Invoices[i].CreatedAt.After(out.Invoices[j].CreatedAt)
	})
	if offset >= len(out.Invoices) {
		return out, nil
	}
	out.Invoices = out.Invoices[offset:]
	if len(out.Invoices) > limit {
		out.HasMore = true
		out.Invoices = out.Invoices[:limit]
	}
	return out, nil
}

const planChangeCols = "id,account_id,from_plan,to_plan,quoted_monthly_paisa,status,created_at,resolved_at,resolution"

type customerPlanQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func customerSubscriptionByAccountQuery(ctx context.Context, q customerPlanQueryer, accountID string, forUpdate bool) (*Subscription, error) {
	if ctx == nil || ctx.Err() != nil || accountID == "" {
		return nil, errCustomerStoreUnavailable
	}
	query := `SELECT id,account_id,status,COALESCE(plan_id,'growth'),sendqon_addon,monthly_paisa,trial_ends_at,current_period_end
		FROM subscriptions WHERE account_id=$1 ORDER BY id LIMIT 2`
	if forUpdate {
		query += " FOR UPDATE"
	}
	rows, err := q.Query(ctx, query, accountID)
	if err != nil {
		return nil, errCustomerStoreUnavailable
	}
	defer rows.Close()
	if !rows.Next() {
		if rows.Err() != nil {
			return nil, errCustomerStoreUnavailable
		}
		return nil, errCustomerStoreUnavailable
	}
	sub := &Subscription{}
	if err := rows.Scan(&sub.ID, &sub.AccountID, &sub.Status, &sub.PlanID, &sub.SendqonAddon, &sub.MonthlyPaisa, &sub.TrialEndsAt, &sub.CurrentPeriodEnd); err != nil {
		return nil, errCustomerStoreUnavailable
	}
	if sub.ID == "" || sub.AccountID != accountID || rows.Next() || rows.Err() != nil {
		return nil, errCustomerStoreUnavailable
	}
	return sub, nil
}

func customerSubscriptionByAccountJSONLocked(s *Store, accountID string) (*Subscription, error) {
	if accountID == "" {
		return nil, errCustomerStoreUnavailable
	}
	var found *Subscription
	for _, candidate := range s.Subs {
		if candidate == nil {
			return nil, errCustomerStoreUnavailable
		}
		if candidate.AccountID != accountID {
			continue
		}
		if found != nil || candidate.ID == "" {
			return nil, errCustomerStoreUnavailable
		}
		copy := *candidate
		found = &copy
	}
	if found == nil {
		return nil, errCustomerStoreUnavailable
	}
	return found, nil
}

func pendingPlanChangeQuery(ctx context.Context, q customerPlanQueryer, accountID string, forUpdate bool) (*PlanChangeRequest, error) {
	query := "SELECT " + planChangeCols + " FROM customer_plan_changes WHERE account_id=$1 AND status='pending' ORDER BY created_at DESC,id DESC LIMIT 2"
	if forUpdate {
		query += " FOR UPDATE"
	}
	rows, err := q.Query(ctx, query, accountID)
	if err != nil {
		return nil, errCustomerStoreUnavailable
	}
	defer rows.Close()
	if !rows.Next() {
		if rows.Err() != nil {
			return nil, errCustomerStoreUnavailable
		}
		return nil, nil
	}
	p, err := scanPlanChange(rows)
	if err != nil || p.ID == "" || p.AccountID != accountID || rows.Next() || rows.Err() != nil {
		return nil, errCustomerStoreUnavailable
	}
	return &p, nil
}

func pendingPlanChangeJSONLocked(s *Store, accountID string) (*PlanChangeRequest, error) {
	var found *PlanChangeRequest
	for _, candidate := range s.PlanChanges {
		if candidate == nil {
			return nil, errCustomerStoreUnavailable
		}
		if candidate.AccountID != accountID || candidate.Status != "pending" {
			continue
		}
		if found != nil || candidate.ID == "" {
			return nil, errCustomerStoreUnavailable
		}
		copy := *candidate
		found = &copy
	}
	return found, nil
}

type planChangeScanner interface{ Scan(...any) error }

func scanPlanChange(row planChangeScanner) (PlanChangeRequest, error) {
	var p PlanChangeRequest
	err := row.Scan(&p.ID, &p.AccountID, &p.FromPlan, &p.ToPlan, &p.QuotedMonthlyPaisa, &p.Status, &p.CreatedAt, &p.ResolvedAt, &p.Resolution)
	return p, err
}

// A request is NOT an activation, invoice, entitlement, or payment. Until
// pricing/proration and POS provisioning are ratified, no approve route exists.
func (s *Store) requestPlanChange(ctx context.Context, email, to string, now time.Time) (PlanChangeRequest, bool, error) {
	email = normalizeEmail(email)
	to = strings.ToLower(strings.TrimSpace(to))
	plan, err := PlanByID(to)
	if err != nil || to == "" {
		return PlanChangeRequest{}, false, errPlanNotUpgrade
	}
	if ctx == nil || ctx.Err() != nil {
		return PlanChangeRequest{}, false, errCustomerStoreUnavailable
	}
	makeRequest := func(account, from string) (PlanChangeRequest, error) {
		old, err := PlanByID(from)
		if err != nil || plan.MonthlyPaisa <= old.MonthlyPaisa {
			return PlanChangeRequest{}, errPlanNotUpgrade
		}
		return PlanChangeRequest{ID: newID(), AccountID: account, FromPlan: old.ID, ToPlan: plan.ID, QuotedMonthlyPaisa: plan.MonthlyPaisa, Status: "pending", CreatedAt: now.UTC()}, nil
	}
	if s.pg != nil {
		tx, err := s.pg.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return PlanChangeRequest{}, false, errCustomerStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		account, err := customerAccountByEmailQuery(ctx, tx, email)
		if err != nil {
			return PlanChangeRequest{}, false, err
		}
		if account == nil {
			return PlanChangeRequest{}, false, errCustomerNotFound
		}
		var lockedID string
		if err := tx.QueryRow(ctx, "SELECT id FROM accounts WHERE id=$1 FOR UPDATE", account.ID).Scan(&lockedID); err != nil || lockedID != account.ID {
			return PlanChangeRequest{}, false, errCustomerStoreUnavailable
		}
		sub, err := customerSubscriptionByAccountQuery(ctx, tx, account.ID, true)
		if err != nil {
			return PlanChangeRequest{}, false, err
		}
		current, err := pendingPlanChangeQuery(ctx, tx, account.ID, true)
		if err != nil {
			return PlanChangeRequest{}, false, err
		}
		if current != nil {
			if current.ToPlan != to {
				return PlanChangeRequest{}, false, errPlanPending
			}
			if err := tx.Commit(ctx); err != nil {
				return PlanChangeRequest{}, false, errCustomerStoreUnavailable
			}
			return *current, false, nil
		}
		p, err := makeRequest(account.ID, sub.PlanID)
		if err != nil {
			return p, false, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO customer_plan_changes(id,account_id,from_plan,to_plan,quoted_monthly_paisa,status,created_at)
			VALUES($1,$2,$3,$4,$5,$6,$7)`, p.ID, p.AccountID, p.FromPlan, p.ToPlan, p.QuotedMonthlyPaisa, p.Status, p.CreatedAt); err != nil {
			return p, false, errCustomerStoreUnavailable
		}
		if err := tx.Commit(ctx); err != nil {
			return p, false, errCustomerStoreUnavailable
		}
		return p, true, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	account, err := customerAccountByEmailJSONLocked(s, email)
	if err != nil {
		return PlanChangeRequest{}, false, err
	}
	if account == nil {
		return PlanChangeRequest{}, false, errCustomerNotFound
	}
	sub, err := customerSubscriptionByAccountJSONLocked(s, account.ID)
	if err != nil {
		return PlanChangeRequest{}, false, err
	}
	current, err := pendingPlanChangeJSONLocked(s, account.ID)
	if err != nil {
		return PlanChangeRequest{}, false, err
	}
	if current != nil {
		if current.ToPlan != to {
			return PlanChangeRequest{}, false, errPlanPending
		}
		return *current, false, nil
	}
	p, err := makeRequest(account.ID, sub.PlanID)
	if err != nil {
		return p, false, err
	}
	if s.PlanChanges == nil {
		s.PlanChanges = map[string]*PlanChangeRequest{}
	}
	s.PlanChanges[p.ID] = &p
	if err := s.save(); err != nil {
		delete(s.PlanChanges, p.ID)
		return p, false, errCustomerStoreUnavailable
	}
	return p, true, nil
}

func (s *Store) listPlanChanges(ctx context.Context, email string, admin bool, limit, offset int) ([]PlanChangeRequest, error) {
	out := []PlanChangeRequest{}
	email = normalizeEmail(email)
	if ctx == nil || ctx.Err() != nil {
		return nil, errCustomerStoreUnavailable
	}
	if s.pg != nil {
		if admin {
			rows, err := s.pg.Query(ctx, "SELECT "+strings.ReplaceAll(planChangeCols, ",", ",p.")+" FROM customer_plan_changes p WHERE p.status='pending' ORDER BY p.created_at DESC,p.id DESC LIMIT $1 OFFSET $2", limit, offset)
			if err != nil {
				return nil, errCustomerStoreUnavailable
			}
			defer rows.Close()
			for rows.Next() {
				p, err := scanPlanChange(rows)
				if err != nil {
					return nil, errCustomerStoreUnavailable
				}
				out = append(out, p)
			}
			if rows.Err() != nil {
				return nil, errCustomerStoreUnavailable
			}
			return out, nil
		}
		tx, err := s.pg.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return nil, errCustomerStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		account, err := customerAccountByEmailQuery(ctx, tx, email)
		if err != nil {
			return nil, err
		}
		if account == nil {
			if err := tx.Commit(ctx); err != nil {
				return nil, errCustomerStoreUnavailable
			}
			return out, nil
		}
		rows, err := tx.Query(ctx, "SELECT "+planChangeCols+" FROM customer_plan_changes WHERE account_id=$1 ORDER BY created_at DESC,id DESC LIMIT $2 OFFSET $3", account.ID, limit, offset)
		if err != nil {
			return nil, errCustomerStoreUnavailable
		}
		for rows.Next() {
			p, err := scanPlanChange(rows)
			if err != nil || p.AccountID != account.ID || p.ID == "" {
				rows.Close()
				return nil, errCustomerStoreUnavailable
			}
			out = append(out, p)
		}
		if rows.Err() != nil {
			rows.Close()
			return nil, errCustomerStoreUnavailable
		}
		rows.Close()
		if err := tx.Commit(ctx); err != nil {
			return nil, errCustomerStoreUnavailable
		}
		return out, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	accountID := ""
	if !admin {
		account, err := customerAccountByEmailJSONLocked(s, email)
		if err != nil {
			return nil, err
		}
		if account == nil {
			return out, nil
		}
		accountID = account.ID
	}
	for _, p := range s.PlanChanges {
		if p == nil {
			return nil, errCustomerStoreUnavailable
		}
		if admin {
			if p.Status == "pending" {
				out = append(out, *p)
			}
		} else if p.AccountID == accountID {
			out = append(out, *p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID > out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	if offset >= len(out) {
		return []PlanChangeRequest{}, nil
	}
	out = out[offset:]
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *Store) resolvePlanChange(ctx context.Context, email, id, status, reason string, admin bool, now time.Time) (PlanChangeRequest, error) {
	if ctx == nil || ctx.Err() != nil {
		return PlanChangeRequest{}, errCustomerStoreUnavailable
	}
	if s.pg != nil {
		tx, err := s.pg.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return PlanChangeRequest{}, errCustomerStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		accountID := ""
		if !admin {
			account, err := customerAccountByEmailQuery(ctx, tx, email)
			if err != nil {
				return PlanChangeRequest{}, err
			}
			if account == nil {
				return PlanChangeRequest{}, errPlanRequestNotFound
			}
			accountID = account.ID
		}
		var p PlanChangeRequest
		var row pgx.Row
		if admin {
			row = tx.QueryRow(ctx, "UPDATE customer_plan_changes SET status=$2,resolution=$3,resolved_at=$4 WHERE id=$1 AND status='pending' RETURNING "+planChangeCols, id, status, reason, now.UTC())
		} else {
			row = tx.QueryRow(ctx, "UPDATE customer_plan_changes SET status=$3,resolution=$4,resolved_at=$5 WHERE id=$1 AND account_id=$2 AND status='pending' RETURNING "+planChangeCols, id, accountID, status, reason, now.UTC())
		}
		if err := row.Scan(&p.ID, &p.AccountID, &p.FromPlan, &p.ToPlan, &p.QuotedMonthlyPaisa, &p.Status, &p.CreatedAt, &p.ResolvedAt, &p.Resolution); errors.Is(err, pgx.ErrNoRows) {
			return PlanChangeRequest{}, errPlanRequestNotFound
		} else if err != nil {
			return PlanChangeRequest{}, errCustomerStoreUnavailable
		}
		if err := tx.Commit(ctx); err != nil {
			return PlanChangeRequest{}, errCustomerStoreUnavailable
		}
		return p, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	accountID := ""
	if !admin {
		account, err := customerAccountByEmailJSONLocked(s, normalizeEmail(email))
		if err != nil {
			return PlanChangeRequest{}, err
		}
		if account == nil {
			return PlanChangeRequest{}, errPlanRequestNotFound
		}
		accountID = account.ID
	}
	p := s.PlanChanges[id]
	if p == nil || p.Status != "pending" || (!admin && p.AccountID != accountID) {
		return PlanChangeRequest{}, errPlanRequestNotFound
	}
	before := *p
	t := now.UTC()
	p.Status, p.Resolution, p.ResolvedAt = status, reason, &t
	if err := s.save(); err != nil {
		*p = before
		return PlanChangeRequest{}, errCustomerStoreUnavailable
	}
	return *p, nil
}

func customerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errCustomerNotFound), errors.Is(err, errPlanRequestNotFound):
		writeJSON(w, 404, map[string]string{"error": err.Error()})
	case errors.Is(err, errPlanNotUpgrade):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case errors.Is(err, errPlanPending):
		writeJSON(w, 409, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, 503, map[string]string{"error": "Customer service unavailable. Please retry."})
	}
}

func registerCustomerRoutes(mux *http.ServeMux, s *Store, auth *authService) {
	require := func(next func(http.ResponseWriter, *http.Request, *session)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			sess, lookupErr := auth.sessionFromRequestResult(r)
			if errors.Is(lookupErr, errAuthStoreUnavailable) {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Session service unavailable. Please retry."})
				return
			}
			if sess == nil {
				writeJSON(w, 401, map[string]string{"error": "Login required"})
				return
			}
			next(w, r, sess)
		}
	}
	mux.HandleFunc("GET /api/v1/customer/invoices", require(func(w http.ResponseWriter, r *http.Request, sess *session) {
		limit, offset, ok := customerPage(r)
		status := r.URL.Query().Get("status")
		if !ok || (status != "" && status != "paid" && status != "unpaid" && status != "void") {
			writeJSON(w, 400, map[string]string{"error": "Invalid pagination or invoice status"})
			return
		}
		out, err := s.listCustomerInvoices(r.Context(), sess.Email, status, limit, offset)
		if err != nil {
			customerError(w, err)
			return
		}
		writeJSON(w, 200, out)
	}))
	mux.HandleFunc("GET /api/v1/customer/invoices/{id}/statement", require(s.handleCustomerInvoiceStatement))
	mux.HandleFunc("GET /api/v1/customer/plan-change", require(func(w http.ResponseWriter, r *http.Request, sess *session) {
		limit, offset, ok := customerPage(r)
		if !ok {
			writeJSON(w, 400, map[string]string{"error": "Invalid pagination"})
			return
		}
		list, err := s.listPlanChanges(r.Context(), sess.Email, false, limit, offset)
		if err != nil {
			customerError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"requests": list})
	}))
	rl := newRateLimiter(10, time.Hour)
	mux.HandleFunc("POST /api/v1/customer/plan-change", require(func(w http.ResponseWriter, r *http.Request, sess *session) {
		if !rl.allow(sess.Email) {
			writeJSON(w, 429, map[string]string{"error": "Too many requests. Please try again later."})
			return
		}
		var in struct {
			PlanID string `json:"plan_id"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil {
			writeJSON(w, 400, map[string]string{"error": "Invalid request"})
			return
		}
		p, created, err := s.requestPlanChange(r.Context(), sess.Email, in.PlanID, auth.now())
		if err != nil {
			customerError(w, err)
			return
		}
		code := 200
		if created {
			code = 201
			s.auditAuthBestEffort(sess.Email, "plan_change", "requested", auth.now())
		}
		writeJSON(w, code, map[string]any{"request": p})
	}))
	mux.HandleFunc("POST /api/v1/customer/plan-change/{id}/withdraw", require(func(w http.ResponseWriter, r *http.Request, sess *session) {
		p, err := s.resolvePlanChange(r.Context(), sess.Email, r.PathValue("id"), "withdrawn", "Withdrawn by customer", false, auth.now())
		if err != nil {
			customerError(w, err)
			return
		}
		s.auditAuthBestEffort(sess.Email, "plan_change", "withdrawn", auth.now())
		writeJSON(w, 200, map[string]any{"request": p})
	}))
}

func registerPlanReviewRoutes(mux *http.ServeMux, s *Store, admin func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /api/v1/admin/plan-changes", admin(func(w http.ResponseWriter, r *http.Request) {
		limit, offset, ok := customerPage(r)
		if !ok {
			writeJSON(w, 400, map[string]string{"error": "Invalid pagination"})
			return
		}
		list, err := s.listPlanChanges(r.Context(), "", true, limit, offset)
		if err != nil {
			customerError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"requests": list})
	}))
	mux.HandleFunc("POST /api/v1/admin/plan-changes/{id}/decline", admin(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Reason string `json:"reason"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil {
			writeJSON(w, 400, map[string]string{"error": "Invalid request"})
			return
		}
		reason := strings.TrimSpace(in.Reason)
		if reason == "" || len(reason) > 500 {
			writeJSON(w, 400, map[string]string{"error": "Enter a reason of at most 500 characters"})
			return
		}
		p, err := s.resolvePlanChange(r.Context(), "", r.PathValue("id"), "declined", reason, true, time.Now().UTC())
		if err != nil {
			customerError(w, err)
			return
		}
		s.auditAuthBestEffort(MasterAdminEmail, "plan_change", "declined", time.Now())
		writeJSON(w, 200, map[string]any{"request": p})
	}))
}
