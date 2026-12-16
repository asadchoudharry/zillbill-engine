package engine

// Extracted from chatgpt/auth-session-durability-20261215 commit 7732898
// (test-only; stacked flagged line below it not adopted).

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Exercise login versus individual device revocation in both serialized orders.
// The revoke-before-login ordering must report not-found without preventing a
// subsequent login; login-before-revoke must durably remove only that new device.
func TestJSONConcurrentLoginAndIndividualRevocationBothOrders(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	for _, loginFirst := range []bool{true, false} {
		suffix := "revoke-first"
		if loginFirst {
			suffix = "login-first"
		}
		email := "json-login-individual-" + suffix + "@example.test"
		currentID := "json-login-individual-current-" + suffix
		newCookieID := "json-login-individual-new-" + suffix
		deviceID := "json-device-" + suffix
		if err := auth.persistSession(currentID, &session{Email: email, SessionID: "current-" + suffix, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		loginDone := make(chan error, 1)
		revokeDone := make(chan error, 1)
		handoff := make(chan struct{})
		if loginFirst {
			go func() {
				loginDone <- auth.persistSession(newCookieID, &session{Email: email, SessionID: deviceID, ExpiresAt: time.Now().Add(time.Hour)})
				close(handoff)
			}()
			go func() {
				<-handoff
				_, err := s.revokeManagedSession(context.Background(), email, deviceID)
				revokeDone <- err
			}()
		} else {
			go func() {
				_, err := s.revokeManagedSession(context.Background(), email, deviceID)
				revokeDone <- err
				close(handoff)
			}()
			go func() {
				<-handoff
				loginDone <- auth.persistSession(newCookieID, &session{Email: email, SessionID: deviceID, ExpiresAt: time.Now().Add(time.Hour)})
			}()
		}
		if err := <-loginDone; err != nil {
			t.Fatalf("%s JSON login: %v", suffix, err)
		}
		revokeErr := <-revokeDone
		if loginFirst && revokeErr != nil {
			t.Fatalf("%s JSON individual revoke: %v", suffix, revokeErr)
		}
		if !loginFirst && !errors.Is(revokeErr, errManagedSessionNotFound) {
			t.Fatalf("%s JSON revoke-before-login=%v, want not found", suffix, revokeErr)
		}
		if s.Sessions[sessionIDHash(currentID)] == nil {
			t.Fatalf("%s JSON individual revoke removed current session", suffix)
		}
		_, exists := s.Sessions[sessionIDHash(newCookieID)]
		if exists != !loginFirst {
			t.Fatalf("%s JSON new login exists=%v, want %v", suffix, exists, !loginFirst)
		}
	}
}

func TestPostgresConcurrentLoginAndIndividualRevocationBothOrders(t *testing.T) {
	s, _ := billingTestStores(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	for _, loginFirst := range []bool{true, false} {
		suffix := "revoke-first"
		if loginFirst {
			suffix = "login-first"
		}
		email := "pg-login-individual-" + suffix + "@example.test"
		currentID := "pg-login-individual-current-" + suffix + "-" + newID()
		newCookieID := "pg-login-individual-new-" + suffix + "-" + newID()
		deviceID := "pg-device-" + suffix
		if err := auth.persistSession(currentID, &session{Email: email, SessionID: "current-" + suffix, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		loginDone := make(chan error, 1)
		revokeDone := make(chan error, 1)
		handoff := make(chan struct{})
		if loginFirst {
			go func() {
				loginDone <- auth.persistSession(newCookieID, &session{Email: email, SessionID: deviceID, ExpiresAt: time.Now().Add(time.Hour)})
				close(handoff)
			}()
			go func() { <-handoff; _, err := s.revokeManagedSession(ctx, email, deviceID); revokeDone <- err }()
		} else {
			go func() { _, err := s.revokeManagedSession(ctx, email, deviceID); revokeDone <- err; close(handoff) }()
			go func() {
				<-handoff
				loginDone <- auth.persistSession(newCookieID, &session{Email: email, SessionID: deviceID, ExpiresAt: time.Now().Add(time.Hour)})
			}()
		}
		if err := <-loginDone; err != nil {
			t.Fatalf("%s PostgreSQL login: %v", suffix, err)
		}
		revokeErr := <-revokeDone
		if loginFirst && revokeErr != nil {
			t.Fatalf("%s PostgreSQL individual revoke: %v", suffix, revokeErr)
		}
		if !loginFirst && !errors.Is(revokeErr, errManagedSessionNotFound) {
			t.Fatalf("%s PostgreSQL revoke-before-login=%v, want not found", suffix, revokeErr)
		}
		var currentCount, loginCount int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(currentID)).Scan(&currentCount); err != nil {
			t.Fatal(err)
		}
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(newCookieID)).Scan(&loginCount); err != nil {
			t.Fatal(err)
		}
		if currentCount != 1 {
			t.Fatalf("%s PostgreSQL current session count=%d, want 1", suffix, currentCount)
		}
		wantLogin := 0
		if !loginFirst {
			wantLogin = 1
		}
		if loginCount != wantLogin {
			t.Fatalf("%s PostgreSQL new login count=%d, want %d", suffix, loginCount, wantLogin)
		}
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)", sessionIDHash(currentID), sessionIDHash(newCookieID)); err != nil {
			t.Fatal(err)
		}
	}
}
