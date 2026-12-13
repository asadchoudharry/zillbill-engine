package engine

import (
	"errors"
	"strings"
	"testing"
	"time"
)

type fakeMailer struct {
	fail bool
	sent []string
}

func (f *fakeMailer) Send(to, subject, htmlBody, textBody string) error {
	if f.fail {
		return errors.New("550 relay denied")
	}
	f.sent = append(f.sent, to+"|"+subject+"|"+htmlBody)
	return nil
}

func TestDispatchReminders(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	acc, _, _, _, err := s.Signup("owner@example.com", "secret123", "Test Restaurant", true, now)
	if err != nil {
		t.Fatal(err)
	}
	r := &Reminder{ID: newID(), AccountID: acc.ID, Kind: "trial_ending", DedupeKey: "k1", Status: "queued", CreatedAt: now}
	s.Reminders[r.ID] = r

	// Relay denied: reminder stays queued, nothing lost.
	sent, failed := s.DispatchReminders(&fakeMailer{fail: true})
	if sent != 0 || failed != 1 || s.Reminders[r.ID].Status != "queued" {
		t.Fatalf("denied dispatch: sent=%d failed=%d status=%s", sent, failed, s.Reminders[r.ID].Status)
	}

	// Relay accepts: sent once, marked sent, rektrs-mail style present.
	fm := &fakeMailer{}
	sent, failed = s.DispatchReminders(fm)
	if sent != 1 || failed != 0 || s.Reminders[r.ID].Status != "sent" {
		t.Fatalf("ok dispatch: sent=%d failed=%d status=%s", sent, failed, s.Reminders[r.ID].Status)
	}
	if len(fm.sent) != 1 || !strings.Contains(fm.sent[0], "owner@example.com") ||
		!strings.Contains(fm.sent[0], "Rs 12000") || !strings.Contains(fm.sent[0], "Rektrs") {
		t.Fatalf("unexpected email: %v", fm.sent)
	}
	// Second dispatch is a no-op.
	sent, _ = s.DispatchReminders(fm)
	if sent != 0 {
		t.Fatalf("second dispatch sent %d", sent)
	}
}
