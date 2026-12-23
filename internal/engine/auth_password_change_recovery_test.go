package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A durable password change must be retryable after a failed write, not just
// atomic during failure. Exercise the actual HTTP handler with both stores.
func TestHTTPPasswordChangeRecoveryCommitsOnlyIntendedSessions(t *testing.T) {
	t.Run("json", func(t *testing.T) {
		s, err := NewStore(filepath.Join(t.TempDir(), "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		assertHTTPPasswordChangeRecovery(t, s)
	})
	t.Run("postgres", func(t *testing.T) {
		s, _ := billingTestStores(t)
		assertHTTPPasswordChangeRecovery(t, s)
	})
}

func assertHTTPPasswordChangeRecovery(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	auth := newAuthService(OIDCConfig{Now: func() time.Time { return now }}, nil)
	auth.store = s
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	const oldPassword, newPassword = "OldPass123", "NewStrongPass123"
	email := "password-recovery-" + newID() + "@example.test"
	foreignEmail := "password-recovery-" + newID() + "@example.test"
	userID := newID()
	originalHash := regressionLegacyPasswordHash(oldPassword)
	if s.pg != nil {
		if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,$4)", userID, email, originalHash, now); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE email IN ($1,$2)", email, foreignEmail)
			_, _ = s.pg.Exec(ctx, "DELETE FROM auth_users WHERE id=$1", userID)
		})
	} else {
		s.AuthUsers[userID] = &AuthUser{ID: userID, Email: email, Name: "Owner", PasswordHash: originalHash}
	}
	cookies := []string{newID(), newID(), newID()}
	for i, address := range []string{email, email, foreignEmail} {
		if err := auth.persistSession(cookies[i], &session{Email: address, SessionID: newID(), CreatedAt: now, LastSeenAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	// Check persisted state, including JSON reloading from disk.
	checkState := func(recovered bool) {
		t.Helper()
		var hash string
		counts := [3]int{}
		if s.pg != nil {
			if err := s.pg.QueryRow(ctx, "SELECT password_hash FROM auth_users WHERE id=$1", userID).Scan(&hash); err != nil {
				t.Fatal(err)
			}
			for i, id := range cookies {
				if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(id)).Scan(&counts[i]); err != nil {
					t.Fatal(err)
				}
			}
		} else {
			reloaded, err := NewStore(s.path)
			if err != nil {
				t.Fatal(err)
			}
			if reloaded.AuthUsers[userID] == nil || s.AuthUsers[userID] == nil {
				t.Fatal("password identity missing")
			}
			hash = reloaded.AuthUsers[userID].PasswordHash
			if s.AuthUsers[userID].PasswordHash != hash {
				t.Fatal("in-memory password diverged from disk")
			}
			for i, id := range cookies {
				key := sessionIDHash(id)
				if reloaded.Sessions[key] != nil {
					counts[i] = 1
				}
				if (s.Sessions[key] != nil) != (counts[i] == 1) {
					t.Fatal("in-memory session diverged from disk")
				}
			}
		}
		want := [3]int{1, 1, 1}
		if recovered {
			want[1] = 0
			if ok, _ := verifyPassword(hash, newPassword); !ok {
				t.Fatal("successful retry did not persist the new password")
			}
			if ok, _ := verifyPassword(hash, oldPassword); ok {
				t.Fatal("successful retry preserved the old password")
			}
		} else if hash != originalHash {
			t.Fatal("failed password change modified the persisted password")
		}
		if counts != want {
			t.Fatalf("durable current/sibling/foreign counts=%v, want %v", counts, want)
		}
	}
	call := func(method, path, body, cookie string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s HTTP=%d, want %d", method, path, rec.Code, want)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Fatal("password change or session probe emitted Set-Cookie")
		}
		return rec
	}
	var restore func()
	var before []byte
	if s.pg != nil {
		// Fail after the password UPDATE, at sibling deletion.
		trigger := "zillbill_recovery_" + newID()
		fn := trigger + "_fn"
		target := sessionIDHash(cookies[1])
		if _, err := s.pg.Exec(ctx, "CREATE FUNCTION "+fn+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+target+"' THEN RAISE EXCEPTION 'synthetic password recovery failure'; END IF; RETURN OLD; END $$"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = s.pg.Exec(ctx, "DROP TRIGGER IF EXISTS "+trigger+" ON auth_sessions")
			_, _ = s.pg.Exec(ctx, "DROP FUNCTION IF EXISTS "+fn+"()")
		})
		if _, err := s.pg.Exec(ctx, "CREATE TRIGGER "+trigger+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+fn+"()"); err != nil {
			t.Fatal(err)
		}
		restore = func() {
			if _, err := s.pg.Exec(ctx, "DROP TRIGGER "+trigger+" ON auth_sessions"); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		var err error
		before, err = os.ReadFile(s.path)
		if err != nil {
			t.Fatal(err)
		}
		// Block the atomic replacement's temporary write without changing the
		// existing durable file; remove the obstruction before retrying.
		if err := os.Mkdir(s.path+".tmp", 0700); err != nil {
			t.Fatal(err)
		}
		restore = func() {
			if err := os.Remove(s.path + ".tmp"); err != nil {
				t.Fatal(err)
			}
		}
	}
	const path = "/api/v1/customer/password/change"
	const body = `{"current_password":"OldPass123","new_password":"NewStrongPass123"}`
	failed := call(http.MethodPost, path, body, cookies[0], http.StatusServiceUnavailable)
	var publicError map[string]string
	if err := json.Unmarshal(failed.Body.Bytes(), &publicError); err != nil || len(publicError) != 1 || publicError["error"] != "Account management service unavailable. Please retry." {
		t.Fatal("failed password change did not return the expected generic 503")
	}
	checkState(false)
	if s.pg == nil {
		after, err := os.ReadFile(s.path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("failed password change modified durable JSON bytes")
		}
	}
	for _, cookie := range cookies {
		call(http.MethodGet, "/api/v1/auth/me", "", cookie, http.StatusOK)
	}
	restore()
	retry := call(http.MethodPost, path, body, cookies[0], http.StatusOK)
	var result struct {
		OK      bool `json:"ok"`
		Revoked int `json:"other_sessions_revoked"`
	}
	if err := json.Unmarshal(retry.Body.Bytes(), &result); err != nil || !result.OK || result.Revoked != 1 {
		t.Fatal("password retry did not report exactly one revoked session")
	}
	checkState(true)
	call(http.MethodGet, "/api/v1/auth/me", "", cookies[0], http.StatusOK)
	call(http.MethodGet, "/api/v1/auth/me", "", cookies[1], http.StatusUnauthorized)
	call(http.MethodGet, "/api/v1/auth/me", "", cookies[2], http.StatusOK)
}
