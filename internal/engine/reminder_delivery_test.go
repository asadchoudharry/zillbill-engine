package engine

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type heldReminderMailer struct {
	started chan struct{}
	release chan struct{}
}

func (m heldReminderMailer) Send(_, _, _, _ string) error {
	close(m.started)
	<-m.release
	return nil
}

func TestReminderJSONConcurrentDispatch(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	_, sub, _, _, err := s.Signup("reminders@example.test", "password123", "Reminder Diner", false, now)
	if err != nil {
		t.Fatal(err)
	}
	due := sub.CurrentPeriodEnd.Add(-12 * time.Hour)
	s.RunBilling(due)
	at := func() time.Time { return due }
	m := heldReminderMailer{make(chan struct{}), make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(1)
	var sent, failed int
	go func() {
		defer wg.Done()
		sent, failed = s.dispatchRemindersAt(m, at)
	}()
	select {
	case <-m.started:
	case <-time.After(5 * time.Second):
		close(m.release)
		wg.Wait()
		t.Fatal("first worker never sent")
	}
	other := &fakeMailer{}
	n, f := s.dispatchRemindersAt(other, at)
	close(m.release)
	wg.Wait()
	if n != 0 || f != 0 || len(other.sent) != 0 || sent != 1 || failed != 0 {
		t.Fatalf("overlapping dispatch: first %d/%d, second %d/%d", sent, failed, n, f)
	}
}

func TestReminderJSONRestartAndVisibility(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	s, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	_, sub, _, _, err := s.Signup("private-recipient@example.test", "password123", "Restart Diner", false, now)
	if err != nil {
		t.Fatal(err)
	}
	due := sub.CurrentPeriodEnd.Add(-12 * time.Hour)
	s.RunBilling(due)
	claim, err := s.claimReminder(due)
	if err != nil || claim == nil {
		t.Fatalf("claim: %+v %v", claim, err)
	}
	s, err = NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	at := func() time.Time { return due.Add(reminderReviewAfter) }
	fm := &fakeMailer{}
	if n, f := s.dispatchRemindersAt(fm, at); n != 0 || f != 0 || len(fm.sent) != 0 {
		t.Fatalf("restart resent a claim: %d/%d", n, f)
	}
	rows, more, err := s.listReminderDelivery(context.Background(), "uncertain", 10, 0)
	if err != nil || more || len(rows) != 1 || rows[0].LastOutcome != "interrupted" || rows[0].AttemptCount != 1 {
		t.Fatalf("restart status: %+v %v", rows, err)
	}
	h := Handler(s)
	rec := adminReq(h, "GET", "/api/v1/admin/reminder-delivery?status=uncertain", "", MasterAdminEmail)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "private-recipient@example.test") ||
		strings.Contains(rec.Body.String(), "dedupe_key") || !strings.Contains(rec.Body.String(), "interrupted") {
		t.Fatalf("unexpected operator response: %d %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Configured bool `json:"mailer_configured"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload.Configured {
		t.Fatalf("unconfigured relay status wrong: %v %+v", err, payload)
	}
}
