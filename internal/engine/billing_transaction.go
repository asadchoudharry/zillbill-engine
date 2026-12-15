package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const billingTransactionTimeout = 10 * time.Second

// All existing PostgreSQL writers of an account's billing state acquire
// this same account lock BEFORE locking or updating child records. The
// read-committed transaction then observes any earlier committed payment,
// trial extension or activation. NO KEY UPDATE also permits FK checks.
func lockBillingAccount(ctx context.Context, tx pgx.Tx, accountID string) error {
	var id string
	return tx.QueryRow(ctx, `SELECT id FROM accounts WHERE id=$1 FOR NO KEY UPDATE`, accountID).Scan(&id)
}

func (s *Store) beginBillingTx(ctx context.Context) (pgx.Tx, error) {
	return s.pg.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
}

// A locator lookup does not lock the child. Revalidate it after acquiring
// the account lock, so all writers use the same lock order.
func lockBillingTenant(ctx context.Context, tx pgx.Tx, slug string) (string, error) {
	var accountID string
	err := tx.QueryRow(ctx, `SELECT account_id FROM tenants WHERE slug=$1`, slug).Scan(&accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrTenantNotFound
	}
	if err != nil {
		return "", err
	}
	if err := lockBillingAccount(ctx, tx, accountID); err != nil {
		return "", err
	}
	var id string
	err = tx.QueryRow(ctx, `SELECT id FROM tenants WHERE slug=$1 AND account_id=$2 FOR UPDATE`, slug, accountID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrTenantNotFound
	}
	return accountID, err
}

func (s *Store) markInvoicePaidPG(invoiceID string, now time.Time) (*Invoice, error) {
	ctx, cancel := context.WithTimeout(context.Background(), billingTransactionTimeout)
	defer cancel()
	tx, err := s.beginBillingTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.Background())

	var accountID string
	err = tx.QueryRow(ctx, `SELECT account_id FROM invoices WHERE id=$1`, invoiceID).Scan(&accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errors.New("invoice not found")
	}
	if err != nil {
		return nil, err
	}
	if err := lockBillingAccount(ctx, tx, accountID); err != nil {
		return nil, err
	}
	inv := &Invoice{}
	err = tx.QueryRow(ctx, `SELECT id,account_id,amount_paisa,status,created_at,paid_at,kind,
		COALESCE(period_start,created_at),COALESCE(period_end,created_at)
		FROM invoices WHERE id=$1 AND account_id=$2 FOR UPDATE`, invoiceID, accountID).
		Scan(&inv.ID, &inv.AccountID, &inv.AmountPaisa, &inv.Status, &inv.CreatedAt, &inv.PaidAt, &inv.Kind, &inv.PeriodStart, &inv.PeriodEnd)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errors.New("invoice not found")
	}
	if err != nil {
		return nil, err
	}
	if inv.Status == "paid" {
		return inv, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE invoices SET status='paid', paid_at=$1 WHERE id=$2`, now, inv.ID); err != nil {
		return nil, err
	}
	// Existing commercial rule: one month from the later of now/current
	// end; expired subscriptions restart from now.
	if _, err := tx.Exec(ctx, `UPDATE subscriptions SET status='active',
		current_period_end = (CASE WHEN status='expired' OR current_period_end < $1
		THEN $1 ELSE current_period_end END) + interval '1 month' WHERE account_id=$2`, now, accountID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE tenants SET status='provisioned' WHERE account_id=$1`, accountID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	inv.Status = "paid"
	inv.PaidAt = &now
	return inv, nil
}

func tenantMutationStoreError(err error) error {
	if errors.Is(err, ErrTenantNotFound) || errors.Is(err, ErrTenantSubscriptionNotFound) {
		return err
	}
	return ErrTenantStoreUnavailable
}

func (s *Store) setTenantSuspendedPG(slug string, suspend bool, now time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), billingTransactionTimeout)
	defer cancel()
	tx, err := s.beginBillingTx(ctx)
	if err != nil {
		return tenantMutationStoreError(err)
	}
	defer tx.Rollback(context.Background())
	accountID, err := lockBillingTenant(ctx, tx, slug)
	if err != nil {
		return tenantMutationStoreError(err)
	}
	status := "provisioned"
	if suspend {
		status = "suspended"
	}
	tag, err := tx.Exec(ctx, `UPDATE tenants SET status=$1 WHERE slug=$2 AND account_id=$3`, status, slug, accountID)
	if err != nil {
		return tenantMutationStoreError(err)
	}
	if tag.RowsAffected() != 1 {
		return ErrTenantNotFound
	}
	if !suspend {
		if _, err := tx.Exec(ctx, `UPDATE subscriptions SET status='active',current_period_end=$1
			WHERE account_id=$2 AND status='expired'`, now.AddDate(0, 1, 0), accountID); err != nil {
			return tenantMutationStoreError(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return tenantMutationStoreError(err)
	}
	return nil
}

func (s *Store) extendTrialPG(slug string, days int, now time.Time) error {
	if days < 1 || days > 365 {
		return ErrInvalidTrialDays
	}
	ctx, cancel := context.WithTimeout(context.Background(), billingTransactionTimeout)
	defer cancel()
	tx, err := s.beginBillingTx(ctx)
	if err != nil {
		return tenantMutationStoreError(err)
	}
	defer tx.Rollback(context.Background())
	accountID, err := lockBillingTenant(ctx, tx, slug)
	if err != nil {
		return tenantMutationStoreError(err)
	}
	tag, err := tx.Exec(ctx, `UPDATE tenants SET status='provisioned' WHERE slug=$1 AND account_id=$2`, slug, accountID)
	if err != nil {
		return tenantMutationStoreError(err)
	}
	if tag.RowsAffected() != 1 {
		return ErrTenantNotFound
	}
	tag, err = tx.Exec(ctx, `UPDATE subscriptions SET status='trial',
		trial_ends_at=GREATEST(current_period_end,$1)+($2::int * interval '1 day'),
		current_period_end=GREATEST(current_period_end,$1)+($2::int * interval '1 day')
		WHERE account_id=$3`, now, days, accountID)
	if err != nil {
		return tenantMutationStoreError(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrTenantSubscriptionNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return tenantMutationStoreError(err)
	}
	return nil
}

type billingCandidate struct {
	ID, AccountID string
}

func (s *Store) billingCandidatesPG(now time.Time) ([]billingCandidate, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rows, err := s.pg.Query(ctx, `SELECT id,account_id FROM subscriptions
		WHERE status IN ('trial','active') AND current_period_end <= $1
		ORDER BY account_id,id`, now.Add(24*time.Hour))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []billingCandidate
	for rows.Next() {
		var c billingCandidate
		if err := rows.Scan(&c.ID, &c.AccountID); err != nil {
			return nil, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return candidates, nil
}

// runBillingPG commits independently per subscription, so a failing
// account cannot roll back another account's completed work. Counts are
// added only after commit is acknowledged; failures are surfaced to the
// caller rather than being mistaken for an empty successful billing tick.
func (s *Store) runBillingPG(now time.Time) BillingResult {
	now = now.UTC()
	var result BillingResult
	candidates, err := s.billingCandidatesPG(now)
	if err != nil {
		result.Failed++
		return result
	}
	for _, candidate := range candidates {
		committed, err := s.runBillingCandidatePG(candidate, now)
		if err != nil {
			result.Failed++
			continue
		}
		result.Expired += committed.Expired
		result.RenewalInvoices += committed.RenewalInvoices
		result.RemindersQueued += committed.RemindersQueued
		result.TenantsSuspended += committed.TenantsSuspended
	}
	return result
}

func (s *Store) runBillingCandidatePG(candidate billingCandidate, now time.Time) (BillingResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), billingTransactionTimeout)
	defer cancel()
	tx, err := s.beginBillingTx(ctx)
	if err != nil {
		return BillingResult{}, err
	}
	defer tx.Rollback(context.Background())
	if err := lockBillingAccount(ctx, tx, candidate.AccountID); err != nil {
		return BillingResult{}, err
	}
	// A candidate is only an identity, never a decision. Re-read current
	// period, status and price after the account lock is held.
	var status string
	var monthly int64
	var end time.Time
	err = tx.QueryRow(ctx, `SELECT status,monthly_paisa,current_period_end FROM subscriptions
		WHERE id=$1 AND account_id=$2 FOR UPDATE`, candidate.ID, candidate.AccountID).
		Scan(&status, &monthly, &end)
	if errors.Is(err, pgx.ErrNoRows) {
		return BillingResult{}, nil
	}
	if err != nil {
		return BillingResult{}, err
	}
	if status != "trial" && status != "active" {
		return BillingResult{}, nil
	}
	if end.After(now.Add(24 * time.Hour)) {
		return BillingResult{}, nil
	}
	var result BillingResult
	if now.Before(end) {
		kind := "period_ending"
		if status == "trial" {
			kind = "trial_ending"
		}
		result.RemindersQueued, err = queueBillingReminderPG(ctx, tx, candidate.AccountID, "", kind, end, now)
		if err != nil {
			return BillingResult{}, err
		}
	} else {
		// All four durable writes succeed or roll back together.
		tag, err := tx.Exec(ctx, `UPDATE subscriptions SET status='expired'
			WHERE id=$1 AND account_id=$2 AND status IN ('trial','active') AND current_period_end=$3`,
			candidate.ID, candidate.AccountID, end)
		if err != nil {
			return BillingResult{}, err
		}
		if tag.RowsAffected() != 1 {
			return BillingResult{}, errors.New("billing subscription changed unexpectedly")
		}
		result.Expired = 1
		tag, err = tx.Exec(ctx, `UPDATE tenants SET status='suspended'
			WHERE account_id=$1 AND status<>'suspended'`, candidate.AccountID)
		if err != nil {
			return BillingResult{}, err
		}
		result.TenantsSuspended = int(tag.RowsAffected())
		invoiceID, invoiceStatus, created, err := renewalInvoicePG(ctx, tx, candidate.AccountID, monthly, end, now)
		if err != nil {
			return BillingResult{}, err
		}
		if created {
			result.RenewalInvoices = 1
		}
		// Reuse a pre-existing unpaid renewal, including its actual ID.
		// A paid/void existing invoice does not generate a payment reminder.
		if invoiceStatus == "unpaid" {
			result.RemindersQueued, err = queueBillingReminderPG(ctx, tx, candidate.AccountID, invoiceID, "renewal_invoice", end, now)
			if err != nil {
				return BillingResult{}, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return BillingResult{}, err
	}
	return result, nil
}

func renewalInvoicePG(ctx context.Context, tx pgx.Tx, accountID string, monthly int64, end, now time.Time) (id, status string, created bool, err error) {
	err = tx.QueryRow(ctx, `INSERT INTO invoices(id,account_id,amount_paisa,status,kind,period_start,period_end,created_at)
		VALUES($1,$2,$3,'unpaid','renewal',$4,$4,$5)
		ON CONFLICT (account_id,period_end) WHERE kind='renewal' DO NOTHING RETURNING id,status`,
		newID(), accountID, monthly, end, now).Scan(&id, &status)
	if err == nil {
		return id, status, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, err
	}
	err = tx.QueryRow(ctx, `SELECT id,status FROM invoices
		WHERE account_id=$1 AND period_end=$2 AND kind='renewal' FOR UPDATE`, accountID, end).Scan(&id, &status)
	return id, status, false, err
}

func queueBillingReminderPG(ctx context.Context, tx pgx.Tx, accountID, invoiceID, kind string, end, now time.Time) (int, error) {
	key := fmt.Sprintf("%s|%s|%s", accountID, kind, end.UTC().Format(time.RFC3339))
	tag, err := tx.Exec(ctx, `INSERT INTO reminders(id,account_id,invoice_id,kind,dedupe_key,status,created_at)
		VALUES($1,$2,$3,$4,$5,'queued',$6) ON CONFLICT(dedupe_key) DO NOTHING`,
		newID(), accountID, invoiceID, kind, key, now)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 1 {
		return 1, nil
	}
	// An existing matching record is idempotent; do not rewrite delivery
	// state. A conflicting link is data inconsistency, not a successful run.
	var storedAccount, storedInvoice, storedKind string
	err = tx.QueryRow(ctx, `SELECT account_id,invoice_id,kind FROM reminders WHERE dedupe_key=$1`, key).
		Scan(&storedAccount, &storedInvoice, &storedKind)
	if err != nil {
		return 0, err
	}
	if storedAccount != accountID || storedInvoice != invoiceID || storedKind != kind {
		return 0, errors.New("billing reminder link inconsistent")
	}
	return 0, nil
}
