package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestJSONPasswordChangeCorruptionPreservesAllSessions(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	const email = "password-corruption-atomicity@example.test"
	const cookieID = "password-corruption-current"
	currentHash := sessionIDHash(cookieID)
	now := time.Now().UTC()
	user := &AuthUser{ID: "password-corruption-owner", Email: email, Name: "Owner",
		PasswordHash: regressionLegacyPasswordHash("OldPass123"), FailedAttempts: 2}
	s.AuthUsers[user.ID] = user
	before := *user
	s.Sessions[currentHash] = &StoredSession{Email: email, SessionID: "current",
		CreatedAt: now, LastSeenAt: now, ExpiresAt: now.Add(time.Hour)}
	for i := 0; i < 16; i++ {
		key := fmt.Sprintf("sibling-%d", i)
		s.Sessions[key] = &StoredSession{Email: email, SessionID: key, ExpiresAt: now.Add(time.Hour)}
	}
	s.Sessions["unrelated"] = &StoredSession{Email: "unrelated@example.test", SessionID: "unrelated", ExpiresAt: now.Add(time.Hour)}
	s.Sessions["corrupt"] = nil
	expected := make(map[string]*StoredSession, len(s.Sessions))
	for key, value := range s.Sessions {
		expected[key] = value
	}
	assertUnchanged := func() {
		t.Helper()
		if !reflect.DeepEqual(*user, before) || len(s.Sessions) != len(expected) {
			t.Fatal("failed password change modified identity or session count")
		}
		for key, want := range expected {
			if got, exists := s.Sessions[key]; !exists || got != want {
				t.Fatal("failed password change modified session membership")
			}
		}
	}
	// Go map order is unspecified. Repeated attempts also exercise the case
	// where a valid sibling is visited before the corrupt entry.
	for i := 0; i < 4; i++ {
		count, err := s.changeCustomerPassword(context.Background(), email, "OldPass123", "NewStrongPass123", currentHash, now)
		if count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatal("expected corrupt session store to reject password change")
		}
		assertUnchanged()
	}
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/customer/password/change",
		strings.NewReader(`{"current_password":"OldPass123","new_password":"NewStrongPass123"}`))
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookieID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || len(rec.Result().Cookies()) != 0 {
		t.Fatal("corrupt password change must return 503 without cookie invalidation")
	}
	assertUnchanged()
}
