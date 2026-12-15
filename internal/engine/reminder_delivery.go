package engine

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

type reminderWork struct {
	Reminder
	Email, Restaurant string
	AmountPaisa       int64
}

// DispatchReminders is safe for overlapping workers using one PostgreSQL
// database (or one in-process JSON development store). It durably claims
// each reminder before sending, never holds database locks across SMTP,
// and never automatically resends a claim whose acceptance is unknown.
// An SMTP transaction cannot be atomically committed with the database.
func (s *Store) DispatchReminders(mailer Mailer) (int, int) {
	return s.dispatchRemindersAt(mailer, time.Now)
}

func (s *Store) dispatchRemindersAt(mailer Mailer, clock func() time.Time) (sent, failed int) {
	if mailer == nil {
		return 0, 0
	}
	if err := s.recoverReminderClaims(clock().UTC()); err != nil {
		return 0, 1
	}
	for i := 0; i < reminderBatchSize; i++ {
		work, err := s.claimReminder(clock().UTC())
		if err != nil {
			return sent, failed + 1
		}
		if work == nil {
			break
		}
		if work.Status == "suppressed" {
			continue
		}
		subject, html, plain := reminderEmail(work.Kind, work.Restaurant, work.AmountPaisa)
		sendErr := mailer.Send(work.Email, subject, html, plain)
		result := reminderFinished(work.Reminder, sendErr, clock().UTC())
		if err := s.finishReminder(result); err != nil {
			// Leave the claim held. If the outcome cannot be recorded,
			// recovery will surface it for review rather than sending again.
			failed++
			continue
		}
		if result.Status == "sent" {
			sent++
		} else {
			failed++
		}
	}
	return sent, failed
}

func (s *Store) recoverReminderClaims(now time.Time) error {
	if s.pg != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := s.pg.Exec(ctx, `UPDATE reminders SET status='uncertain', last_outcome='interrupted',
			next_attempt_at=NULL WHERE status='sending' AND (last_attempt_at IS NULL OR last_attempt_at <= $1)`,
			now.Add(-reminderReviewAfter))
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old := map[string]Reminder{}
	for id, r := range s.Reminders {
		if reminderInterrupted(*r, now) {
			old[id] = *r
			r.Status, r.LastOutcome, r.NextAttemptAt = "uncertain", "interrupted", nil
		}
	}
	if len(old) == 0 {
		return nil
	}
	if err := s.save(); err != nil {
		for id, r := range old {
			*s.Reminders[id] = r
		}
		return err
	}
	return nil
}

func (s *Store) claimReminder(now time.Time) (*reminderWork, error) {
	if s.pg != nil {
		return s.claimReminderPG(now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var selected *Reminder
	for _, r := range s.Reminders {
		if !reminderDue(*r, now) {
			continue
		}
		if selected == nil || r.CreatedAt.Before(selected.CreatedAt) ||
			(r.CreatedAt.Equal(selected.CreatedAt) && r.ID < selected.ID) {
			selected = r
		}
	}
	if selected == nil {
		return nil, nil
	}
	r := *selected
	work := reminderWork{Reminder: r}
	acc := s.Accounts[r.AccountID]
	var sub *Subscription
	for _, candidate := range s.Subs {
		if candidate.AccountID == r.AccountID && (sub == nil || candidate.CurrentPeriodEnd.After(sub.CurrentPeriodEnd) ||
			(candidate.CurrentPeriodEnd.Equal(sub.CurrentPeriodEnd) && candidate.ID > sub.ID)) {
			sub = candidate
		}
	}
	var subStatus, invStatus, invKind string
	var periodEnd, invEnd *time.Time
	if sub != nil {
		subStatus, periodEnd, work.AmountPaisa = sub.Status, &sub.CurrentPeriodEnd, sub.MonthlyPaisa
	}
	if inv := s.Invoices[r.InvoiceID]; inv != nil && inv.AccountID == r.AccountID {
		invStatus, invKind, invEnd = inv.Status, inv.Kind, &inv.PeriodEnd
		work.AmountPaisa = inv.AmountPaisa
	}
	reason := reminderEligibility(r, subStatus, periodEnd, invStatus, invKind, invEnd, now)
	if acc == nil || acc.Email == "" {
		reason = "recipient_missing"
	} else {
		work.Email, work.Restaurant = acc.Email, acc.Restaurant
	}
	work.Reminder = reminderClaimed(r, now, reason)
	*selected = work.Reminder
	if err := s.save(); err != nil {
		*selected = r
		return nil, err
	}
	return &work, nil
}

func (s *Store) claimReminderPG(now time.Time) (*reminderWork, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := s.pg.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var work reminderWork
	var subStatus, invStatus, invKind string
	var periodEnd, invEnd *time.Time
	r := &work.Reminder
	err = tx.QueryRow(ctx, `SELECT r.id,r.account_id,r.invoice_id,r.kind,r.dedupe_key,r.status,r.created_at,
		r.attempt_count,r.last_attempt_at,r.next_attempt_at,r.sent_at,r.last_outcome,
		COALESCE(a.email,''),COALESCE(a.restaurant_name,''),COALESCE(i.amount_paisa,sub.monthly_paisa,0),
		COALESCE(sub.status,''),sub.current_period_end,COALESCE(i.status,''),COALESCE(i.kind,''),i.period_end
		FROM reminders r
		LEFT JOIN accounts a ON a.id=r.account_id
		LEFT JOIN LATERAL (SELECT status,current_period_end,monthly_paisa FROM subscriptions
			WHERE account_id=r.account_id ORDER BY current_period_end DESC,id DESC LIMIT 1) sub ON true
		LEFT JOIN invoices i ON i.id=r.invoice_id AND i.account_id=r.account_id
		WHERE r.status='queued' AND (r.next_attempt_at IS NULL OR r.next_attempt_at <= $1)
		ORDER BY r.created_at,r.id LIMIT 1 FOR UPDATE OF r SKIP LOCKED`, now).
		Scan(&r.ID, &r.AccountID, &r.InvoiceID, &r.Kind, &r.DedupeKey, &r.Status, &r.CreatedAt,
			&r.AttemptCount, &r.LastAttemptAt, &r.NextAttemptAt, &r.SentAt, &r.LastOutcome,
			&work.Email, &work.Restaurant, &work.AmountPaisa, &subStatus, &periodEnd, &invStatus, &invKind, &invEnd)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	reason := reminderEligibility(*r, subStatus, periodEnd, invStatus, invKind, invEnd, now)
	if work.Email == "" {
		reason = "recipient_missing"
	}
	*r = reminderClaimed(*r, now, reason)
	_, err = tx.Exec(ctx, `UPDATE reminders SET status=$2,attempt_count=$3,last_attempt_at=$4,
		next_attempt_at=$5,last_outcome=$6 WHERE id=$1`,
		r.ID, r.Status, r.AttemptCount, r.LastAttemptAt, r.NextAttemptAt, r.LastOutcome)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &work, nil
}

func (s *Store) finishReminder(result Reminder) error {
	if s.pg != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tag, err := s.pg.Exec(ctx, `UPDATE reminders SET status=$2,next_attempt_at=$3,sent_at=$4,last_outcome=$5
			WHERE id=$1 AND attempt_count=$6 AND (status='sending' OR (status='uncertain' AND last_outcome='interrupted'))`,
			result.ID, result.Status, result.NextAttemptAt, result.SentAt, result.LastOutcome, result.AttemptCount)
		if err == nil && tag.RowsAffected() != 1 {
			return errors.New("reminder attempt no longer current")
		}
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.Reminders[result.ID]
	if current == nil || !reminderCanFinish(*current, result) {
		return errors.New("reminder attempt no longer current")
	}
	before := *current
	*current = result
	if err := s.save(); err != nil {
		*current = before
		return err
	}
	return nil
}

// The operator view deliberately excludes email addresses, message bodies,
// raw SMTP errors and internal dedupe keys. It is read-only.
type reminderDeliveryView struct {
	ID            string     `json:"id"`
	InvoiceID     string     `json:"invoice_id,omitempty"`
	Restaurant    string     `json:"restaurant_name"`
	Kind          string     `json:"kind"`
	Status        string     `json:"status"`
	CreatedAt     time.Time  `json:"created_at"`
	AttemptCount  int        `json:"attempt_count"`
	LastAttemptAt *time.Time `json:"last_attempt_at,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	SentAt        *time.Time `json:"sent_at,omitempty"`
	LastOutcome   string     `json:"last_outcome,omitempty"`
}

func (s *Store) listReminderDelivery(ctx context.Context, status string, limit, offset int) ([]reminderDeliveryView, bool, error) {
	out := []reminderDeliveryView{}
	if s.pg != nil {
		rows, err := s.pg.Query(ctx, `SELECT r.id,r.invoice_id,COALESCE(a.restaurant_name,''),r.kind,r.status,
			r.created_at,r.attempt_count,r.last_attempt_at,r.next_attempt_at,r.sent_at,r.last_outcome
			FROM reminders r LEFT JOIN accounts a ON a.id=r.account_id
			WHERE ($1='' OR r.status=$1) ORDER BY r.created_at DESC,r.id DESC LIMIT $2 OFFSET $3`,
			status, limit+1, offset)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		for rows.Next() {
			var v reminderDeliveryView
			if err := rows.Scan(&v.ID, &v.InvoiceID, &v.Restaurant, &v.Kind, &v.Status, &v.CreatedAt,
				&v.AttemptCount, &v.LastAttemptAt, &v.NextAttemptAt, &v.SentAt, &v.LastOutcome); err != nil {
				return nil, false, err
			}
			out = append(out, v)
		}
		if err := rows.Err(); err != nil {
			return nil, false, err
		}
	} else {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, r := range s.Reminders {
			if status != "" && status != r.Status {
				continue
			}
			v := reminderDeliveryView{ID: r.ID, InvoiceID: r.InvoiceID, Kind: r.Kind, Status: r.Status,
				CreatedAt: r.CreatedAt, AttemptCount: r.AttemptCount, LastAttemptAt: r.LastAttemptAt,
				NextAttemptAt: r.NextAttemptAt, SentAt: r.SentAt, LastOutcome: r.LastOutcome}
			if a := s.Accounts[r.AccountID]; a != nil {
				v.Restaurant = a.Restaurant
			}
			out = append(out, v)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].CreatedAt.Equal(out[j].CreatedAt) {
				return out[i].ID > out[j].ID
			}
			return out[i].CreatedAt.After(out[j].CreatedAt)
		})
		if offset >= len(out) {
			return []reminderDeliveryView{}, false, nil
		}
		out = out[offset:]
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, nil
}

func registerReminderDeliveryRoutes(mux *http.ServeMux, s *Store, admin func(http.HandlerFunc) http.HandlerFunc, configured bool) {
	mux.HandleFunc("GET /api/v1/admin/reminder-delivery", admin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		limit, offset, ok := customerPage(r)
		status := r.URL.Query().Get("status")
		switch status {
		case "", "queued", "sending", "sent", "failed", "uncertain", "suppressed":
		default:
			ok = false
		}
		if !ok {
			writeJSON(w, 400, map[string]string{"error": "Invalid pagination or delivery status"})
			return
		}
		items, more, err := s.listReminderDelivery(r.Context(), status, limit, offset)
		if err != nil {
			writeJSON(w, 503, map[string]string{"error": "Reminder delivery status unavailable"})
			return
		}
		writeJSON(w, 200, map[string]any{"reminders": items, "has_more": more, "mailer_configured": configured})
	}))
}
