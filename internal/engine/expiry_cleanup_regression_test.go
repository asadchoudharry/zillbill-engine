package engine

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestPostgresConcurrentExpiredCleanupAndPasswordChangeSerializePerAccount(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const iterations = 12
	for i := 0; i < iterations; i++ {
		email := "expiry-password-race-" + strconv.Itoa(i) + "@example.test"
		if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())", newID(), email, regressionLegacyPasswordHash("OldPass123")); err != nil {
			t.Fatal(err)
		}
		currentCookie := "expiry-password-current-" + strconv.Itoa(i) + "-" + newID()
		expiredCookie := "expiry-password-expired-" + strconv.Itoa(i) + "-" + newID()
		if err := a.persistSession(currentCookie, &session{Email: email, SessionID: "current-" + strconv.Itoa(i), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if err := a.persistSession(expiredCookie, &session{Email: email, SessionID: "expired-" + strconv.Itoa(i), ExpiresAt: time.Now().Add(-time.Minute)}); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var lookupErr, changeErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, lookupErr = a.loadStoredSessionResult(expiredCookie)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, changeErr = s.changeCustomerPassword(ctx, email, "OldPass123", "NewStrongPass123", sessionIDHash(currentCookie), time.Now())
		}()
		close(start)
		wg.Wait()
		if !errors.Is(lookupErr, errSessionNotFound) {
			t.Fatalf("iteration %d expired lookup=%v, want session not found", i, lookupErr)
		}
		if changeErr != nil {
			t.Fatalf("iteration %d password change=%v", i, changeErr)
		}
		var currentCount, expiredCount int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(currentCookie)).Scan(&currentCount); err != nil {
			t.Fatal(err)
		}
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(expiredCookie)).Scan(&expiredCount); err != nil {
			t.Fatal(err)
		}
		if currentCount != 1 || expiredCount != 0 {
			t.Fatalf("iteration %d current/expired rows=%d/%d, want 1/0", i, currentCount, expiredCount)
		}
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE email=$1", email); err != nil {
			t.Fatal(err)
		}
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_users WHERE email=$1", email); err != nil {
			t.Fatal(err)
		}
	}
}

func TestJSONExpiredCleanupDoesNotDeleteRefreshedSessionSnapshot(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "json-expiry-snapshot-refresh"
	observedExpiry := time.Now().Add(-time.Minute)
	refreshedExpiry := time.Now().Add(time.Hour)
	key := sessionIDHash(cookieID)
	current := &StoredSession{Email: "expiry-refresh@example.test", SessionID: "refreshed", ExpiresAt: refreshedExpiry}
	s.Sessions[key] = current
	if err := a.deleteStoredSession(cookieID, observedExpiry); err != nil {
		t.Fatalf("stale expiry cleanup error=%v, want no-op", err)
	}
	if s.Sessions[key] != current || !s.Sessions[key].ExpiresAt.Equal(refreshedExpiry) {
		t.Fatal("stale expiry cleanup removed or modified the refreshed JSON session")
	}
}

func TestPostgresExpiredCleanupDoesNotDeleteRefreshedSessionSnapshot(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "pg-expiry-snapshot-refresh-" + newID()
	observedExpiry := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	refreshedExpiry := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	if err := a.persistSession(cookieID, &session{Email: "pg-expiry-refresh@example.test", SessionID: "refreshed", ExpiresAt: refreshedExpiry}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID))
	}()
	if err := a.deleteStoredSession(cookieID, observedExpiry); err != nil {
		t.Fatalf("stale PostgreSQL expiry cleanup error=%v, want no-op", err)
	}
	var got time.Time
	if err := s.pg.QueryRow(context.Background(), "SELECT expires_at FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if !got.Equal(refreshedExpiry) {
		t.Fatalf("stale PostgreSQL expiry cleanup left expires_at=%s, want refreshed %s", got, refreshedExpiry)
	}
}

func TestJSONConcurrentExpiredCleanupAndPasswordChangePreserveCurrentSession(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	const email = "json-expiry-password-race@example.test"
	user := &AuthUser{ID: "json-expiry-password-owner", Email: email, Name: "Owner", PasswordHash: regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[user.ID] = user
	currentCookie := "json-expiry-password-current"
	expiredCookie := "json-expiry-password-expired"
	if err := a.persistSession(currentCookie, &session{Email: email, SessionID: "current", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	s.Sessions[sessionIDHash(expiredCookie)] = &StoredSession{Email: email, SessionID: "expired", ExpiresAt: time.Now().Add(-time.Minute)}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var lookupErr, changeErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, lookupErr = a.loadStoredSessionResult(expiredCookie)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, changeErr = s.changeCustomerPassword(context.Background(), email, "OldPass123", "NewStrongPass123", sessionIDHash(currentCookie), time.Now())
	}()
	close(start)
	wg.Wait()
	if !errors.Is(lookupErr, errSessionNotFound) {
		t.Fatalf("expired JSON lookup=%v, want session not found", lookupErr)
	}
	if changeErr != nil {
		t.Fatalf("JSON password change=%v", changeErr)
	}
	if s.Sessions[sessionIDHash(currentCookie)] == nil {
		t.Fatal("JSON password change/expiry cleanup removed current session")
	}
	if _, exists := s.Sessions[sessionIDHash(expiredCookie)]; exists {
		t.Fatal("expired JSON session survived concurrent cleanup")
	}
	if ok, _ := verifyPassword(user.PasswordHash, "NewStrongPass123"); !ok {
		t.Fatal("JSON password change did not persist")
	}
}

func TestPostgresConcurrentMultiAccountLogoutUsesStableAdvisoryLockOrder(t *testing.T) {
	s, _ := billingTestStores(t)
	a := &authService{store: s}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	firstID := "pg-multi-account-logout-a-" + newID()
	secondID := "pg-multi-account-logout-b-" + newID()
	if err := a.persistSession(firstID, &session{Email: "z-last@example.test", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := a.persistSession(secondID, &session{Email: "a-first@example.test", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	firstHash, secondHash := sessionIDHash(firstID), sessionIDHash(secondID)
	defer func() {
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)", firstHash, secondHash)
	}()
	start := make(chan struct{})
	var wg sync.WaitGroup
	var firstErr, secondErr error
	wg.Add(2)
	go func() { defer wg.Done(); <-start; firstErr = s.deleteStoredSessions([]string{firstID, secondID}) }()
	go func() { defer wg.Done(); <-start; secondErr = s.deleteStoredSessions([]string{secondID, firstID}) }()
	close(start)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("concurrent multi-account logout deadlocked while acquiring advisory locks")
	}
	if firstErr != nil || secondErr != nil {
		t.Fatalf("concurrent multi-account logout errors: %v / %v", firstErr, secondErr)
	}
	var count int
	if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash IN ($1,$2)", firstHash, secondHash).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("multi-account logout left %d durable rows, want 0", count)
	}
}
