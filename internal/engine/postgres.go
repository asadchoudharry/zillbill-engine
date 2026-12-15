package engine

// Postgres store (ZB-1 hardening): production persistence for zillbill.com.
// The JSON file store remains only as a dev/test fallback when
// ZILLBILL_DATABASE_URL is unset; when a DSN is configured the engine fails
// fast if Postgres is unreachable — it never silently falls back to JSON,
// because split data would be worse than a loud startup failure.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type pgPool = *pgxpool.Pool

const pgSchema = `
CREATE TABLE IF NOT EXISTS accounts (
	id            TEXT PRIMARY KEY,
	email         TEXT NOT NULL UNIQUE,
	restaurant_name TEXT NOT NULL,
	slug          TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	created_at    TIMESTAMPTZ NOT NULL
);
CREATE TABLE IF NOT EXISTS subscriptions (
	id                 TEXT PRIMARY KEY,
	account_id         TEXT NOT NULL REFERENCES accounts(id),
	status             TEXT NOT NULL,
	sendqon_addon      BOOLEAN NOT NULL DEFAULT FALSE,
	monthly_paisa      BIGINT NOT NULL,
	trial_ends_at      TIMESTAMPTZ NOT NULL,
	current_period_end TIMESTAMPTZ NOT NULL,
	created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS invoices (
	id           TEXT PRIMARY KEY,
	account_id   TEXT NOT NULL REFERENCES accounts(id),
	amount_paisa BIGINT NOT NULL,
	status       TEXT NOT NULL,
	created_at   TIMESTAMPTZ NOT NULL,
	paid_at      TIMESTAMPTZ
);
CREATE TABLE IF NOT EXISTS tenants (
	id          TEXT PRIMARY KEY,
	account_id  TEXT NOT NULL REFERENCES accounts(id),
	slug        TEXT NOT NULL UNIQUE,
	status      TEXT NOT NULL,
	branch_name TEXT NOT NULL,
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS demo_requests (
	id              TEXT PRIMARY KEY,
	full_name       TEXT NOT NULL,
	business_email  TEXT NOT NULL,
	phone           TEXT NOT NULL,
	restaurant_name TEXT NOT NULL,
	business_type   TEXT NOT NULL DEFAULT '',
	locations       INT NOT NULL CHECK (locations >= 1),
	country         TEXT NOT NULL DEFAULT '',
	message         TEXT NOT NULL DEFAULT '',
	status          TEXT NOT NULL DEFAULT 'new',
	created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS demo_requests_created_idx ON demo_requests(created_at);
CREATE INDEX IF NOT EXISTS subscriptions_account_idx ON subscriptions(account_id);
CREATE INDEX IF NOT EXISTS invoices_account_idx ON invoices(account_id);
CREATE INDEX IF NOT EXISTS tenants_account_idx ON tenants(account_id);
-- ZB-5: onboarding details, invoice kind/period, reminder queue.
ALTER TABLE accounts ADD COLUMN IF NOT EXISTS owner_name TEXT NOT NULL DEFAULT '';
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS tables_count INT NOT NULL DEFAULT 0;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS menu_items JSONB NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS staff_pin_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS plan_id TEXT NOT NULL DEFAULT 'growth';
ALTER TABLE invoices ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'initial';
ALTER TABLE invoices ADD COLUMN IF NOT EXISTS period_start TIMESTAMPTZ;
ALTER TABLE invoices ADD COLUMN IF NOT EXISTS period_end TIMESTAMPTZ;
CREATE UNIQUE INDEX IF NOT EXISTS invoices_renewal_once_idx
	ON invoices(account_id, period_end) WHERE kind = 'renewal';
CREATE TABLE IF NOT EXISTS reminders (
	id          TEXT PRIMARY KEY,
	account_id  TEXT NOT NULL REFERENCES accounts(id),
	invoice_id  TEXT NOT NULL DEFAULT '',
	kind        TEXT NOT NULL,
	dedupe_key  TEXT NOT NULL UNIQUE,
	status      TEXT NOT NULL DEFAULT 'queued',
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS reminders_status_idx ON reminders(status);
ALTER TABLE reminders ADD COLUMN IF NOT EXISTS attempt_count INT NOT NULL DEFAULT 0;
ALTER TABLE reminders ADD COLUMN IF NOT EXISTS last_attempt_at TIMESTAMPTZ;
ALTER TABLE reminders ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMPTZ;
ALTER TABLE reminders ADD COLUMN IF NOT EXISTS sent_at TIMESTAMPTZ;
ALTER TABLE reminders ADD COLUMN IF NOT EXISTS last_outcome TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS reminders_dispatch_idx ON reminders(status,next_attempt_at,created_at,id);
-- Own hosted login identities (2026-12-14). Tenant accounts stay in
-- accounts; onboarding links them by email after signup.
CREATE TABLE IF NOT EXISTS auth_users (
	id              TEXT PRIMARY KEY,
	email           TEXT NOT NULL UNIQUE,
	name            TEXT NOT NULL,
	phone           TEXT NOT NULL DEFAULT '',
	password_hash   TEXT NOT NULL,
	failed_attempts INT NOT NULL DEFAULT 0,
	locked_until    TIMESTAMPTZ,
	created_at      TIMESTAMPTZ NOT NULL
);
ALTER TABLE auth_users ADD COLUMN IF NOT EXISTS email_verified BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE auth_users ADD COLUMN IF NOT EXISTS provider TEXT NOT NULL DEFAULT 'local';
CREATE TABLE IF NOT EXISTS auth_sessions (
	id_hash TEXT PRIMARY KEY,
	email TEXT NOT NULL,
	name TEXT NOT NULL,
	master_admin BOOLEAN NOT NULL DEFAULT FALSE,
	expires_at TIMESTAMPTZ NOT NULL
);
ALTER TABLE auth_sessions ADD COLUMN IF NOT EXISTS subject TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS auth_sessions_email_idx ON auth_sessions(email);
CREATE INDEX IF NOT EXISTS auth_sessions_expiry_idx ON auth_sessions(expires_at);
ALTER TABLE auth_sessions ADD COLUMN IF NOT EXISTS session_id TEXT NOT NULL DEFAULT '';
ALTER TABLE auth_sessions ADD COLUMN IF NOT EXISTS created_at TIMESTAMPTZ NOT NULL DEFAULT now();
ALTER TABLE auth_sessions ADD COLUMN IF NOT EXISTS last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now();
ALTER TABLE auth_sessions ADD COLUMN IF NOT EXISTS device_label TEXT NOT NULL DEFAULT 'Previously signed-in device';
UPDATE auth_sessions SET session_id=substr(md5(id_hash),1,24) WHERE session_id='';
CREATE UNIQUE INDEX IF NOT EXISTS auth_sessions_session_id_idx ON auth_sessions(session_id);
CREATE TABLE IF NOT EXISTS customer_profiles (
	email TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	phone TEXT NOT NULL DEFAULT '',
	updated_at TIMESTAMPTZ NOT NULL
);
CREATE TABLE IF NOT EXISTS auth_tokens (
	email TEXT NOT NULL REFERENCES auth_users(email) ON DELETE CASCADE,
	purpose TEXT NOT NULL CHECK (purpose IN ('reset','verify')),
	token_hash TEXT NOT NULL UNIQUE,
	expires_at TIMESTAMPTZ NOT NULL,
	PRIMARY KEY(email,purpose)
);
CREATE TABLE IF NOT EXISTS auth_audit (
	id TEXT PRIMARY KEY,
	email TEXT NOT NULL,
	action TEXT NOT NULL,
	outcome TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS auth_audit_created_idx ON auth_audit(created_at DESC);
CREATE TABLE IF NOT EXISTS customer_plan_changes (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts(id),
	from_plan TEXT NOT NULL,
	to_plan TEXT NOT NULL,
	quoted_monthly_paisa BIGINT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('pending','withdrawn','declined')),
	created_at TIMESTAMPTZ NOT NULL,
	resolved_at TIMESTAMPTZ,
	resolution TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS customer_plan_changes_pending_idx
	ON customer_plan_changes(account_id) WHERE status='pending';
CREATE INDEX IF NOT EXISTS customer_plan_changes_created_idx
	ON customer_plan_changes(created_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS customer_invoices_history_idx
	ON invoices(account_id,created_at DESC,id DESC);
`

// NewPostgresStore connects, pings and applies idempotent migrations.
func NewPostgresStore(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = 5
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	if _, err := pool.Exec(ctx, pgSchema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate postgres: %w", err)
	}
	return &Store{pg: pool, Accounts: map[string]*Account{}, Subs: map[string]*Subscription{}, Invoices: map[string]*Invoice{}, Tenants: map[string]*Tenant{}, DemoRequests: map[string]*DemoRequest{}, Reminders: map[string]*Reminder{}, AuthUsers: map[string]*AuthUser{}, Sessions: map[string]*StoredSession{}, CustomerProfiles: map[string]*CustomerProfile{}}, nil
}

// Close releases the Postgres pool (no-op for the JSON store).
func (s *Store) Close() {
	if s.pg != nil {
		s.pg.Close()
	}
}

// IsPostgres reports whether this store is backed by Postgres.
func (s *Store) IsPostgres() bool { return s.pg != nil }

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (s *Store) signupPG(email, password, restaurant string, plan Plan, sendqon bool, ob Onboarding, now time.Time) (*Account, *Subscription, *Tenant, *Invoice, error) {
	ctx := context.Background()
	tx, err := s.pg.Begin(ctx)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	defer tx.Rollback(ctx)

	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM accounts WHERE email=$1)`, email).Scan(&exists); err != nil {
		return nil, nil, nil, nil, err
	}
	if exists {
		return nil, nil, nil, nil, errors.New("account already exists")
	}
	slug := Slugify(restaurant)
	if slug == "" {
		return nil, nil, nil, nil, errors.New("invalid restaurant name")
	}
	base := slug
	for i := 2; ; i++ {
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tenants WHERE slug=$1)`, slug).Scan(&taken); err != nil {
			return nil, nil, nil, nil, err
		}
		if !taken && !IsReservedSlug(slug) {
			break
		}
		slug = fmt.Sprintf("%s-%d", base, i)
	}
	pwHash, err := hashPassword(password)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	pinHash := ""
	if ob.StaffPIN != "" {
		if pinHash, err = hashPassword(ob.StaffPIN); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	branch := ob.BranchName
	if branch == "" {
		branch = "Main Branch"
	}
	menuJSON, err := json.Marshal(ob.MenuItems)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if ob.MenuItems == nil {
		menuJSON = []byte("[]")
	}
	acc := &Account{ID: newID(), Email: email, OwnerName: ob.OwnerName, Restaurant: restaurant, Slug: slug, PasswordHash: pwHash, CreatedAt: now}
	// Sendqon is an integration only (owner correction 2026-12-14): its
	// pricing lives on Sendqon's own website and is never part of a
	// Zill Bill invoice. The opt-in flag is recorded, the amount is not.
	monthly := plan.MonthlyPaisa
	sub := &Subscription{ID: newID(), AccountID: acc.ID, Status: "trial", PlanID: plan.ID, SendqonAddon: sendqon, MonthlyPaisa: monthly, TrialEndsAt: now.AddDate(0, 0, TrialDays), CurrentPeriodEnd: now.AddDate(0, 0, TrialDays)}
	ten := &Tenant{ID: newID(), AccountID: acc.ID, Slug: slug, Status: "provisioned", Branch: branch, TablesCount: ob.TablesCount, MenuItems: ob.MenuItems, StaffPINHash: pinHash}
	inv := &Invoice{ID: newID(), AccountID: acc.ID, AmountPaisa: monthly, Status: "unpaid", Kind: "initial", PeriodStart: now, PeriodEnd: sub.TrialEndsAt, CreatedAt: now}

	steps := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO accounts(id,email,owner_name,restaurant_name,slug,password_hash,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`,
			[]any{acc.ID, acc.Email, acc.OwnerName, acc.Restaurant, acc.Slug, acc.PasswordHash, acc.CreatedAt}},
		{`INSERT INTO subscriptions(id,account_id,status,plan_id,sendqon_addon,monthly_paisa,trial_ends_at,current_period_end) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
			[]any{sub.ID, sub.AccountID, sub.Status, sub.PlanID, sub.SendqonAddon, sub.MonthlyPaisa, sub.TrialEndsAt, sub.CurrentPeriodEnd}},
		{`INSERT INTO tenants(id,account_id,slug,status,branch_name,tables_count,menu_items,staff_pin_hash) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
			[]any{ten.ID, ten.AccountID, ten.Slug, ten.Status, ten.Branch, ten.TablesCount, menuJSON, ten.StaffPINHash}},
		{`INSERT INTO invoices(id,account_id,amount_paisa,status,kind,period_start,period_end,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
			[]any{inv.ID, inv.AccountID, inv.AmountPaisa, inv.Status, inv.Kind, inv.PeriodStart, inv.PeriodEnd, inv.CreatedAt}},
	}
	for _, st := range steps {
		if _, err := tx.Exec(ctx, st.sql, st.args...); err != nil {
			if isUniqueViolation(err) {
				return nil, nil, nil, nil, errors.New("account already exists")
			}
			return nil, nil, nil, nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		if isUniqueViolation(err) {
			return nil, nil, nil, nil, errors.New("account already exists")
		}
		return nil, nil, nil, nil, err
	}
	return acc, sub, ten, inv, nil
}

func (s *Store) authenticatePG(email, password string) (*Account, error) {
	ctx := context.Background()
	acc := &Account{}
	err := s.pg.QueryRow(ctx,
		`SELECT id,email,owner_name,restaurant_name,slug,password_hash,created_at FROM accounts WHERE email=$1`,
		strings.ToLower(strings.TrimSpace(email))).
		Scan(&acc.ID, &acc.Email, &acc.OwnerName, &acc.Restaurant, &acc.Slug, &acc.PasswordHash, &acc.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errors.New("invalid credentials")
	}
	if err != nil {
		return nil, err
	}
	ok, legacy := verifyPassword(acc.PasswordHash, password)
	if !ok {
		return nil, errors.New("invalid credentials")
	}
	if legacy {
		if upgraded, err := hashPassword(password); err == nil {
			_, _ = s.pg.Exec(ctx, `UPDATE accounts SET password_hash=$1 WHERE id=$2`, upgraded, acc.ID)
			acc.PasswordHash = upgraded
		}
	}
	return acc, nil
}

func (s *Store) markInvoicePaidPG(invoiceID string, now time.Time) (*Invoice, error) {
	ctx := context.Background()
	tx, err := s.pg.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	inv := &Invoice{}
	err = tx.QueryRow(ctx,
		`SELECT id,account_id,amount_paisa,status,created_at,paid_at FROM invoices WHERE id=$1 FOR UPDATE`, invoiceID).
		Scan(&inv.ID, &inv.AccountID, &inv.AmountPaisa, &inv.Status, &inv.CreatedAt, &inv.PaidAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errors.New("invoice not found")
	}
	if err != nil {
		return nil, err
	}
	if inv.Status == "paid" {
		return inv, nil // idempotent
	}
	if _, err := tx.Exec(ctx, `UPDATE invoices SET status='paid', paid_at=$1 WHERE id=$2`, now, inv.ID); err != nil {
		return nil, err
	}
	// Extend from the later of now / current period end (expired restarts
	// from now), activate, and unsuspend the tenant.
	if _, err := tx.Exec(ctx,
		`UPDATE subscriptions SET status='active',
		   current_period_end = (CASE WHEN status='expired' OR current_period_end < $1
		                              THEN $1 ELSE current_period_end END) + interval '1 month'
		 WHERE account_id=$2`,
		now, inv.AccountID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE tenants SET status='provisioned' WHERE account_id=$1`, inv.AccountID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	inv.Status = "paid"
	inv.PaidAt = &now
	return inv, nil
}

// runBillingPG mirrors Store.RunBilling on Postgres. The partial unique
// index invoices_renewal_once_idx and reminders.dedupe_key make every step
// idempotent even under concurrent runs.
func (s *Store) runBillingPG(now time.Time) BillingResult {
	ctx := context.Background()
	var res BillingResult
	queue := func(accountID, invoiceID, kind string, periodEnd time.Time) {
		key := fmt.Sprintf("%s|%s|%s", accountID, kind, periodEnd.UTC().Format(time.RFC3339))
		tag, err := s.pg.Exec(ctx,
			`INSERT INTO reminders(id,account_id,invoice_id,kind,dedupe_key,status,created_at)
			 VALUES($1,$2,$3,$4,$5,'queued',$6) ON CONFLICT (dedupe_key) DO NOTHING`,
			newID(), accountID, invoiceID, kind, key, now)
		if err == nil && tag.RowsAffected() == 1 {
			res.RemindersQueued++
		}
	}
	// Pre-expiry reminders inside the last 24 hours.
	rows, err := s.pg.Query(ctx,
		`SELECT account_id,status,current_period_end FROM subscriptions
		 WHERE status IN ('trial','active') AND current_period_end > $1
		   AND current_period_end <= $2`, now, now.Add(24*time.Hour))
	if err == nil {
		type due struct {
			account, status string
			end             time.Time
		}
		var dues []due
		for rows.Next() {
			var d due
			if rows.Scan(&d.account, &d.status, &d.end) == nil {
				dues = append(dues, d)
			}
		}
		rows.Close()
		for _, d := range dues {
			kind := "period_ending"
			if d.status == "trial" {
				kind = "trial_ending"
			}
			queue(d.account, "", kind, d.end)
		}
	}
	// Expire + suspend + renewal invoice, one subscription at a time.
	rows, err = s.pg.Query(ctx,
		`SELECT id,account_id,monthly_paisa,current_period_end FROM subscriptions
		 WHERE status IN ('trial','active') AND current_period_end <= $1`, now)
	if err != nil {
		return res
	}
	type exp struct {
		id, account string
		monthly     int64
		end         time.Time
	}
	var exps []exp
	for rows.Next() {
		var e exp
		if rows.Scan(&e.id, &e.account, &e.monthly, &e.end) == nil {
			exps = append(exps, e)
		}
	}
	rows.Close()
	for _, e := range exps {
		tag, err := s.pg.Exec(ctx,
			`UPDATE subscriptions SET status='expired' WHERE id=$1 AND status IN ('trial','active')`, e.id)
		if err != nil || tag.RowsAffected() == 0 {
			continue
		}
		res.Expired++
		if tag, err := s.pg.Exec(ctx,
			`UPDATE tenants SET status='suspended' WHERE account_id=$1 AND status <> 'suspended'`, e.account); err == nil {
			res.TenantsSuspended += int(tag.RowsAffected())
		}
		invID := newID()
		tag, err = s.pg.Exec(ctx,
			`INSERT INTO invoices(id,account_id,amount_paisa,status,kind,period_start,period_end,created_at)
			 VALUES($1,$2,$3,'unpaid','renewal',$4,$4,$5)
			 ON CONFLICT (account_id, period_end) WHERE kind='renewal' DO NOTHING`,
			invID, e.account, e.monthly, e.end, now)
		if err == nil && tag.RowsAffected() == 1 {
			res.RenewalInvoices++
			queue(e.account, invID, "renewal_invoice", e.end)
		}
	}
	return res
}

func (s *Store) tenantAccessPG(slug string, now time.Time) (bool, string, string, bool) {
	var tenantStatus, subStatus string
	var periodEnd time.Time
	err := s.pg.QueryRow(context.Background(),
		`SELECT t.status, COALESCE(sub.status,''), COALESCE(sub.current_period_end, 'epoch'::timestamptz)
		 FROM tenants t LEFT JOIN subscriptions sub ON sub.account_id = t.account_id
		 WHERE t.slug=$1 ORDER BY sub.created_at DESC LIMIT 1`, slug).
		Scan(&tenantStatus, &subStatus, &periodEnd)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", "", false
	}
	if err != nil {
		return false, "", "", false
	}
	allowed := tenantStatus == "provisioned" &&
		(subStatus == "trial" || subStatus == "active") && now.Before(periodEnd)
	return allowed, tenantStatus, subStatus, true
}

func (s *Store) demoRequestListPG(limit int) []*DemoRequest {
	rows, err := s.pg.Query(context.Background(),
		`SELECT id,full_name,business_email,phone,restaurant_name,business_type,locations,country,message,status,created_at
		 FROM demo_requests ORDER BY created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*DemoRequest
	for rows.Next() {
		v := &DemoRequest{}
		if rows.Scan(&v.ID, &v.FullName, &v.BusinessEmail, &v.Phone, &v.RestaurantName,
			&v.BusinessType, &v.Locations, &v.Country, &v.Message, &v.Status, &v.CreatedAt) == nil {
			out = append(out, v)
		}
	}
	return out
}

func (s *Store) adminListPG() (accounts []*Account, subs []*Subscription, tenants []*Tenant, invoices []*Invoice) {
	ctx := context.Background()
	rows, err := s.pg.Query(ctx, `SELECT id,email,owner_name,restaurant_name,slug,password_hash,created_at FROM accounts ORDER BY created_at`)
	if err == nil {
		for rows.Next() {
			a := &Account{}
			if rows.Scan(&a.ID, &a.Email, &a.OwnerName, &a.Restaurant, &a.Slug, &a.PasswordHash, &a.CreatedAt) == nil {
				accounts = append(accounts, a)
			}
		}
		rows.Close()
	}
	rows, err = s.pg.Query(ctx, `SELECT id,account_id,status,plan_id,sendqon_addon,monthly_paisa,trial_ends_at,current_period_end FROM subscriptions ORDER BY created_at`)
	if err == nil {
		for rows.Next() {
			v := &Subscription{}
			if rows.Scan(&v.ID, &v.AccountID, &v.Status, &v.PlanID, &v.SendqonAddon, &v.MonthlyPaisa, &v.TrialEndsAt, &v.CurrentPeriodEnd) == nil {
				subs = append(subs, v)
			}
		}
		rows.Close()
	}
	rows, err = s.pg.Query(ctx, `SELECT id,account_id,slug,status,branch_name,tables_count,menu_items,staff_pin_hash FROM tenants ORDER BY created_at`)
	if err == nil {
		for rows.Next() {
			v := &Tenant{}
			var menuJSON []byte
			if rows.Scan(&v.ID, &v.AccountID, &v.Slug, &v.Status, &v.Branch, &v.TablesCount, &menuJSON, &v.StaffPINHash) == nil {
				_ = json.Unmarshal(menuJSON, &v.MenuItems)
				tenants = append(tenants, v)
			}
		}
		rows.Close()
	}
	rows, err = s.pg.Query(ctx, `SELECT id,account_id,amount_paisa,status,kind,period_start,period_end,created_at,paid_at FROM invoices ORDER BY created_at`)
	if err == nil {
		for rows.Next() {
			v := &Invoice{}
			var ps, pe *time.Time
			if rows.Scan(&v.ID, &v.AccountID, &v.AmountPaisa, &v.Status, &v.Kind, &ps, &pe, &v.CreatedAt, &v.PaidAt) == nil {
				if ps != nil {
					v.PeriodStart = *ps
				}
				if pe != nil {
					v.PeriodEnd = *pe
				}
				invoices = append(invoices, v)
			}
		}
		rows.Close()
	}
	return
}

func (s *Store) createDemoRequestPG(in *DemoRequest) (*DemoRequest, error) {
	_, err := s.pg.Exec(context.Background(),
		`INSERT INTO demo_requests(id,full_name,business_email,phone,restaurant_name,business_type,locations,country,message,status,created_at)
		 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		in.ID, in.FullName, in.BusinessEmail, in.Phone, in.RestaurantName,
		in.BusinessType, in.Locations, in.Country, in.Message, in.Status, in.CreatedAt)
	if err != nil {
		return nil, err
	}
	return in, nil
}

func (s *Store) demoRequestCountPG() int {
	var n int
	if err := s.pg.QueryRow(context.Background(), `SELECT count(*) FROM demo_requests`).Scan(&n); err != nil {
		return 0
	}
	return n
}
