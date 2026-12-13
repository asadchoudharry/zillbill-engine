package engine

// Postgres store (ZB-1 hardening): production persistence for zillbill.com.
// The JSON file store remains only as a dev/test fallback when
// ZILLBILL_DATABASE_URL is unset; when a DSN is configured the engine fails
// fast if Postgres is unreachable — it never silently falls back to JSON,
// because split data would be worse than a loud startup failure.

import (
	"context"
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
	return &Store{pg: pool, Accounts: map[string]*Account{}, Subs: map[string]*Subscription{}, Invoices: map[string]*Invoice{}, Tenants: map[string]*Tenant{}, DemoRequests: map[string]*DemoRequest{}}, nil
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

func (s *Store) signupPG(email, password, restaurant string, sendqon bool, now time.Time) (*Account, *Subscription, *Tenant, *Invoice, error) {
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
		if !taken {
			break
		}
		slug = fmt.Sprintf("%s-%d", base, i)
	}
	pwHash, err := hashPassword(password)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	acc := &Account{ID: newID(), Email: email, Restaurant: restaurant, Slug: slug, PasswordHash: pwHash, CreatedAt: now}
	monthly := int64(PackagePricePaisa)
	if sendqon {
		monthly += SendqonAddonPaisa
	}
	sub := &Subscription{ID: newID(), AccountID: acc.ID, Status: "trial", SendqonAddon: sendqon, MonthlyPaisa: monthly, TrialEndsAt: now.AddDate(0, 0, TrialDays), CurrentPeriodEnd: now.AddDate(0, 0, TrialDays)}
	ten := &Tenant{ID: newID(), AccountID: acc.ID, Slug: slug, Status: "provisioned", Branch: "Main Branch"}
	inv := &Invoice{ID: newID(), AccountID: acc.ID, AmountPaisa: monthly, Status: "unpaid", CreatedAt: now}

	steps := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO accounts(id,email,restaurant_name,slug,password_hash,created_at) VALUES($1,$2,$3,$4,$5,$6)`,
			[]any{acc.ID, acc.Email, acc.Restaurant, acc.Slug, acc.PasswordHash, acc.CreatedAt}},
		{`INSERT INTO subscriptions(id,account_id,status,sendqon_addon,monthly_paisa,trial_ends_at,current_period_end) VALUES($1,$2,$3,$4,$5,$6,$7)`,
			[]any{sub.ID, sub.AccountID, sub.Status, sub.SendqonAddon, sub.MonthlyPaisa, sub.TrialEndsAt, sub.CurrentPeriodEnd}},
		{`INSERT INTO tenants(id,account_id,slug,status,branch_name) VALUES($1,$2,$3,$4,$5)`,
			[]any{ten.ID, ten.AccountID, ten.Slug, ten.Status, ten.Branch}},
		{`INSERT INTO invoices(id,account_id,amount_paisa,status,created_at) VALUES($1,$2,$3,$4,$5)`,
			[]any{inv.ID, inv.AccountID, inv.AmountPaisa, inv.Status, inv.CreatedAt}},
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
		`SELECT id,email,restaurant_name,slug,password_hash,created_at FROM accounts WHERE email=$1`,
		strings.ToLower(strings.TrimSpace(email))).
		Scan(&acc.ID, &acc.Email, &acc.Restaurant, &acc.Slug, &acc.PasswordHash, &acc.CreatedAt)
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
	if _, err := tx.Exec(ctx,
		`UPDATE subscriptions SET status='active', current_period_end=$1 WHERE account_id=$2`,
		now.AddDate(0, 1, 0), inv.AccountID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	inv.Status = "paid"
	inv.PaidAt = &now
	return inv, nil
}

func (s *Store) expireTrialsPG(now time.Time) int {
	tag, err := s.pg.Exec(context.Background(),
		`UPDATE subscriptions SET status='expired' WHERE status='trial' AND trial_ends_at < $1`, now)
	if err != nil {
		return 0
	}
	return int(tag.RowsAffected())
}

func (s *Store) adminListPG() (accounts []*Account, subs []*Subscription, tenants []*Tenant, invoices []*Invoice) {
	ctx := context.Background()
	rows, err := s.pg.Query(ctx, `SELECT id,email,restaurant_name,slug,password_hash,created_at FROM accounts ORDER BY created_at`)
	if err == nil {
		for rows.Next() {
			a := &Account{}
			if rows.Scan(&a.ID, &a.Email, &a.Restaurant, &a.Slug, &a.PasswordHash, &a.CreatedAt) == nil {
				accounts = append(accounts, a)
			}
		}
		rows.Close()
	}
	rows, err = s.pg.Query(ctx, `SELECT id,account_id,status,sendqon_addon,monthly_paisa,trial_ends_at,current_period_end FROM subscriptions ORDER BY created_at`)
	if err == nil {
		for rows.Next() {
			v := &Subscription{}
			if rows.Scan(&v.ID, &v.AccountID, &v.Status, &v.SendqonAddon, &v.MonthlyPaisa, &v.TrialEndsAt, &v.CurrentPeriodEnd) == nil {
				subs = append(subs, v)
			}
		}
		rows.Close()
	}
	rows, err = s.pg.Query(ctx, `SELECT id,account_id,slug,status,branch_name FROM tenants ORDER BY created_at`)
	if err == nil {
		for rows.Next() {
			v := &Tenant{}
			if rows.Scan(&v.ID, &v.AccountID, &v.Slug, &v.Status, &v.Branch) == nil {
				tenants = append(tenants, v)
			}
		}
		rows.Close()
	}
	rows, err = s.pg.Query(ctx, `SELECT id,account_id,amount_paisa,status,created_at,paid_at FROM invoices ORDER BY created_at`)
	if err == nil {
		for rows.Next() {
			v := &Invoice{}
			if rows.Scan(&v.ID, &v.AccountID, &v.AmountPaisa, &v.Status, &v.CreatedAt, &v.PaidAt) == nil {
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
