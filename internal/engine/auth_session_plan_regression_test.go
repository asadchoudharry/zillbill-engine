package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func regressionLegacyPasswordHash(password string) string {
	sum := sha256.Sum256([]byte("zillbill:" + password))
	return hex.EncodeToString(sum[:])
}

func newJSONSaveFailureStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s.path = filepath.Join(t.TempDir(), "blocked-state")
	if err := os.Mkdir(s.path, 0700); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestJSONAuthPersistenceFailuresRestoreIdentityState(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	t.Run("registration removes unsaved identity", func(t *testing.T) {
		s := newJSONSaveFailureStore(t)
		if _, err := s.RegisterAuthUser(ctx, "Owner", "register-failure@example.test", "", "Str0ngPass123", now); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("registration error=%v, want errAuthStoreUnavailable", err)
		}
		if len(s.AuthUsers) != 0 {
			t.Fatalf("unsaved registration left %d auth users", len(s.AuthUsers))
		}
	})

	t.Run("password migration removes unsaved identity", func(t *testing.T) {
		s := newJSONSaveFailureStore(t)
		if err := s.SetOwnPassword(ctx, "migration-failure@example.test", "Owner", "Str0ngPass123", now); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("password migration error=%v, want errAuthStoreUnavailable", err)
		}
		if len(s.AuthUsers) != 0 {
			t.Fatalf("unsaved password migration left %d auth users", len(s.AuthUsers))
		}
	})

	t.Run("failed attempt restores counters when persistence fails", func(t *testing.T) {
		s := newJSONSaveFailureStore(t)
		user := &AuthUser{ID: "auth-1", Email: "login-failure@example.test", Name: "Owner",
			PasswordHash: regressionLegacyPasswordHash("Str0ngPass123"), FailedAttempts: 3}
		s.AuthUsers[user.ID] = user
		if _, err := s.AuthenticateOwn(ctx, user.Email, "WrongPass123", now); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("failed login error=%v, want errAuthStoreUnavailable", err)
		}
		if user.FailedAttempts != 3 || user.LockedUntil != nil {
			t.Fatalf("failed login mutated memory after save failure: attempts=%d locked=%v", user.FailedAttempts, user.LockedUntil)
		}
	})

	t.Run("successful login restores expired lock state when reset cannot persist", func(t *testing.T) {
		s := newJSONSaveFailureStore(t)
		expired := now.Add(-time.Minute)
		user := &AuthUser{ID: "auth-2", Email: "reset-failure@example.test", Name: "Owner",
			PasswordHash: regressionLegacyPasswordHash("Str0ngPass123"), FailedAttempts: 2, LockedUntil: &expired}
		s.AuthUsers[user.ID] = user
		if _, err := s.AuthenticateOwn(ctx, user.Email, "Str0ngPass123", now); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("successful login reset error=%v, want errAuthStoreUnavailable", err)
		}
		if user.FailedAttempts != 2 || user.LockedUntil == nil || !user.LockedUntil.Equal(expired) {
			t.Fatalf("successful login reset mutated memory after save failure: attempts=%d locked=%v", user.FailedAttempts, user.LockedUntil)
		}
	})
}

func TestJSONCustomerProfileLinkedWritesRollbackTogether(t *testing.T) {
	s := newJSONSaveFailureStore(t)
	const email = "profile-rollback@example.test"
	account := &Account{ID: "account-1", Email: email, OwnerName: "Before", Restaurant: "Cafe", Slug: "cafe"}
	user := &AuthUser{ID: "auth-1", Email: email, Name: "Before", Phone: "111", PasswordHash: "test"}
	profile := &CustomerProfile{Email: email, DisplayName: "Before", Phone: "111"}
	storedSession := &StoredSession{Email: email, Name: "Before"}
	s.Accounts[account.ID] = account
	s.AuthUsers[user.ID] = user
	s.CustomerProfiles[email] = profile
	s.Sessions["session-1"] = storedSession

	if _, err := s.updateCustomerProfile(context.Background(), email, "After", "+1 (555) 123-4567", time.Now().UTC()); !errors.Is(err, errCustomerStoreUnavailable) {
		t.Fatalf("profile update error=%v, want errCustomerStoreUnavailable", err)
	}
	if account.OwnerName != "Before" || user.Name != "Before" || user.Phone != "111" ||
		profile.DisplayName != "Before" || profile.Phone != "111" || storedSession.Name != "Before" {
		t.Fatalf("linked JSON writes were not rolled back: account=%+v user=%+v profile=%+v session=%+v", account, user, profile, storedSession)
	}
}

func TestJSONAuthIdentityRejectsDuplicateAndNilRecords(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	if has, verified, err := s.authIdentity(context.Background(), "missing@example.test"); err != nil || has || verified {
		t.Fatalf("missing identity should remain a normal absence: has=%v verified=%v err=%v", has, verified, err)
	}
	s.AuthUsers["one"] = &AuthUser{ID: "one", Email: "same@example.test", PasswordHash: "hash"}
	s.AuthUsers["two"] = &AuthUser{ID: "two", Email: "SAME@example.test", PasswordHash: "hash"}
	if _, _, err := s.authIdentity(context.Background(), "same@example.test"); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("duplicate normalized identity error=%v, want errAuthStoreUnavailable", err)
	}
	delete(s.AuthUsers, "two")
	s.AuthUsers["nil"] = nil
	if _, _, err := s.authIdentity(context.Background(), "same@example.test"); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("nil identity record error=%v, want errAuthStoreUnavailable", err)
	}
}

func newJSONPlanChangeStore(t *testing.T) (*Store, string, *Account) {
	t.Helper()
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	account := &Account{ID: "plan-account", Email: "plan-owner@example.test", Restaurant: "Plan Cafe", Slug: "plan-cafe"}
	s.Accounts[account.ID] = account
	s.Subs["subscription-1"] = &Subscription{ID: "subscription-1", AccountID: account.ID, PlanID: "starter"}
	return s, account.Email, account
}

func TestJSONPlanChangeRejectsMissingDuplicateSubscriptionsAndPendingRows(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	t.Run("missing subscription", func(t *testing.T) {
		s, email, _ := newJSONPlanChangeStore(t)
		delete(s.Subs, "subscription-1")
		if _, _, err := s.requestPlanChange(ctx, email, "growth", now); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("missing subscription error=%v, want errCustomerStoreUnavailable", err)
		}
	})

	t.Run("duplicate subscription", func(t *testing.T) {
		s, email, account := newJSONPlanChangeStore(t)
		s.Subs["subscription-2"] = &Subscription{ID: "subscription-2", AccountID: account.ID, PlanID: "growth"}
		if _, _, err := s.requestPlanChange(ctx, email, "pro", now); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("duplicate subscription error=%v, want errCustomerStoreUnavailable", err)
		}
		if len(s.PlanChanges) != 0 {
			t.Fatalf("duplicate subscription created %d plan changes", len(s.PlanChanges))
		}
	})

	t.Run("duplicate pending requests", func(t *testing.T) {
		s, email, account := newJSONPlanChangeStore(t)
		s.PlanChanges = map[string]*PlanChangeRequest{
			"pending-1": {ID: "pending-1", AccountID: account.ID, FromPlan: "starter", ToPlan: "growth", Status: "pending"},
			"pending-2": {ID: "pending-2", AccountID: account.ID, FromPlan: "starter", ToPlan: "growth", Status: "pending"},
		}
		if _, _, err := s.requestPlanChange(ctx, email, "growth", now); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("duplicate pending request error=%v, want errCustomerStoreUnavailable", err)
		}
	})

	t.Run("failed JSON save removes pending request", func(t *testing.T) {
		s, email, _ := newJSONPlanChangeStore(t)
		s.path = filepath.Join(t.TempDir(), "blocked-state")
		if err := os.Mkdir(s.path, 0700); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.requestPlanChange(ctx, email, "growth", now); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("plan change save error=%v, want errCustomerStoreUnavailable", err)
		}
		if len(s.PlanChanges) != 0 {
			t.Fatalf("failed plan request left %d pending rows in memory", len(s.PlanChanges))
		}
	})
}

func runRegisterOnboardingRace(t *testing.T, signupStore, registerStore *Store, suffix string) {
	t.Helper()
	ctx := context.Background()
	email := "register-race-" + suffix + "@example.test"
	start := make(chan struct{})
	var wg sync.WaitGroup
	var registerErr, signupErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, registerErr = registerStore.RegisterAuthUser(ctx, "Race Owner", email, "", "Str0ngPass123", time.Now().UTC())
	}()
	go func() {
		defer wg.Done()
		<-start
		_, _, _, _, signupErr = signupStore.SignupPlan(email, "SignupPass123", "Race Cafe "+suffix, "starter", false, Onboarding{}, time.Now().UTC())
	}()
	close(start)
	wg.Wait()

	signupWon, registerWon := signupErr == nil, registerErr == nil
	if signupWon == registerWon {
		t.Fatalf("registration/signup race must have exactly one winner: signupErr=%v registerErr=%v", signupErr, registerErr)
	}
	if signupErr != nil && signupErr.Error() != "account already exists" {
		t.Fatalf("unexpected signup race error: %v", signupErr)
	}
	if registerErr != nil && !errors.Is(registerErr, errAuthExists) {
		t.Fatalf("unexpected registration race error: %v", registerErr)
	}

	wantAccounts, wantSubscriptions, wantTenants, wantAuthUsers := 0, 0, 0, 0
	if signupWon {
		wantAccounts, wantSubscriptions, wantTenants = 1, 1, 1
	}
	if registerWon {
		wantAuthUsers = 1
	}
	if signupStore.pg != nil {
		var accounts, subscriptions, tenants, authUsers int
		if err := signupStore.pg.QueryRow(ctx, "SELECT count(*) FROM accounts WHERE lower(email)=$1", email).Scan(&accounts); err != nil {
			t.Fatal(err)
		}
		if err := signupStore.pg.QueryRow(ctx, "SELECT count(*) FROM subscriptions s JOIN accounts a ON a.id=s.account_id WHERE lower(a.email)=$1", email).Scan(&subscriptions); err != nil {
			t.Fatal(err)
		}
		if err := signupStore.pg.QueryRow(ctx, "SELECT count(*) FROM tenants t JOIN accounts a ON a.id=t.account_id WHERE lower(a.email)=$1", email).Scan(&tenants); err != nil {
			t.Fatal(err)
		}
		if err := signupStore.pg.QueryRow(ctx, "SELECT count(*) FROM auth_users WHERE lower(email)=$1", email).Scan(&authUsers); err != nil {
			t.Fatal(err)
		}
		if accounts != wantAccounts || subscriptions != wantSubscriptions || tenants != wantTenants || authUsers != wantAuthUsers {
			t.Fatalf("race produced accounts=%d subscriptions=%d tenants=%d authUsers=%d; want %d/%d/%d/%d",
				accounts, subscriptions, tenants, authUsers, wantAccounts, wantSubscriptions, wantTenants, wantAuthUsers)
		}
		return
	}
	if len(signupStore.Accounts) != wantAccounts || len(signupStore.Subs) != wantSubscriptions ||
		len(signupStore.Tenants) != wantTenants || len(signupStore.AuthUsers) != wantAuthUsers {
		t.Fatalf("JSON race produced accounts=%d subscriptions=%d tenants=%d authUsers=%d; want %d/%d/%d/%d",
			len(signupStore.Accounts), len(signupStore.Subs), len(signupStore.Tenants), len(signupStore.AuthUsers),
			wantAccounts, wantSubscriptions, wantTenants, wantAuthUsers)
	}
}
func runSetPasswordOnboardingRace(t *testing.T, signupStore, passwordStore *Store, suffix string) {
	t.Helper()
	ctx := context.Background()
	email := "password-race-" + suffix + "@example.test"
	start := make(chan struct{})
	var wg sync.WaitGroup
	var passwordErr, signupErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		passwordErr = passwordStore.SetOwnPassword(ctx, email, "Race Owner", "Str0ngPass123", time.Now().UTC())
	}()
	go func() {
		defer wg.Done()
		<-start
		_, _, _, _, signupErr = signupStore.SignupPlan(email, "SignupPass123", "Migration Cafe "+suffix, "starter", false, Onboarding{}, time.Now().UTC())
	}()
	close(start)
	wg.Wait()
	if passwordErr != nil {
		t.Fatalf("password migration must succeed in either serialized order: %v", passwordErr)
	}
	if signupErr != nil && signupErr.Error() != "account already exists" {
		t.Fatalf("unexpected onboarding/password migration race error: %v", signupErr)
	}
	wantAccounts, wantSubscriptions, wantTenants := 0, 0, 0
	if signupErr == nil {
		wantAccounts, wantSubscriptions, wantTenants = 1, 1, 1
	}
	if signupStore.pg != nil {
		var accounts, subscriptions, tenants, authUsers int
		if err := signupStore.pg.QueryRow(ctx, "SELECT count(*) FROM accounts WHERE lower(email)=$1", email).Scan(&accounts); err != nil {
			t.Fatal(err)
		}
		if err := signupStore.pg.QueryRow(ctx, "SELECT count(*) FROM subscriptions s JOIN accounts a ON a.id=s.account_id WHERE lower(a.email)=$1", email).Scan(&subscriptions); err != nil {
			t.Fatal(err)
		}
		if err := signupStore.pg.QueryRow(ctx, "SELECT count(*) FROM tenants t JOIN accounts a ON a.id=t.account_id WHERE lower(a.email)=$1", email).Scan(&tenants); err != nil {
			t.Fatal(err)
		}
		if err := signupStore.pg.QueryRow(ctx, "SELECT count(*) FROM auth_users WHERE lower(email)=$1", email).Scan(&authUsers); err != nil {
			t.Fatal(err)
		}
		if accounts != wantAccounts || subscriptions != wantSubscriptions || tenants != wantTenants || authUsers != 1 {
			t.Fatalf("migration race produced accounts=%d subscriptions=%d tenants=%d authUsers=%d; want %d/%d/%d/1",
				accounts, subscriptions, tenants, authUsers, wantAccounts, wantSubscriptions, wantTenants)
		}
		return
	}
	if len(signupStore.Accounts) != wantAccounts || len(signupStore.Subs) != wantSubscriptions ||
		len(signupStore.Tenants) != wantTenants || len(signupStore.AuthUsers) != 1 {
		t.Fatalf("JSON migration race produced accounts=%d subscriptions=%d tenants=%d authUsers=%d; want %d/%d/%d/1",
			len(signupStore.Accounts), len(signupStore.Subs), len(signupStore.Tenants), len(signupStore.AuthUsers),
			wantAccounts, wantSubscriptions, wantTenants)
	}
}
func TestJSONRegistrationAndPasswordMigrationSerializeWithOnboarding(t *testing.T) {
	registerStore, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	runRegisterOnboardingRace(t, registerStore, registerStore, "json")
	// Use a fresh store for the independent password-migration race so the
	// first race's account/auth rows cannot contaminate absolute record counts.
	passwordStore, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	runSetPasswordOnboardingRace(t, passwordStore, passwordStore, "json")
}

func TestPostgresRegistrationAndPasswordMigrationSerializeWithOnboarding(t *testing.T) {
	signupStore, identityStore := billingTestStores(t)
	runRegisterOnboardingRace(t, signupStore, identityStore, "postgres")
	runSetPasswordOnboardingRace(t, signupStore, identityStore, "postgres")
}

func TestPostgresAuthFailedAttemptWriteFailureReturnsUnavailable(t *testing.T) {
	s, other := billingTestStores(t)
	ctx := context.Background()
	f := seedBillingFixture(t, s, "auth-update-failure", time.Now().UTC())
	email := f.slug + "@example.test"
	if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,$4)",
		newID(), email, regressionLegacyPasswordHash("CorrectPass123"), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "CREATE FUNCTION fail_auth_user_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'forced auth user update failure'; END $$"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "CREATE TRIGGER fail_auth_user_update BEFORE UPDATE ON auth_users FOR EACH ROW EXECUTE FUNCTION fail_auth_user_update()"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.AuthenticateOwn(ctx, email, "WrongPass123", time.Now().UTC()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("failed-attempt update error=%v, want errAuthStoreUnavailable", err)
	}
	if _, err := s.pg.Exec(ctx, "UPDATE auth_users SET failed_attempts=2,locked_until=now()-interval '1 minute' WHERE email=$1", email); err == nil {
		t.Fatal("test trigger unexpectedly allowed auth_users update")
	}
	// Read the persisted state after both attempted writes. The trigger prevents
	// mutation, so the original counters and expired lock remain unchanged.
	var attempts int
	var locked *time.Time
	if err := s.pg.QueryRow(ctx, "SELECT failed_attempts,locked_until FROM auth_users WHERE email=$1", email).Scan(&attempts, &locked); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 || locked != nil {
		t.Fatalf("failed-attempt update changed state: attempts=%d locked=%v", attempts, locked)
	}

	h := HandlerWithConfig(other, OIDCConfig{AuthMode: "own", LoginRateLimit: -1, SignupRateLimit: -1})
	rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/login",
		"{\"email\":\""+email+"\",\"password\":\"WrongPass123\"}", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("login storage failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
	}
}

func TestPostgresProfileLinkedWriteFailureRollsBackWholeTransaction(t *testing.T) {
	s, other := billingTestStores(t)
	ctx := context.Background()
	f := seedBillingFixture(t, s, "profile-linked-rollback", time.Now().UTC())
	email := f.slug + "@example.test"
	if _, err := s.pg.Exec(ctx, "UPDATE accounts SET owner_name='Before' WHERE id=$1", f.account); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Before','111','test-hash',now())", newID(), email); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "INSERT INTO auth_sessions(id_hash,email,name,master_admin,expires_at) VALUES($1,$2,'Before',false,now()+interval '1 hour')", newID(), email); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "ALTER TABLE auth_sessions RENAME TO auth_sessions_unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.updateCustomerProfile(ctx, email, "After", "+1 (555) 123-4567", time.Now().UTC()); !errors.Is(err, errCustomerStoreUnavailable) {
		t.Fatalf("linked profile write error=%v, want errCustomerStoreUnavailable", err)
	}
	var profiles int
	if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM customer_profiles WHERE email=$1", email).Scan(&profiles); err != nil {
		t.Fatal(err)
	}
	var ownerName, authName, authPhone, sessionName string
	if err := s.pg.QueryRow(ctx, "SELECT owner_name FROM accounts WHERE id=$1", f.account).Scan(&ownerName); err != nil {
		t.Fatal(err)
	}
	if err := s.pg.QueryRow(ctx, "SELECT name,phone FROM auth_users WHERE email=$1", email).Scan(&authName, &authPhone); err != nil {
		t.Fatal(err)
	}
	if err := s.pg.QueryRow(ctx, "SELECT name FROM auth_sessions_unavailable WHERE email=$1", email).Scan(&sessionName); err != nil {
		t.Fatal(err)
	}
	if profiles != 0 || ownerName != "Before" || authName != "Before" || authPhone != "111" || sessionName != "Before" {
		t.Fatalf("linked transaction partially committed: profiles=%d owner=%q auth=(%q,%q) session=%q", profiles, ownerName, authName, authPhone, sessionName)
	}
}

func TestPostgresPlanChangeRejectsAmbiguousSubscriptionAndPendingRows(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	t.Run("missing subscription", func(t *testing.T) {
		s, other := billingTestStores(t)
		f := seedBillingFixture(t, s, "plan-missing-sub", now)
		if _, err := s.pg.Exec(ctx, "DELETE FROM subscriptions WHERE account_id=$1", f.account); err != nil {
			t.Fatal(err)
		}
		if _, _, err := other.requestPlanChange(ctx, f.slug+"@example.test", "pro", now); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("missing subscription error=%v, want errCustomerStoreUnavailable", err)
		}
	})
	t.Run("duplicate subscription", func(t *testing.T) {
		s, other := billingTestStores(t)
		f := seedBillingFixture(t, s, "plan-duplicate-sub", now)
		if _, err := s.pg.Exec(ctx, "INSERT INTO subscriptions(id,account_id,status,plan_id,monthly_paisa,trial_ends_at,current_period_end) VALUES($1,$2,'trial','growth',1200000,$3,$3)",
			newID(), f.account, f.end); err != nil {
			t.Fatal(err)
		}
		if _, _, err := other.requestPlanChange(ctx, f.slug+"@example.test", "pro", now); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("duplicate subscription error=%v, want errCustomerStoreUnavailable", err)
		}
	})
	t.Run("duplicate pending requests", func(t *testing.T) {
		s, other := billingTestStores(t)
		f := seedBillingFixture(t, s, "plan-duplicate-pending", now)
		if _, err := s.pg.Exec(ctx, "DROP INDEX customer_plan_changes_pending_idx"); err != nil {
			t.Fatal(err)
		}
		pro, err := PlanByID("pro")
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if _, err := s.pg.Exec(ctx, "INSERT INTO customer_plan_changes(id,account_id,from_plan,to_plan,quoted_monthly_paisa,status,created_at) VALUES($1,$2,'growth','pro',$3,'pending',$4)",
				newID(), f.account, pro.MonthlyPaisa, now.Add(time.Duration(i)*time.Second)); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := other.requestPlanChange(ctx, f.slug+"@example.test", "pro", now); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("duplicate pending rows error=%v, want errCustomerStoreUnavailable", err)
		}
	})
}


func newPersistedJSONSnapshotStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "zillbill-state.json")
	s, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	return s, path
}

func breakJSONSaveWithoutChangingExistingSnapshot(s *Store, path string) {
	// The persisted snapshot remains a regular file. Its child path cannot be
	// written, so save fails before it can replace the original snapshot.
	s.path = filepath.Join(path, "blocked-child")
}

func TestJSONRegistrationAndProfileFailuresPreservePersistedFileSnapshot(t *testing.T) {
	t.Run("registration", func(t *testing.T) {
		s, path := newPersistedJSONSnapshotStore(t)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		breakJSONSaveWithoutChangingExistingSnapshot(s, path)
		if _, err := s.RegisterAuthUser(context.Background(), "Owner", "snapshot-register@example.test", "", "Str0ngPass123", time.Now().UTC()); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("registration failure=%v, want errAuthStoreUnavailable", err)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) || len(s.AuthUsers) != 0 {
			t.Fatal("registration failure changed persisted snapshot or retained unsaved identity")
		}
	})

	t.Run("profile linked records", func(t *testing.T) {
		s, path := newPersistedJSONSnapshotStore(t)
		email := "snapshot-profile@example.test"
		account := &Account{ID: "snapshot-account", Email: email, OwnerName: "Before", Restaurant: "Cafe", Slug: "snapshot-cafe"}
		user := &AuthUser{ID: "snapshot-auth", Email: email, Name: "Before", Phone: "111", PasswordHash: "test"}
		profile := &CustomerProfile{Email: email, DisplayName: "Before", Phone: "111"}
		storedSession := &StoredSession{Email: email, Name: "Before"}
		s.Accounts[account.ID] = account
		s.AuthUsers[user.ID] = user
		s.CustomerProfiles[email] = profile
		s.Sessions["snapshot-session"] = storedSession
		if err := s.save(); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		breakJSONSaveWithoutChangingExistingSnapshot(s, path)
		if _, err := s.updateCustomerProfile(context.Background(), email, "After", "+1 (555) 123-4567", time.Now().UTC()); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("profile update failure=%v, want errCustomerStoreUnavailable", err)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Fatal("profile update failure changed persisted JSON snapshot")
		}
		if account.OwnerName != "Before" || user.Name != "Before" || user.Phone != "111" ||
			profile.DisplayName != "Before" || profile.Phone != "111" || storedSession.Name != "Before" {
			t.Fatal("profile update failure did not restore every linked in-memory record")
		}
	})
}

func TestJSONPasswordResetFailurePreservesPersistedSnapshotAndSessions(t *testing.T) {
	s, path := newPersistedJSONSnapshotStore(t)
	now := time.Now().UTC()
	email := "snapshot-reset@example.test"
	locked := now.Add(time.Hour)
	user := &AuthUser{ID: "snapshot-reset-auth", Email: email, Name: "Owner",
		PasswordHash: regressionLegacyPasswordHash("OldStr0ngPass123"), FailedAttempts: 4, LockedUntil: &locked}
	s.AuthUsers[user.ID] = user
	s.Sessions["snapshot-reset-session"] = &StoredSession{Email: email, Name: "Owner"}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	resetToken, err := s.issueAuthToken(email, "reset", now)
	if err != nil {
		t.Fatal(err)
	}
	verifyToken, err := s.issueAuthToken(email, "verify", now)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	breakJSONSaveWithoutChangingExistingSnapshot(s, path)
	if _, err := s.consumeAuthToken(context.Background(), resetToken, "reset", "NewStr0ngPass123", now); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("reset failure=%v, want errAuthStoreUnavailable", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("password reset failure changed persisted JSON snapshot")
	}
	if user.PasswordHash != regressionLegacyPasswordHash("OldStr0ngPass123") ||
		user.FailedAttempts != 4 || user.LockedUntil == nil || !user.LockedUntil.Equal(locked) || user.EmailVerified {
		t.Fatal("password reset failure did not restore auth-user state")
	}
	if s.Sessions["snapshot-reset-session"] == nil || len(s.AuthTokens) != 2 ||
		s.AuthTokens["reset:"+email] == nil || s.AuthTokens["verify:"+email] == nil {
		t.Fatal("password reset failure did not restore sessions and all reset/verify tokens")
	}
	_ = verifyToken
}

func TestPostgresAuthSuccessfulLoginCounterResetFailureReturnsUnavailable(t *testing.T) {
	s, other := billingTestStores(t)
	ctx := context.Background()
	f := seedBillingFixture(t, s, "auth-reset-counter-failure", time.Now().UTC())
	email := f.slug + "@example.test"
	if _, err := s.pg.Exec(ctx, `INSERT INTO auth_users(id,email,name,phone,password_hash,failed_attempts,locked_until,created_at)
		VALUES($1,$2,'Owner','111',$3,3,now()-interval '1 minute',now())`,
		newID(), email, regressionLegacyPasswordHash("CorrectPass123")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "CREATE FUNCTION fail_auth_user_success_reset() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'forced successful login reset failure'; END $$"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "CREATE TRIGGER fail_auth_user_success_reset BEFORE UPDATE ON auth_users FOR EACH ROW EXECUTE FUNCTION fail_auth_user_success_reset()"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := other.AuthenticateOwn(ctx, email, "CorrectPass123", now); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("successful login reset error=%v, want errAuthStoreUnavailable", err)
	}
	var attempts int
	var locked time.Time
	if err := s.pg.QueryRow(ctx, "SELECT failed_attempts,locked_until FROM auth_users WHERE email=$1", email).Scan(&attempts, &locked); err != nil {
		t.Fatal(err)
	}
	if attempts != 3 || !locked.Before(now) {
		t.Fatalf("failed successful-login reset changed persisted state: attempts=%d locked=%v", attempts, locked)
	}
	h := HandlerWithConfig(other, OIDCConfig{AuthMode: "own", LoginRateLimit: -1, SignupRateLimit: -1})
	rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/login",
		`{"email":"`+email+`","password":"CorrectPass123"}`, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("successful-login storage failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
	}
}

func TestPostgresPasswordResetTransactionRollsBackTokenPasswordAndSessions(t *testing.T) {
	s, other := billingTestStores(t)
	ctx := context.Background()
	f := seedBillingFixture(t, s, "password-reset-rollback", time.Now().UTC())
	email := f.slug + "@example.test"
	oldHash := regressionLegacyPasswordHash("OldStr0ngPass123")
	if _, err := s.pg.Exec(ctx, `INSERT INTO auth_users(id,email,name,phone,password_hash,failed_attempts,locked_until,created_at)
		VALUES($1,$2,'Owner','111',$3,4,now()+interval '1 hour',now())`, newID(), email, oldHash); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, `INSERT INTO auth_sessions(id_hash,email,name,master_admin,expires_at,session_id)
		VALUES($1,$2,'Owner',false,now()+interval '1 hour',$3)`, newID(), email, newID()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	token, err := s.issueAuthToken(email, "reset", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "CREATE FUNCTION fail_auth_session_reset_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'forced auth session delete failure'; END $$"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pg.Exec(ctx, "CREATE TRIGGER fail_auth_session_reset_delete BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION fail_auth_session_reset_delete()"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.consumeAuthToken(ctx, token, "reset", "NewStr0ngPass123", now); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("reset transaction failure=%v, want errAuthStoreUnavailable", err)
	}
	var passwordHash string
	var attempts, tokens, sessions int
	var verified bool
	if err := s.pg.QueryRow(ctx, "SELECT password_hash,failed_attempts,email_verified FROM auth_users WHERE email=$1", email).Scan(&passwordHash, &attempts, &verified); err != nil {
		t.Fatal(err)
	}
	if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_tokens WHERE email=$1 AND purpose='reset'", email).Scan(&tokens); err != nil {
		t.Fatal(err)
	}
	if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE email=$1", email).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if passwordHash != oldHash || attempts != 4 || verified || tokens != 1 || sessions != 1 {
		t.Fatalf("reset partially committed: hashChanged=%v attempts=%d verified=%v tokens=%d sessions=%d",
			passwordHash != oldHash, attempts, verified, tokens, sessions)
	}
	h := HandlerWithConfig(other, OIDCConfig{AuthMode: "own", LoginRateLimit: -1, SignupRateLimit: -1})
	rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/reset/confirm",
		`{"token":"`+token+`","password":"NewStr0ngPass123"}`, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("reset route failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
	}
}

func regressionCustomerRoutes(t *testing.T, s *Store, email string) (http.Handler, string) {
	t.Helper()
	auth := newAuthService(OIDCConfig{AuthMode: "both"}, nil)
	auth.store = s
	rec := httptest.NewRecorder()
	if _, err := auth.createSession(rec, email, "Regression Owner", 0); err != nil {
		t.Fatal(err)
	}
	cookie := sessionCookieValue(t, rec)
	mux := http.NewServeMux()
	registerCustomerRoutes(mux, s, auth)
	registerPlanReviewRoutes(mux, s, func(next http.HandlerFunc) http.HandlerFunc { return next })
	return mux, cookie
}

func TestJSONPlanChangeListAndResolveStorageFailuresMapTo503(t *testing.T) {
	s, email, account := newJSONPlanChangeStore(t)
	pending := &PlanChangeRequest{ID: "pending-storage", AccountID: account.ID, FromPlan: "starter",
		ToPlan: "growth", Status: "pending", CreatedAt: time.Now().UTC()}
	s.PlanChanges = map[string]*PlanChangeRequest{pending.ID: pending}
	h, cookie := regressionCustomerRoutes(t, s, email)

	s.PlanChanges["corrupt"] = nil
	rec := ownAuthCall(t, h, http.MethodGet, "/api/v1/customer/plan-change", "", cookie)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("corrupt plan list HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
	}
	delete(s.PlanChanges, "corrupt")

	s.path = filepath.Join(t.TempDir(), "blocked-state")
	if err := os.Mkdir(s.path, 0700); err != nil {
		t.Fatal(err)
	}
	rec = ownAuthCall(t, h, http.MethodPost, "/api/v1/customer/plan-change/"+pending.ID+"/withdraw", "{}", cookie)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("plan resolve persistence failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
	}
	if s.PlanChanges[pending.ID].Status != "pending" {
		t.Fatal("failed JSON plan resolve changed pending request in memory")
	}
}

func TestPostgresPlanChangeListAndResolveStorageFailuresMapTo503(t *testing.T) {
	s, other := billingTestStores(t)
	ctx := context.Background()
	f := seedBillingFixture(t, s, "plan-route-storage-failure", time.Now().UTC())
	plan, err := PlanByID("pro")
	if err != nil {
		t.Fatal(err)
	}
	requestID := newID()
	if _, err := s.pg.Exec(ctx, `INSERT INTO customer_plan_changes(id,account_id,from_plan,to_plan,quoted_monthly_paisa,status,created_at)
		VALUES($1,$2,'growth','pro',$3,'pending',now())`, requestID, f.account, plan.MonthlyPaisa); err != nil {
		t.Fatal(err)
	}
	h, cookie := regressionCustomerRoutes(t, other, f.slug+"@example.test")
	if _, err := s.pg.Exec(ctx, "ALTER TABLE customer_plan_changes RENAME TO customer_plan_changes_unavailable"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, body, cookie string
	}{
		{http.MethodGet, "/api/v1/customer/plan-change", "", cookie},
		{http.MethodPost, "/api/v1/customer/plan-change/"+requestID+"/withdraw", "{}", cookie},
		{http.MethodGet, "/api/v1/admin/plan-changes", "", ""},
		{http.MethodPost, "/api/v1/admin/plan-changes/"+requestID+"/decline", `{"reason":"test failure mapping"}`, ""},
	} {
		rec := ownAuthCall(t, h, tc.method, tc.path, tc.body, tc.cookie)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s storage failure HTTP=%d body=%s, want 503", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}


// Durable session persistence and revocation failure-injection regressions.
func TestJSONDurableSessionPersistenceAndRevocationRollback(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	t.Run("create does not leave an unpersisted session", func(t *testing.T) {
		s := newJSONSaveFailureStore(t)
		a := newAuthService(OIDCConfig{}, nil)
		a.store = s
		sess := &session{Email: "session@example.test", Name: "Owner", ExpiresAt: now.Add(time.Hour)}
		if err := a.persistSession("cookie-secret", sess); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("persist error=%v, want errAuthStoreUnavailable", err)
		}
		if len(s.Sessions) != 0 {
			t.Fatalf("failed persistence left %d sessions in memory", len(s.Sessions))
		}
	})
	t.Run("single revoke restores record after failed save", func(t *testing.T) {
		s := newJSONSaveFailureStore(t)
		s.Sessions["hash-one"] = &StoredSession{Email: "session@example.test", SessionID: "public-one", ExpiresAt: now.Add(time.Hour)}
		if revoked, err := s.revokeManagedSession(ctx, "session@example.test", "public-one"); revoked || !errors.Is(err, errAuthStoreUnavailable) {
			// Failure is injected by save(); the exact public result must be
			// an error and the original session must remain present.
			t.Fatalf("revoke result=(%v,%v)", revoked, err)
		}
		if s.Sessions["hash-one"] == nil {
			t.Fatal("failed single-session revoke lost the original record")
		}
	})
	t.Run("bulk revoke restores all records after failed save", func(t *testing.T) {
		s := newJSONSaveFailureStore(t)
		s.Sessions["current"] = &StoredSession{Email: "session@example.test", SessionID: "current", ExpiresAt: now.Add(time.Hour)}
		s.Sessions["other-a"] = &StoredSession{Email: "session@example.test", SessionID: "other-a", ExpiresAt: now.Add(time.Hour)}
		s.Sessions["other-b"] = &StoredSession{Email: "session@example.test", SessionID: "other-b", ExpiresAt: now.Add(time.Hour)}
		count, err := s.revokeOtherManagedSessions(ctx, "session@example.test", "current")
		if count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("bulk revoke result=(%d,%v), want storage unavailable", count, err)
		}
		if len(s.Sessions) != 3 {
			t.Fatalf("bulk revoke rollback retained %d sessions, want 3", len(s.Sessions))
		}
	})
}

func TestJSONDurableSessionConcurrentCreateLookupAndRevoke(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	const total = 32
	ids := make(chan string, total)
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := "cookie-" + strconv.Itoa(i)
			sess := &session{Email: "race@example.test", Name: "Owner", ExpiresAt: time.Now().Add(time.Hour)}
			if err := a.persistSession(id, sess); err != nil { t.Errorf("persist: %v", err); return }
			loaded, err := a.loadStoredSessionResult(id)
			if err != nil || loaded == nil || loaded.Email != sess.Email { t.Errorf("load result=(%+v,%v)", loaded, err); return }
			ids <- id
		}(i)
	}
	wg.Wait()
	close(ids)
	for id := range ids {
		if err := a.deleteStoredSession(id); err != nil { t.Errorf("delete: %v", err) }
	}
	if len(s.Sessions) != 0 {
		t.Fatalf("concurrent create/delete left %d durable sessions", len(s.Sessions))
	}
}


// HTTP authentication status and cookie invalidation acceptance for durable
// JSON-backed sessions. Storage outage is injected by switching the auth
// service to a closed PostgreSQL pool after handler construction.
func TestDurableSessionHTTPStatusAndCookieInvalidation(t *testing.T) {
 s,err:=NewStore(""); if err!=nil {t.Fatal(err)}
 auth:=newAuthService(OIDCConfig{},nil)
 h:=handlerWithAuth(s,OIDCConfig{},auth)
 now:=time.Now().UTC()
 // No cookie is genuinely unauthenticated.
 req:=httptest.NewRequest(http.MethodGet,"/api/v1/auth/me",nil)
 rec:=httptest.NewRecorder();h.ServeHTTP(rec,req)
 if rec.Code!=http.StatusUnauthorized {t.Fatalf("missing auth/me=%d want 401",rec.Code)}
 // A logged-in non-master session is authenticated but forbidden at admin.
 sess:=&session{Email:"regular@example.test",ExpiresAt:now.Add(time.Hour)}
 auth.sessions["memory-session"]=sess
 req=httptest.NewRequest(http.MethodGet,"/api/v1/admin/overview",nil)
 req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:"memory-session"})
 rec=httptest.NewRecorder();h.ServeHTTP(rec,req)
 if rec.Code!=http.StatusForbidden {t.Fatalf("non-master admin=%d want 403",rec.Code)}
 // A durable cookie plus unavailable PostgreSQL must return 503.
 pool,err:=pgxpool.New(context.Background(),"postgres://test:test@127.0.0.1:1/zillbill?sslmode=disable&connect_timeout=1")
 if err!=nil {t.Fatal(err)}
 pool.Close()
 auth.store=&Store{pg:pool}
 req=httptest.NewRequest(http.MethodGet,"/api/v1/auth/me",nil)
 req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:"durable-cookie"})
 rec=httptest.NewRecorder();h.ServeHTTP(rec,req)
 if rec.Code!=http.StatusServiceUnavailable {t.Fatalf("store outage auth/me=%d want 503",rec.Code)}
}

func TestLogoutClearsHostOnlyAndDomainCookiesAfterRevocation(t *testing.T) {
 s,err:=NewStore("");if err!=nil{t.Fatal(err)}
 auth:=newAuthService(OIDCConfig{},nil);auth.store=s
 expires:=time.Now().Add(time.Hour)
 for _,id:=range []string{"host-cookie","domain-cookie"} {
  if err:=auth.persistSession(id,&session{Email:"owner@example.test",ExpiresAt:expires});err!=nil{t.Fatal(err)}
 }
 req:=httptest.NewRequest(http.MethodPost,"/api/v1/auth/logout",nil)
 req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:"host-cookie"})
 req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:"domain-cookie"})
 rec:=httptest.NewRecorder();auth.handleLogout(rec,req)
 if rec.Code!=http.StatusOK {t.Fatalf("logout=%d body=%s",rec.Code,rec.Body)}
 if len(s.Sessions)!=0 {t.Fatalf("logout left %d persisted sessions",len(s.Sessions))}
 cookies:=rec.Result().Cookies()
 clears:=0
 for _,c:=range cookies {if c.Name==sessionCookieName && c.MaxAge<0 {clears++}}
 if clears!=2 {t.Fatalf("logout emitted %d session-cookie invalidations, want host-only and domain",clears)}
}


func TestLogoutMultiCookieRevocationRollsBackAsOneOperation(t *testing.T) {
 s,err:=NewStore("");if err!=nil{t.Fatal(err)}
 s.path=filepath.Join(t.TempDir(),"missing-parent","sessions.json")
 auth:=newAuthService(OIDCConfig{},nil);auth.store=s
 now:=time.Now().Add(time.Hour)
 for _,id:=range []string{"host-cookie","domain-cookie"} {
  if err:=auth.persistSession(id,&session{Email:"owner@example.test",ExpiresAt:now});err==nil {t.Fatal("expected persistence failure with missing parent")}
 }
 // Use a valid store first, then make the destination unwritable by moving
 // its parent out of the way; the revoke save must fail without partial map loss.
 good,err:=NewStore("");if err!=nil{t.Fatal(err)}
 dir:=t.TempDir();good.path=filepath.Join(dir,"sessions.json")
 auth.store=good
 for _,id:=range []string{"host-cookie","domain-cookie"} {
  if err:=auth.persistSession(id,&session{Email:"owner@example.test",ExpiresAt:now});err!=nil{t.Fatal(err)}
 }
 if err:=os.Remove(good.path);err!=nil{t.Fatal(err)}
 if err:=os.Mkdir(good.path,0700);err!=nil{t.Fatal(err)}
 req:=httptest.NewRequest(http.MethodPost,"/api/v1/auth/logout",nil)
 req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:"host-cookie"})
 req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:"domain-cookie"})
 rec:=httptest.NewRecorder();auth.handleLogout(rec,req)
 if rec.Code!=http.StatusServiceUnavailable {t.Fatalf("logout failure status=%d want 503",rec.Code)}
 if len(good.Sessions)!=2 {t.Fatalf("failed atomic logout left %d sessions, want 2",len(good.Sessions))}
 if len(rec.Result().Cookies())!=0 {t.Fatal("failed logout emitted cookie invalidation headers")}
}

func TestCurrentIndividualSessionRevocationClearsBothCookieScopes(t *testing.T) {
 s,err:=NewStore("");if err!=nil{t.Fatal(err)}
 auth:=newAuthService(OIDCConfig{},nil);auth.store=s
 h:=handlerWithAuth(s,OIDCConfig{},auth)
 id:="current-session-cookie"
 sess:=&session{Email:"owner@example.test",SessionID:"public-current",ExpiresAt:time.Now().Add(time.Hour)}
 if err:=auth.persistSession(id,sess);err!=nil{t.Fatal(err)}
 req:=httptest.NewRequest(http.MethodDelete,"/api/v1/customer/sessions/public-current",nil)
 req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:id})
 rec:=httptest.NewRecorder();h.ServeHTTP(rec,req)
 if rec.Code!=http.StatusOK {t.Fatalf("current revoke=%d %s",rec.Code,rec.Body)}
 if len(s.Sessions)!=0 {t.Fatalf("current session remains persisted")}
 clears:=0;for _,cookie:=range rec.Result().Cookies(){if cookie.Name==sessionCookieName&&cookie.MaxAge<0{clears++}}
 if clears!=2 {t.Fatalf("current revoke emitted %d invalidation cookies, want 2",clears)}
}


func TestAuthorizationHandlersReturn503OnSessionStoreOutage(t *testing.T) {
 s,err:=NewStore("");if err!=nil{t.Fatal(err)}
 auth:=newAuthService(OIDCConfig{AuthMode:"both"},newOIDCVerifier(OIDCConfig{AuthMode:"both"}))
 h:=handlerWithAuth(s,OIDCConfig{AuthMode:"both"},auth)
 pool,err:=pgxpool.New(context.Background(),"postgres://test:test@127.0.0.1:1/zillbill?sslmode=disable&connect_timeout=1")
 if err!=nil{t.Fatal(err)}
 pool.Close()
 auth.store=&Store{pg:pool}
 cases:=[]struct{name,method,path,body string}{
  {"customer invoices",http.MethodGet,"/api/v1/customer/invoices",""},
  {"customer profile read",http.MethodGet,"/api/v1/customer/profile",""},
  {"customer profile update",http.MethodPut,"/api/v1/customer/profile",`{"display_name":"Owner"}`},
  {"customer sessions list",http.MethodGet,"/api/v1/customer/sessions",""},
  {"customer sessions bulk revoke",http.MethodDelete,"/api/v1/customer/sessions",""},
  {"customer session individual revoke",http.MethodDelete,"/api/v1/customer/sessions/public-id",""},
  {"customer password change",http.MethodPost,"/api/v1/customer/password/change",`{"current_password":"old","new_password":"NewStr0ngPassword"}`},
  {"customer security events",http.MethodGet,"/api/v1/customer/security-events",""},
  {"verification resend",http.MethodPost,"/api/v1/auth/verify/resend","{}"},
  {"onboarding",http.MethodPost,"/api/v1/onboarding","{}"},
  {"dashboard",http.MethodGet,"/api/v1/dashboard",""},
 }
 for _,tc:=range cases{t.Run(tc.name,func(t *testing.T){
  req:=httptest.NewRequest(tc.method,tc.path,strings.NewReader(tc.body))
  req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:"opaque-session"})
  rec:=httptest.NewRecorder();h.ServeHTTP(rec,req)
  if rec.Code!=http.StatusServiceUnavailable{t.Fatalf("%s %s status=%d body=%s want 503",tc.method,tc.path,rec.Code,rec.Body)}
 })}
}


func TestPostgresDeleteStoredSessionsRollsBackAllCookiesOnFailure(t *testing.T) {
 dsn:=os.Getenv("ZILLBILL_TEST_DATABASE_URL")
 if dsn=="" { t.Skip("requires disposable PostgreSQL database") }
 ctx:=context.Background()
 s,err:=NewPostgresStore(ctx,dsn);if err!=nil{t.Fatal(err)};defer s.Close()
 ids:=[]string{"pg-logout-first-"+newID(),"pg-logout-second-"+newID()}
 expiry:=time.Now().Add(time.Hour)
 for _,id:=range ids { if err:=(&authService{store:s}).persistSession(id,&session{Email:"atomic-logout@example.test",ExpiresAt:expiry});err!=nil{t.Fatal(err)} }
 secondHash:=sessionIDHash(ids[1])
 triggerName:="zillbill_test_fail_delete_"+newID()
 functionName:=triggerName+"_fn"
 if _,err:=s.pg.Exec(ctx,"CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+secondHash+"' THEN RAISE EXCEPTION 'injected delete failure'; END IF; RETURN OLD; END $$");err!=nil{t.Fatal(err)}
 if _,err:=s.pg.Exec(ctx,"CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()");err!=nil{t.Fatal(err)}
 t.Cleanup(func(){_,_=s.pg.Exec(context.Background(),"DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions");_,_=s.pg.Exec(context.Background(),"DROP FUNCTION IF EXISTS "+functionName+"()");_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)",sessionIDHash(ids[0]),sessionIDHash(ids[1]))})
 if err:=s.deleteStoredSessions(ids);!errors.Is(err,errAuthStoreUnavailable){t.Fatalf("deleteStoredSessions error=%v want unavailable",err)}
 for _,id:=range ids {
  var count int
  if err:=s.pg.QueryRow(ctx,"SELECT count(*) FROM auth_sessions WHERE id_hash=$1",sessionIDHash(id)).Scan(&count);err!=nil{t.Fatal(err)}
  if count!=1{t.Fatalf("session %q count=%d after failed transaction; want 1",id,count)}
 }
}


func TestOIDCAuthorizeReturns503WhenDurableSessionStoreUnavailable(t *testing.T) {
 cfg:=OIDCConfig{AuthMode:"both",Issuer:"https://issuer.example.test",ClientID:"rektrs-pos-web",ClientSecret:"test-secret"}
 auth:=newAuthService(cfg,nil)
 s,err:=NewStore("");if err!=nil{t.Fatal(err)}
 h:=handlerWithAuth(s,cfg,auth)
 pool,err:=pgxpool.New(context.Background(),"postgres://test:test@127.0.0.1:1/zillbill?sslmode=disable&connect_timeout=1")
 if err!=nil{t.Fatal(err)};pool.Close();auth.store=&Store{pg:pool}
 verifier:="test-verifier-0123456789-0123456789-0123456789"
 sum:=sha256.Sum256([]byte(verifier))
 challenge:=base64.RawURLEncoding.EncodeToString(sum[:])
 target:="/oidc/authorize?response_type=code&client_id=rektrs-pos-web&redirect_uri="+url.QueryEscape("https://demo-diner.zillbill.com/pos/auth/callback")+"&scope=openid+profile+email&state=state&nonce=nonce&code_challenge="+challenge+"&code_challenge_method=S256"
 req:=httptest.NewRequest(http.MethodGet,target,nil)
 req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:"durable-owner-cookie"})
 rec:=httptest.NewRecorder();h.ServeHTTP(rec,req)
 if rec.Code!=http.StatusServiceUnavailable {t.Fatalf("OIDC authorize status=%d location=%q body=%s want 503",rec.Code,rec.Header().Get("Location"),rec.Body)}
}


func TestJSONManagedSessionListAndRevokeRejectCorruptRecords(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	s.Sessions["corrupt"] = nil
	if _, err := s.listManagedSessions(context.Background(), "owner@example.test", "", time.Now()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("list corrupt session error=%v, want errAuthStoreUnavailable", err)
	}
	if revoked, err := s.revokeManagedSession(context.Background(), "owner@example.test", "public-id"); revoked || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("revoke corrupt session=(%v,%v), want storage unavailable", revoked, err)
	}
}

func TestManagedSessionListAndRevocationRejectCanceledContext(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	s.Sessions["current-hash"] = &StoredSession{Email: "owner@example.test", SessionID: "current", ExpiresAt: time.Now().Add(time.Hour)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.listManagedSessions(ctx, "owner@example.test", "current-hash", time.Now()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("list canceled context error=%v, want errAuthStoreUnavailable", err)
	}
	if revoked, err := s.revokeManagedSession(ctx, "owner@example.test", "current"); revoked || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("revoke canceled context=(%v,%v), want storage unavailable", revoked, err)
	}
	if count, err := s.revokeOtherManagedSessions(ctx, "owner@example.test", "current-hash"); count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("bulk revoke canceled context=(%d,%v), want storage unavailable", count, err)
	}
	if s.Sessions["current-hash"] == nil {
		t.Fatal("canceled revocation mutated the stored session")
	}
}


func TestJSONPasswordChangeRejectsCorruptSessionRecords(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	const email = "password-corrupt@example.test"
	s.Sessions["current-hash"] = &StoredSession{Email: email, SessionID: "current", ExpiresAt: time.Now().Add(time.Hour)}
	s.Sessions["corrupt"] = nil
	s.AuthUsers["owner"] = &AuthUser{ID: "owner", Email: email, PasswordHash: regressionLegacyPasswordHash("OldPass123")}
	if count, err := s.changeCustomerPassword(context.Background(), email, "OldPass123", "NewStrongPass123", "current-hash", time.Now()); count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("password change with corrupt session=(%d,%v), want storage unavailable", count, err)
	}
	if ok, _ := verifyPassword(s.AuthUsers["owner"].PasswordHash, "OldPass123"); !ok {
		t.Fatal("corrupt session changed password before failing")
	}
}

func TestPostgresManagedSessionListAndRevokeMapStorageErrors(t *testing.T) {
	s, other := billingTestStores(t)
	ctx := context.Background()
	f := seedBillingFixture(t, s, "managed-session-storage-errors", time.Now().UTC())
	email := f.slug + "@example.test"
	cookieID := "managed-session-storage-cookie-" + newID()
	if err := (&authService{store:s}).persistSession(cookieID, &session{Email:email, SessionID:"managed-session-public", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
	if _, err := s.pg.Exec(ctx, "ALTER TABLE auth_sessions RENAME TO auth_sessions_unavailable"); err != nil { t.Fatal(err) }
	if _, err := other.listManagedSessions(ctx, email, "", time.Now()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("PostgreSQL session list error=%v, want errAuthStoreUnavailable", err)
	}
	if revoked, err := other.revokeManagedSession(ctx, email, "managed-session-public"); revoked || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("PostgreSQL individual revoke=(%v,%v), want storage unavailable", revoked, err)
	}
	if count, err := other.revokeOtherManagedSessions(ctx, email, sessionIDHash(cookieID)); count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("PostgreSQL bulk revoke=(%d,%v), want storage unavailable", count, err)
	}
}

func TestPostgresPasswordChangeMapsStorageFailuresAndRollsBack(t *testing.T) {
	s, other := billingTestStores(t)
	ctx := context.Background()
	f := seedBillingFixture(t, s, "password-change-storage-failure", time.Now().UTC())
	email := f.slug + "@example.test"
	oldPassword := "OldPass123"
	newPassword := "NewStrongPass123"
	if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())", newID(), email, regressionLegacyPasswordHash(oldPassword)); err != nil { t.Fatal(err) }
	cookieID := "password-change-session-" + newID()
	if err := (&authService{store:s}).persistSession(cookieID, &session{Email:email, ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
	if _, err := s.pg.Exec(ctx, "CREATE FUNCTION fail_password_change_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic password update failure'; END $$"); err != nil { t.Fatal(err) }
	if _, err := s.pg.Exec(ctx, "CREATE TRIGGER fail_password_change_update BEFORE UPDATE OF password_hash ON auth_users FOR EACH ROW EXECUTE FUNCTION fail_password_change_update()"); err != nil { t.Fatal(err) }
	t.Cleanup(func(){ _,_ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS fail_password_change_update ON auth_users"); _,_ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS fail_password_change_update()") })
	if count, err := other.changeCustomerPassword(ctx, email, oldPassword, newPassword, sessionIDHash(cookieID), time.Now()); count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("password change failure=(%d,%v), want errAuthStoreUnavailable", count, err)
	}
	var storedHash string
	if err := s.pg.QueryRow(ctx, "SELECT password_hash FROM auth_users WHERE email=$1", email).Scan(&storedHash); err != nil { t.Fatal(err) }
	if ok, _ := verifyPassword(storedHash, oldPassword); !ok { t.Fatal("password update was not rolled back") }
	var sessions int
	if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE email=$1", email).Scan(&sessions); err != nil { t.Fatal(err) }
	if sessions != 1 { t.Fatalf("failed password change removed %d sessions; want current session retained", 1-sessions) }
}


func TestJSONDurableSessionCorruptRecordsFailClosedAcrossLifecycle(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	const cookieID = "synthetic-cookie-id"
	key := sessionIDHash(cookieID)

	t.Run("create refuses to overwrite corrupt existing record", func(t *testing.T) {
		s.Sessions[key] = nil
		sess := &session{Email: "owner@example.test", ExpiresAt: time.Now().Add(time.Hour)}
		if err := a.persistSession(cookieID, sess); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("persist over corrupt record=%v, want storage unavailable", err)
		}
		if value, exists := s.Sessions[key]; !exists || value != nil {
			t.Fatal("failed create overwrote or removed the corrupt prior record")
		}
	})

	t.Run("lookup distinguishes corrupt record from missing session", func(t *testing.T) {
		if loaded, err := a.loadStoredSessionResult(cookieID); loaded != nil || !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("load corrupt record=(%v,%v), want storage unavailable", loaded, err)
		}
	})

	t.Run("single deletion refuses corrupt record", func(t *testing.T) {
		if err := a.deleteStoredSession(cookieID); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("single delete corrupt record=%v, want storage unavailable", err)
		}
		if value, exists := s.Sessions[key]; !exists || value != nil {
			t.Fatal("single delete changed corrupt record")
		}
	})

	t.Run("multi-cookie deletion refuses corrupt member atomically", func(t *testing.T) {
		otherID := "synthetic-second-cookie"
		otherKey := sessionIDHash(otherID)
		s.Sessions[otherKey] = &StoredSession{Email: "owner@example.test", SessionID: "second", ExpiresAt: time.Now().Add(time.Hour)}
		if err := s.deleteStoredSessions([]string{otherID, cookieID}); !errors.Is(err, errAuthStoreUnavailable) {
			t.Fatalf("multi-cookie delete with corrupt member=%v, want storage unavailable", err)
		}
		if value, exists := s.Sessions[key]; !exists || value != nil {
			t.Fatal("multi-cookie delete removed corrupt member")
		}
		if s.Sessions[otherKey] == nil {
			t.Fatal("multi-cookie delete partially removed valid member")
		}
	})
}


func TestDurableSessionHTTPContractsForCorruptionAndMissingRevocation(t *testing.T) {
	t.Run("corrupt session list maps to 503", func(t *testing.T) {
		s, err := NewStore("")
		if err != nil { t.Fatal(err) }
		auth := newAuthService(OIDCConfig{}, nil)
		h := handlerWithAuth(s, OIDCConfig{}, auth)
		cookieID := "http-list-current-" + newID()
		if err := auth.persistSession(cookieID, &session{Email:"owner@example.test", SessionID:"current", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
		s.Sessions["corrupt-record"] = nil
		req := httptest.NewRequest(http.MethodGet, "/api/v1/customer/sessions", nil)
		req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
		rec := httptest.NewRecorder(); h.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable { t.Fatalf("corrupt list status=%d body=%s, want 503", rec.Code, rec.Body) }
	})

	t.Run("missing individual revoke remains 404", func(t *testing.T) {
		s, err := NewStore("")
		if err != nil { t.Fatal(err) }
		auth := newAuthService(OIDCConfig{}, nil)
		h := handlerWithAuth(s, OIDCConfig{}, auth)
		cookieID := "http-revoke-current-" + newID()
		if err := auth.persistSession(cookieID, &session{Email:"owner@example.test", SessionID:"current", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/customer/sessions/not-present", nil)
		req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
		rec := httptest.NewRecorder(); h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound { t.Fatalf("missing revoke status=%d body=%s, want 404", rec.Code, rec.Body) }
	})

	t.Run("session revoke persistence outage remains 503 without cookie clears", func(t *testing.T) {
		s, err := NewStore("")
		if err != nil { t.Fatal(err) }
		auth := newAuthService(OIDCConfig{}, nil)
		h := handlerWithAuth(s, OIDCConfig{}, auth)
		cookieID := "http-revoke-failure-" + newID()
		if err := auth.persistSession(cookieID, &session{Email:"owner@example.test", SessionID:"public-current", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
		s.path = filepath.Join(t.TempDir(), "blocked-state")
		if err := os.Mkdir(s.path, 0700); err != nil { t.Fatal(err) }
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/customer/sessions/public-current", nil)
		req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
		rec := httptest.NewRecorder(); h.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable { t.Fatalf("revoke persistence status=%d body=%s, want 503", rec.Code, rec.Body) }
		if len(rec.Result().Cookies()) != 0 { t.Fatal("failed revocation emitted cookie invalidation headers") }
		if s.Sessions[sessionIDHash(cookieID)] == nil { t.Fatal("failed revocation removed the durable session") }
	})
}


func TestPostgresDurableSessionCreateLookupAndDeleteMapUnavailable(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://test:test@127.0.0.1:1/zillbill?sslmode=disable&connect_timeout=1")
	if err != nil { t.Fatal(err) }
	pool.Close()
	s := &Store{pg: pool}
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "closed-pool-session-" + newID()
	sess := &session{Email:"owner@example.test", ExpiresAt:time.Now().Add(time.Hour)}
	if err := a.persistSession(cookieID, sess); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("PostgreSQL create error=%v, want errAuthStoreUnavailable", err)
	}
	if loaded, err := a.loadStoredSessionResult(cookieID); loaded != nil || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("PostgreSQL lookup=(%v,%v), want storage unavailable", loaded, err)
	}
	if err := a.deleteStoredSession(cookieID); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("PostgreSQL single delete error=%v, want errAuthStoreUnavailable", err)
	}
	if err := s.deleteStoredSessions([]string{cookieID}); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("PostgreSQL atomic delete error=%v, want errAuthStoreUnavailable", err)
	}
}


func TestJSONDurableSessionTouchFailureDoesNotAuthenticateStaleSnapshot(t *testing.T) {
	s := newJSONSaveFailureStore(t)
	a := newAuthService(OIDCConfig{Now: func() time.Time { return time.Now().UTC() }}, nil)
	a.store = s
	cookieID := "touch-failure-cookie"
	lastSeen := time.Now().Add(-sessionLastSeenInterval - time.Minute)
	s.Sessions[sessionIDHash(cookieID)] = &StoredSession{
		Email: "touch@example.test", SessionID: "touch-session",
		ExpiresAt: time.Now().Add(time.Hour), CreatedAt: lastSeen,
		LastSeenAt: lastSeen,
	}
	if loaded, err := a.loadStoredSessionResult(cookieID); loaded != nil || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("lookup with failed last-seen persistence=(%v,%v), want storage unavailable", loaded, err)
	}
	stored := s.Sessions[sessionIDHash(cookieID)]
	if stored == nil || !stored.LastSeenAt.Equal(lastSeen) {
		t.Fatal("failed last-seen write mutated the JSON session snapshot")
	}
}

func TestJSONDurableSessionTouchDistinguishesMissingSession(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	if err := a.touchStoredSession("absent-cookie", time.Now()); !errors.Is(err, errManagedSessionNotFound) {
		t.Fatalf("touch absent session=%v, want errManagedSessionNotFound", err)
	}
}

func TestPostgresDurableSessionTouchMapsUnavailableStore(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://test:test@127.0.0.1:1/zillbill?sslmode=disable&connect_timeout=1")
	if err != nil { t.Fatal(err) }
	pool.Close()
	a := newAuthService(OIDCConfig{}, nil)
	a.store = &Store{pg:pool}
	if err := a.touchStoredSession("touch-cookie", time.Now()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("touch unavailable PostgreSQL=%v, want errAuthStoreUnavailable", err)
	}
}


func TestSessionCookieDuplicateOrderingFallsBackOnlyAfterGenuineAbsence(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	validID := "domain-cookie-valid"
	if err := a.persistSession(validID, &session{Email:"owner@example.test", Name:"Valid domain session", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }

	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:"stale-host-only-cookie"})
	req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:validID})
	loaded, err := a.sessionFromRequestResult(req)
	if err != nil || loaded == nil || loaded.Email != "owner@example.test" {
		t.Fatalf("stale host-only then valid domain cookie=(%+v,%v), want authenticated domain session", loaded, err)
	}

	// A storage failure for the first presented cookie must not be hidden by
	// falling through to a second cookie that happens to be valid.
	broken, err := NewStore("")
	if err != nil { t.Fatal(err) }
	broken.path = filepath.Join(t.TempDir(), "blocked-state")
	if err := os.Mkdir(broken.path, 0700); err != nil { t.Fatal(err) }
	brokenAuth := newAuthService(OIDCConfig{}, nil)
	brokenAuth.store = broken
	expiredID := "expired-host-only-cookie"
	broken.Sessions[sessionIDHash(expiredID)] = &StoredSession{
		Email:"owner@example.test", SessionID:"expired", ExpiresAt:time.Now().Add(-time.Minute),
		CreatedAt:time.Now().Add(-time.Hour), LastSeenAt:time.Now().Add(-time.Hour),
	}
	if err := brokenAuth.persistSession("valid-domain-cookie", &session{Email:"owner@example.test", ExpiresAt:time.Now().Add(time.Hour)}); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("expected synthetic store failure while preparing second cookie, got %v", err)
	}
	// Insert the valid record in memory after the failed persistence setup.
	broken.Sessions[sessionIDHash("valid-domain-cookie")] = &StoredSession{Email:"owner@example.test", ExpiresAt:time.Now().Add(time.Hour)}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:expiredID})
	req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:"valid-domain-cookie"})
	loaded, err = brokenAuth.sessionFromRequestResult(req)
	if loaded != nil || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("expired first cookie with cleanup outage=(%+v,%v), want storage unavailable without fallback", loaded, err)
	}
}

func TestConcurrentExpiredSessionCleanupIsIdempotent(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{Now: func() time.Time { return time.Now().UTC() }}, nil)
	a.store = s
	cookieID := "concurrent-expired-session"
	s.Sessions[sessionIDHash(cookieID)] = &StoredSession{
		Email:"expired@example.test", SessionID:"expired-public",
		ExpiresAt:time.Now().Add(-time.Hour), CreatedAt:time.Now().Add(-9*time.Hour),
		LastSeenAt:time.Now().Add(-9*time.Hour),
	}
	const workers = 24
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			loaded, err := a.loadStoredSessionResult(cookieID)
			if loaded != nil || !errors.Is(err, errSessionNotFound) {
				t.Errorf("expired concurrent lookup=(%+v,%v), want genuine not-found", loaded, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if _, exists := s.Sessions[sessionIDHash(cookieID)]; exists {
		t.Fatal("concurrent expired-session cleanup left the expired record")
	}
}


func TestExpiredSessionCleanupStorageFailureReturns503(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	auth := newAuthService(OIDCConfig{}, nil)
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	cookieID := "expired-cleanup-http-cookie"
	s.Sessions[sessionIDHash(cookieID)] = &StoredSession{
		Email:"expired@example.test", SessionID:"expired-public",
		ExpiresAt:time.Now().Add(-time.Minute), CreatedAt:time.Now().Add(-9*time.Hour),
		LastSeenAt:time.Now().Add(-9*time.Hour),
	}
	s.path = filepath.Join(t.TempDir(), "blocked-state")
	if err := os.Mkdir(s.path, 0700); err != nil { t.Fatal(err) }
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expired cleanup persistence failure HTTP=%d body=%s, want 503", rec.Code, rec.Body)
	}
	if s.Sessions[sessionIDHash(cookieID)] == nil {
		t.Fatal("failed expired-session cleanup removed the persisted JSON record")
	}
}


func TestJSONSessionCreateRejectsExistingRecordWithoutOverwriting(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "same-cookie-id"
	key := sessionIDHash(cookieID)
	original := &StoredSession{Email:"first@example.test", Name:"Original", SessionID:"original", ExpiresAt:time.Now().Add(time.Hour)}
	s.Sessions[key] = original
	if err := a.persistSession(cookieID, &session{Email:"second@example.test", Name:"Replacement", ExpiresAt:time.Now().Add(time.Hour)}); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("duplicate JSON create=%v, want errAuthStoreUnavailable", err)
	}
	if s.Sessions[key] != original || s.Sessions[key].Email != "first@example.test" {
		t.Fatal("duplicate JSON create replaced the existing session")
	}
}

func TestJSONBulkRevokeDistinguishesCorruptCurrentFromMissing(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	s.Sessions["corrupt-current"] = nil
	s.Sessions["other"] = &StoredSession{Email:"owner@example.test", SessionID:"other", ExpiresAt:time.Now().Add(time.Hour)}
	if count, err := s.revokeOtherManagedSessions(context.Background(), "owner@example.test", "absent-current"); count != 0 || !errors.Is(err, errCurrentSessionUnavailable) {
		t.Fatalf("missing current session=(%d,%v), want current-session-unavailable", count, err)
	}
	if count, err := s.revokeOtherManagedSessions(context.Background(), "owner@example.test", "corrupt-current"); count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("corrupt current session=(%d,%v), want storage unavailable", count, err)
	}
	if s.Sessions["other"] == nil { t.Fatal("failed bulk revoke mutated other session") }
}


func TestJSONConcurrentSessionTouchesNeverMoveLastSeenBackward(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "monotonic-touch-cookie"
	old := time.Now().Add(-time.Hour)
	s.Sessions[sessionIDHash(cookieID)] = &StoredSession{
		Email:"touch@example.test", SessionID:"touch-public",
		ExpiresAt:time.Now().Add(time.Hour), LastSeenAt:old,
	}
	first := time.Now().UTC()
	later := first.Add(2*time.Minute)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, instant := range []time.Time{later, first, later.Add(time.Minute), first.Add(time.Second)} {
		instant := instant
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := a.touchStoredSession(cookieID, instant); err != nil {
				t.Errorf("concurrent touch %s: %v", instant, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	want := later.Add(time.Minute)
	if got := s.Sessions[sessionIDHash(cookieID)].LastSeenAt; !got.Equal(want) {
		t.Fatalf("concurrent touches left last_seen_at=%s, want monotonic maximum %s", got, want)
	}
}


func TestJSONConcurrentDuplicateSessionCreateHasExactlyOneWinner(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	const cookieID = "concurrent-duplicate-cookie"
	const contenders = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < contenders; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := a.persistSession(cookieID, &session{Email: "owner-" + strconv.Itoa(i) + "@example.test", ExpiresAt: time.Now().Add(time.Hour)})
			mu.Lock()
			defer mu.Unlock()
			if err == nil { winners++; return }
			if !errors.Is(err, errAuthStoreUnavailable) { t.Errorf("duplicate create error=%v, want conflict/storage unavailable", err) }
		}()
	}
	close(start)
	wg.Wait()
	if winners != 1 { t.Fatalf("duplicate create winners=%d, want exactly one", winners) }
	if len(s.Sessions) != 1 { t.Fatalf("duplicate create left %d records, want one", len(s.Sessions)) }
}

func TestPostgresConcurrentDuplicateSessionCreateHasExactlyOneWinner(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	const cookieID = "postgres-concurrent-duplicate-cookie"
	const contenders = 12
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < contenders; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := a.persistSession(cookieID, &session{Email: "owner-" + strconv.Itoa(i) + "@example.test", ExpiresAt: time.Now().Add(time.Hour)})
			mu.Lock()
			defer mu.Unlock()
			if err == nil { winners++; return }
			if !errors.Is(err, errAuthStoreUnavailable) { t.Errorf("PostgreSQL duplicate create error=%v, want storage unavailable", err) }
		}()
	}
	close(start)
	wg.Wait()
	if winners != 1 { t.Fatalf("PostgreSQL duplicate create winners=%d, want exactly one", winners) }
	var count int
	if err := s.pg.QueryRow(context.Background(), "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)).Scan(&count); err != nil { t.Fatal(err) }
	if count != 1 { t.Fatalf("PostgreSQL duplicate create left %d records, want one", count) }
	if _, err := s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)); err != nil { t.Fatal(err) }
}


func TestPostgresConcurrentSessionCreateAndBulkRevokeSerializePerAccount(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	ctx := context.Background()
	const email = "session-create-revoke-race@example.test"
	for i := 0; i < 20; i++ {
		currentID := "current-" + strconv.Itoa(i) + "-" + newID()
		newIDValue := "new-" + strconv.Itoa(i) + "-" + newID()
		if err := a.persistSession(currentID, &session{Email:email, SessionID:"current-"+strconv.Itoa(i), ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
		start := make(chan struct{})
		var wg sync.WaitGroup
		var createErr, revokeErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			createErr = a.persistSession(newIDValue, &session{Email:email, SessionID:"new-"+strconv.Itoa(i), ExpiresAt:time.Now().Add(time.Hour)})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, revokeErr = s.revokeOtherManagedSessions(ctx, email, sessionIDHash(currentID))
		}()
		close(start)
		wg.Wait()
		if createErr != nil { t.Fatalf("iteration %d concurrent create: %v", i, createErr) }
		if revokeErr != nil { t.Fatalf("iteration %d concurrent bulk revoke: %v", i, revokeErr) }
		var remaining int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE email=$1 AND id_hash<>$2", email, sessionIDHash(currentID)).Scan(&remaining); err != nil { t.Fatal(err) }
		if remaining < 0 || remaining > 1 { t.Fatalf("iteration %d left %d non-current sessions; expected serialized outcome 0 or 1", i, remaining) }
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE email=$1", email); err != nil { t.Fatal(err) }
	}
}


func TestPostgresSessionTouchesNeverMoveLastSeenBackward(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "postgres-monotonic-touch-" + newID()
	initial := time.Now().UTC().Add(-time.Hour)
	if err := a.persistSession(cookieID, &session{
		Email:"touch-order@example.test", SessionID:"touch-order-public",
		ExpiresAt:time.Now().Add(time.Hour), LastSeenAt:initial,
	}); err != nil { t.Fatal(err) }
	defer func(){ _,_ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)) }()
	newer := initial.Add(10 * time.Minute)
	older := initial.Add(2 * time.Minute)
	if err := a.touchStoredSession(cookieID, newer); err != nil { t.Fatal(err) }
	if err := a.touchStoredSession(cookieID, older); err != nil { t.Fatal(err) }
	var got time.Time
	if err := s.pg.QueryRow(context.Background(), "SELECT last_seen_at FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)).Scan(&got); err != nil { t.Fatal(err) }
	// PostgreSQL TIMESTAMPTZ stores microsecond precision; compare at the
	// database's precision rather than Go's nanosecond clock resolution.
	want := newer.Truncate(time.Microsecond)
	if !got.Equal(want) { t.Fatalf("PostgreSQL last_seen_at=%s after older touch, want %s", got, want) }
}


func TestJSONTouchRejectsCorruptRecordButKeepsMissingDistinct(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	corruptCookie := "corrupt-touch-cookie"
	s.Sessions[sessionIDHash(corruptCookie)] = nil
	if err := a.touchStoredSession(corruptCookie, time.Now()); !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("touch corrupt JSON record=%v, want storage unavailable", err)
	}
	if err := a.touchStoredSession("truly-absent-cookie", time.Now()); !errors.Is(err, errManagedSessionNotFound) {
		t.Fatalf("touch missing JSON record=%v, want session not found", err)
	}
}


func TestPostgresConcurrentIndividualRevokeAndCreateSerializePerAccount(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	ctx := context.Background()
	const email = "session-individual-revoke-race@example.test"
	for i := 0; i < 12; i++ {
		targetCookie := "target-" + strconv.Itoa(i) + "-" + newID()
		newCookie := "concurrent-new-" + strconv.Itoa(i) + "-" + newID()
		targetPublic := "target-public-" + strconv.Itoa(i)
		if err := a.persistSession(targetCookie, &session{Email:email, SessionID:targetPublic, ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
		start := make(chan struct{})
		var wg sync.WaitGroup
		var createErr error
		var revokeErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			createErr = a.persistSession(newCookie, &session{Email:email, SessionID:"new-public-" + strconv.Itoa(i), ExpiresAt:time.Now().Add(time.Hour)})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, revokeErr = s.revokeManagedSession(ctx, email, targetPublic)
		}()
		close(start)
		wg.Wait()
		if createErr != nil { t.Fatalf("iteration %d concurrent create: %v", i, createErr) }
		if revokeErr != nil { t.Fatalf("iteration %d concurrent individual revoke: %v", i, revokeErr) }
		var targetCount, newCount int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(targetCookie)).Scan(&targetCount); err != nil { t.Fatal(err) }
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(newCookie)).Scan(&newCount); err != nil { t.Fatal(err) }
		if targetCount != 0 || newCount != 1 { t.Fatalf("iteration %d target/new remaining=%d/%d, want 0/1", i, targetCount, newCount) }
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE email=$1", email); err != nil { t.Fatal(err) }
	}
}

func TestPostgresConcurrentPasswordChangeAndCreateSerializePerAccount(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	ctx := context.Background()
	oldPassword := "OldPass123"
	newPassword := "NewStrongPass123"
	for i := 0; i < 12; i++ {
		email := "session-password-change-race-" + strconv.Itoa(i) + "@example.test"
		if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())", newID(), email, regressionLegacyPasswordHash(oldPassword)); err != nil { t.Fatal(err) }
		currentCookie := "password-current-" + strconv.Itoa(i) + "-" + newID()
		newCookie := "password-concurrent-new-" + strconv.Itoa(i) + "-" + newID()
		if err := a.persistSession(currentCookie, &session{Email:email, SessionID:"current-public-" + strconv.Itoa(i), ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
		start := make(chan struct{})
		var wg sync.WaitGroup
		var createErr error
		var changeErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			createErr = a.persistSession(newCookie, &session{Email:email, SessionID:"new-public-" + strconv.Itoa(i), ExpiresAt:time.Now().Add(time.Hour)})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, changeErr = s.changeCustomerPassword(ctx, email, oldPassword, newPassword, sessionIDHash(currentCookie), time.Now())
		}()
		close(start)
		wg.Wait()
		if createErr != nil { t.Fatalf("iteration %d concurrent create: %v", i, createErr) }
		if changeErr != nil { t.Fatalf("iteration %d concurrent password change: %v", i, changeErr) }
		var currentCount, newCount int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(currentCookie)).Scan(&currentCount); err != nil { t.Fatal(err) }
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(newCookie)).Scan(&newCount); err != nil { t.Fatal(err) }
		if currentCount != 1 || newCount < 0 || newCount > 1 { t.Fatalf("iteration %d current/new remaining=%d/%d, want current=1 and new=0-or-1", i, currentCount, newCount) }
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE email=$1", email); err != nil { t.Fatal(err) }
		var storedHash string
		if err := s.pg.QueryRow(ctx, "SELECT password_hash FROM auth_users WHERE email=$1", email).Scan(&storedHash); err != nil { t.Fatal(err) }
		if ok, _ := verifyPassword(storedHash, newPassword); !ok { t.Fatalf("iteration %d concurrent password change did not persist new password", i) }
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_users WHERE email=$1", email); err != nil { t.Fatal(err) }
	}
}


func TestJSONConcurrentIndividualRevokeAndCreateSerializePerAccount(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	const email = "json-individual-revoke-race@example.test"
	for i := 0; i < 24; i++ {
		targetCookie := "json-target-" + strconv.Itoa(i)
		newCookie := "json-new-" + strconv.Itoa(i)
		targetPublic := "json-target-public-" + strconv.Itoa(i)
		if err := a.persistSession(targetCookie, &session{Email:email, SessionID:targetPublic, ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
		start := make(chan struct{})
		var wg sync.WaitGroup
		var createErr, revokeErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			createErr = a.persistSession(newCookie, &session{Email:email, SessionID:"json-new-public-" + strconv.Itoa(i), ExpiresAt:time.Now().Add(time.Hour)})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, revokeErr = s.revokeManagedSession(context.Background(), email, targetPublic)
		}()
		close(start)
		wg.Wait()
		if createErr != nil { t.Fatalf("iteration %d create: %v", i, createErr) }
		if revokeErr != nil { t.Fatalf("iteration %d revoke: %v", i, revokeErr) }
		if s.Sessions[sessionIDHash(targetCookie)] != nil { t.Fatalf("iteration %d target session survived revoke", i) }
		if s.Sessions[sessionIDHash(newCookie)] == nil { t.Fatalf("iteration %d concurrently created session missing", i) }
		for key, stored := range s.Sessions { if stored != nil && stored.Email == email { delete(s.Sessions, key) } }
	}
}

func TestJSONConcurrentPasswordChangeAndCreateSerializePerAccount(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	ctx := context.Background()
	oldPassword := "OldPass123"
	newPassword := "NewStrongPass123"
	for i := 0; i < 20; i++ {
		email := "json-password-race-" + strconv.Itoa(i) + "@example.test"
		user := &AuthUser{ID:newID(), Email:email, Name:"Owner", PasswordHash:regressionLegacyPasswordHash(oldPassword)}
		s.AuthUsers[user.ID] = user
		currentCookie := "json-password-current-" + strconv.Itoa(i)
		newCookie := "json-password-new-" + strconv.Itoa(i)
		if err := a.persistSession(currentCookie, &session{Email:email, SessionID:"current-" + strconv.Itoa(i), ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
		start := make(chan struct{})
		var wg sync.WaitGroup
		var createErr, changeErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			createErr = a.persistSession(newCookie, &session{Email:email, SessionID:"new-" + strconv.Itoa(i), ExpiresAt:time.Now().Add(time.Hour)})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, changeErr = s.changeCustomerPassword(ctx, email, oldPassword, newPassword, sessionIDHash(currentCookie), time.Now())
		}()
		close(start)
		wg.Wait()
		if createErr != nil { t.Fatalf("iteration %d create: %v", i, createErr) }
		if changeErr != nil { t.Fatalf("iteration %d password change: %v", i, changeErr) }
		if s.Sessions[sessionIDHash(currentCookie)] == nil { t.Fatalf("iteration %d current session was revoked", i) }
		if ok, _ := verifyPassword(user.PasswordHash, newPassword); !ok { t.Fatalf("iteration %d password not updated", i) }
		for key, stored := range s.Sessions { if stored != nil && stored.Email == email { delete(s.Sessions, key) } }
		delete(s.AuthUsers, user.ID)
	}
}


func TestSessionCookieSetAndClearAttributesMatchBothScopes(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC()
	setRecorder := httptest.NewRecorder()
	setSessionCookie(setRecorder, "synthetic-cookie-value", expires, time.Hour)
	setCookies := setRecorder.Result().Cookies()
	if len(setCookies) != 2 { t.Fatalf("set session emitted %d cookies, want host-only expiry plus domain session", len(setCookies)) }
	hostClear, domainSession := setCookies[0], setCookies[1]
	if hostClear.Name != sessionCookieName || hostClear.Domain != "" || hostClear.Path != "/" || hostClear.MaxAge >= 0 {
		t.Fatalf("legacy host-only expiry attributes invalid: %+v", hostClear)
	}
	if domainSession.Name != sessionCookieName || domainSession.Domain != strings.TrimPrefix("."+TenantDomain, ".") || domainSession.Path != "/" || domainSession.Value != "synthetic-cookie-value" {
		t.Fatalf("domain session attributes invalid: %+v", domainSession)
	}
	for _, cookie := range setCookies {
		if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
			t.Fatalf("session cookie security attributes missing: %+v", cookie)
		}
	}

	clearRecorder := httptest.NewRecorder()
	clearSessionCookies(clearRecorder)
	clearCookies := clearRecorder.Result().Cookies()
	if len(clearCookies) != 2 { t.Fatalf("clear session emitted %d cookies, want both scopes", len(clearCookies)) }
	if clearCookies[0].Domain != "" || clearCookies[1].Domain != strings.TrimPrefix("."+TenantDomain, ".") {
		t.Fatalf("clear scopes order/domains invalid: host=%q domain=%q", clearCookies[0].Domain, clearCookies[1].Domain)
	}
	for _, cookie := range clearCookies {
		if cookie.Name != sessionCookieName || cookie.Path != "/" || cookie.MaxAge >= 0 || !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
			t.Fatalf("clear cookie attributes invalid: %+v", cookie)
		}
	}
}


func TestJSONIndividualSessionRevocationSaveFailureRestoresRecord(t *testing.T) {
	s := newJSONSaveFailureStore(t)
	cookieID := "json-individual-revoke-save-failure"
	stored := &StoredSession{Email:"owner@example.test", SessionID:"public-revoke-target", ExpiresAt:time.Now().Add(time.Hour)}
	s.Sessions[sessionIDHash(cookieID)] = stored
	revoked, err := s.revokeManagedSession(context.Background(), stored.Email, stored.SessionID)
	if revoked || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("JSON revoke=(%v,%v), want storage unavailable", revoked, err)
	}
	if s.Sessions[sessionIDHash(cookieID)] != stored {
		t.Fatal("failed JSON individual revoke did not restore original session record")
	}
}

func TestPostgresIndividualSessionRevocationTriggerFailureRollsBack(t *testing.T) {
	s, _ := billingTestStores(t)
	ctx := context.Background()
	cookieID := "pg-individual-revoke-failure-" + newID()
	email := "pg-individual-revoke-failure@example.test"
	publicID := "public-revoke-" + newID()
	if err := (&authService{store:s}).persistSession(cookieID, &session{Email:email, SessionID:publicID, ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
	targetHash := sessionIDHash(cookieID)
	triggerName := "zillbill_revoke_fail_" + newID()
	functionName := triggerName + "_fn"
	if _, err := s.pg.Exec(ctx, "CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+targetHash+"' THEN RAISE EXCEPTION 'synthetic individual revoke failure'; END IF; RETURN OLD; END $$"); err != nil { t.Fatal(err) }
	if _, err := s.pg.Exec(ctx, "CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()"); err != nil { t.Fatal(err) }
	t.Cleanup(func() {
		_, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions")
		_, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+functionName+"()")
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", targetHash)
	})
	revoked, err := s.revokeManagedSession(ctx, email, publicID)
	if revoked || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("PostgreSQL individual revoke=(%v,%v), want storage unavailable", revoked, err)
	}
	var count int
	if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", targetHash).Scan(&count); err != nil { t.Fatal(err) }
	if count != 1 { t.Fatalf("failed PostgreSQL revoke left %d records, want original record retained", count) }
}


func TestPostgresHTTPIndividualRevokeFailureReturns503WithoutClearingCookies(t *testing.T) {
	s, _ := billingTestStores(t)
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	cookieID := "pg-http-revoke-failure-" + newID()
	email := "pg-http-revoke-failure@example.test"
	publicID := "pg-http-public-" + newID()
	if err := auth.persistSession(cookieID, &session{Email:email, SessionID:publicID, ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
	targetHash := sessionIDHash(cookieID)
	triggerName := "zillbill_http_revoke_fail_" + newID()
	functionName := triggerName + "_fn"
	if _, err := s.pg.Exec(context.Background(), "CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+targetHash+"' THEN RAISE EXCEPTION 'synthetic HTTP individual revoke failure'; END IF; RETURN OLD; END $$"); err != nil { t.Fatal(err) }
	if _, err := s.pg.Exec(context.Background(), "CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()"); err != nil { t.Fatal(err) }
	t.Cleanup(func() {
		_, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions")
		_, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+functionName+"()")
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", targetHash)
	})
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/customer/sessions/"+publicID, nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("individual revoke failure HTTP=%d body=%s, want 503", rec.Code, rec.Body)
	}
	if len(rec.Result().Cookies()) != 0 { t.Fatal("failed PostgreSQL revoke emitted cookie invalidation headers") }
	var count int
	if err := s.pg.QueryRow(context.Background(), "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", targetHash).Scan(&count); err != nil { t.Fatal(err) }
	if count != 1 { t.Fatalf("failed PostgreSQL HTTP revoke left %d session records, want 1", count) }
}


func TestPostgresExpiredSessionCleanupFailureReturns503AndRetainsRow(t *testing.T) {
	s, _ := billingTestStores(t)
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	cookieID := "pg-expired-cleanup-" + newID()
	email := "pg-expired-cleanup@example.test"
	if err := auth.persistSession(cookieID, &session{
		Email:email, SessionID:"expired-cleanup-public",
		ExpiresAt:time.Now().Add(-time.Minute),
	}); err != nil { t.Fatal(err) }
	targetHash := sessionIDHash(cookieID)
	triggerName := "zillbill_expired_cleanup_fail_" + newID()
	functionName := triggerName + "_fn"
	if _, err := s.pg.Exec(context.Background(), "CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+targetHash+"' THEN RAISE EXCEPTION 'synthetic expired cleanup failure'; END IF; RETURN OLD; END $$"); err != nil { t.Fatal(err) }
	if _, err := s.pg.Exec(context.Background(), "CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()"); err != nil { t.Fatal(err) }
	t.Cleanup(func() {
		_, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions")
		_, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+functionName+"()")
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", targetHash)
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expired PostgreSQL cleanup HTTP=%d body=%s, want 503", rec.Code, rec.Body)
	}
	if len(rec.Result().Cookies()) != 0 { t.Fatal("failed expiry cleanup emitted cookie invalidation headers") }
	var count int
	if err := s.pg.QueryRow(context.Background(), "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", targetHash).Scan(&count); err != nil { t.Fatal(err) }
	if count != 1 { t.Fatalf("failed expiry cleanup left %d rows, want expired session retained", count) }
}


func TestPostgresHTTMultiCookieLogoutFailureIsAtomicAndKeepsCookies(t *testing.T) {
	s, _ := billingTestStores(t)
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	firstID := "pg-http-logout-first-" + newID()
	secondID := "pg-http-logout-second-" + newID()
	expires := time.Now().Add(time.Hour)
	for _, id := range []string{firstID, secondID} {
		if err := auth.persistSession(id, &session{Email:"pg-http-logout@example.test", ExpiresAt:expires}); err != nil { t.Fatal(err) }
	}
	firstHash, secondHash := sessionIDHash(firstID), sessionIDHash(secondID)
	triggerName := "zillbill_http_logout_fail_" + newID()
	functionName := triggerName + "_fn"
	if _, err := s.pg.Exec(context.Background(), "CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+secondHash+"' THEN RAISE EXCEPTION 'synthetic multi-cookie logout failure'; END IF; RETURN OLD; END $$"); err != nil { t.Fatal(err) }
	if _, err := s.pg.Exec(context.Background(), "CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()"); err != nil { t.Fatal(err) }
	t.Cleanup(func() {
		_, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions")
		_, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+functionName+"()")
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)", firstHash, secondHash)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:firstID})
	req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:secondID})
	rec := httptest.NewRecorder()
	auth.handleLogout(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("multi-cookie PostgreSQL logout HTTP=%d body=%s, want 503", rec.Code, rec.Body)
	}
	if len(rec.Result().Cookies()) != 0 { t.Fatal("failed multi-cookie PostgreSQL logout emitted cookie invalidation headers") }
	for _, hash := range []string{firstHash, secondHash} {
		var count int
		if err := s.pg.QueryRow(context.Background(), "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", hash).Scan(&count); err != nil { t.Fatal(err) }
		if count != 1 { t.Fatalf("failed multi-cookie logout left hash %q with %d rows, want 1", hash, count) }
	}
}


func TestJSONPasswordChangeSaveFailureRestoresPasswordAndSessions(t *testing.T) {
	s := newJSONSaveFailureStore(t)
	const email = "json-password-change-save-failure@example.test"
	currentHash := "json-current-password-change"
	otherHash := "json-other-password-change"
	user := &AuthUser{ID:"json-password-owner",Email:email,Name:"Owner",PasswordHash:regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[user.ID] = user
	current := &StoredSession{Email:email,SessionID:"current-public",ExpiresAt:time.Now().Add(time.Hour)}
	other := &StoredSession{Email:email,SessionID:"other-public",ExpiresAt:time.Now().Add(time.Hour)}
	s.Sessions[currentHash] = current
	s.Sessions[otherHash] = other
	count, err := s.changeCustomerPassword(context.Background(), email, "OldPass123", "NewStrongPass123", currentHash, time.Now())
	if count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("JSON password change=(%d,%v), want storage unavailable", count, err)
	}
	if ok, _ := verifyPassword(user.PasswordHash, "OldPass123"); !ok { t.Fatal("failed JSON password change did not restore original password") }
	if s.Sessions[currentHash] != current || s.Sessions[otherHash] != other {
		t.Fatal("failed JSON password change did not restore complete session set")
	}
}

func TestPostgresHTTPPasswordChangeFailureReturns503AndKeepsCurrentCookieSession(t *testing.T) {
	s, _ := billingTestStores(t)
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	const email = "pg-http-password-change-failure@example.test"
	oldPassword := "OldPass123"
	if _, err := s.pg.Exec(context.Background(), "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())", newID(), email, regressionLegacyPasswordHash(oldPassword)); err != nil { t.Fatal(err) }
	cookieID := "pg-http-password-change-" + newID()
	if err := auth.persistSession(cookieID, &session{Email:email, SessionID:"pg-password-current", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
	triggerName := "zillbill_password_http_fail_" + newID()
	functionName := triggerName + "_fn"
	if _, err := s.pg.Exec(context.Background(), "CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic HTTP password update failure'; END $$"); err != nil { t.Fatal(err) }
	if _, err := s.pg.Exec(context.Background(), "CREATE TRIGGER "+triggerName+" BEFORE UPDATE OF password_hash ON auth_users FOR EACH ROW EXECUTE FUNCTION "+functionName+"()"); err != nil { t.Fatal(err) }
	t.Cleanup(func() {
		_, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS "+triggerName+" ON auth_users")
		_, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+functionName+"()")
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE email=$1", email)
		_, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE email=$1", email)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/customer/password/change", strings.NewReader(`{"current_password":"OldPass123","new_password":"NewStrongPass123"}`))
	req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable { t.Fatalf("password change HTTP=%d body=%s, want 503", rec.Code, rec.Body) }
	if len(rec.Result().Cookies()) != 0 { t.Fatal("failed password change emitted cookie invalidation headers") }
	var storedHash string
	if err := s.pg.QueryRow(context.Background(), "SELECT password_hash FROM auth_users WHERE email=$1", email).Scan(&storedHash); err != nil { t.Fatal(err) }
	if ok, _ := verifyPassword(storedHash, oldPassword); !ok { t.Fatal("failed HTTP password change changed the password") }
	var sessions int
	if err := s.pg.QueryRow(context.Background(), "SELECT count(*) FROM auth_sessions WHERE email=$1", email).Scan(&sessions); err != nil { t.Fatal(err) }
	if sessions != 1 { t.Fatalf("failed HTTP password change left %d sessions, want current session retained", sessions) }
}


func TestJSONHTTPPasswordChangeSaveFailureReturns503AndRestoresSnapshot(t *testing.T) {
	s := newJSONSaveFailureStore(t)
	auth := newAuthService(OIDCConfig{}, nil)
	auth.store = s
	h := handlerWithAuth(s, OIDCConfig{}, auth)
	const email = "json-http-password-change-failure@example.test"
	const cookieID = "json-http-password-change-cookie"
	currentHash := sessionIDHash(cookieID)
	user := &AuthUser{ID:"json-http-password-owner",Email:email,Name:"Owner",PasswordHash:regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[user.ID] = user
	current := &StoredSession{Email:email,SessionID:"json-http-current",ExpiresAt:time.Now().Add(time.Hour),CreatedAt:time.Now(),LastSeenAt:time.Now()}
	other := &StoredSession{Email:email,SessionID:"json-http-other",ExpiresAt:time.Now().Add(time.Hour)}
	s.Sessions[currentHash] = current
	s.Sessions["json-http-other-hash"] = other
	req := httptest.NewRequest(http.MethodPost, "/api/v1/customer/password/change", strings.NewReader(`{"current_password":"OldPass123","new_password":"NewStrongPass123"}`))
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:cookieID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec,req)
	if rec.Code != http.StatusServiceUnavailable { t.Fatalf("JSON HTTP password change=%d body=%s, want 503",rec.Code,rec.Body) }
	if len(rec.Result().Cookies()) != 0 { t.Fatal("failed JSON password change emitted cookie invalidation headers") }
	if ok,_ := verifyPassword(user.PasswordHash,"OldPass123"); !ok { t.Fatal("failed JSON HTTP password change changed password") }
	if s.Sessions[currentHash] != current || s.Sessions["json-http-other-hash"] != other {
		t.Fatal("failed JSON HTTP password change did not restore both sessions")
	}
}


func TestJSONPasswordChangeDistinguishesCorruptCurrentSessionFromMissing(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	const email = "json-corrupt-current-password@example.test"
	user := &AuthUser{ID:"json-corrupt-current-owner",Email:email,Name:"Owner",PasswordHash:regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[user.ID] = user
	s.Sessions["corrupt-current-hash"] = nil
	count, err := s.changeCustomerPassword(context.Background(), email, "OldPass123", "NewStrongPass123", "corrupt-current-hash", time.Now())
	if count != 0 || !errors.Is(err, errAuthStoreUnavailable) {
		t.Fatalf("corrupt current password session=(%d,%v), want storage unavailable", count, err)
	}
	if ok, _ := verifyPassword(user.PasswordHash, "OldPass123"); !ok { t.Fatal("corrupt current session changed password") }
	count, err = s.changeCustomerPassword(context.Background(), email, "OldPass123", "NewStrongPass123", "absent-current-hash", time.Now())
	if count != 0 || !errors.Is(err, errCurrentSessionUnavailable) {
		t.Fatalf("missing current password session=(%d,%v), want current-session-unavailable", count, err)
	}
}


func TestJSONSessionAccountIdentityNormalizationMatchesPostgres(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "json-normalized-account-session"
	if err := a.persistSession(cookieID, &session{Email:"  Owner@Example.Test  ", SessionID:"normalized-public", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
	stored := s.Sessions[sessionIDHash(cookieID)]
	if stored == nil || stored.Email != "owner@example.test" { t.Fatalf("persisted JSON email=%v, want normalized identity", stored) }
	listed, err := s.listManagedSessions(context.Background(), " OWNER@example.test ", sessionIDHash(cookieID), time.Now())
	if err != nil || len(listed) != 1 || !listed[0].Current {
		t.Fatalf("JSON normalized list=(%+v,%v), want one current session", listed, err)
	}
	if revoked, err := s.revokeManagedSession(context.Background(), " OWNER@example.test ", "normalized-public"); err != nil || !revoked {
		t.Fatalf("JSON normalized individual revoke=(%v,%v), want true,nil", revoked, err)
	}
}

func TestPostgresSessionAccountIdentityNormalizationMatchesJSON(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	ctx := context.Background()
	cookieID := "pg-normalized-account-" + newID()
	if err := a.persistSession(cookieID, &session{Email:"  Owner@Example.Test  ", SessionID:"pg-normalized-public", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
	defer func(){ _,_ = s.pg.Exec(context.Background(),"DELETE FROM auth_sessions WHERE id_hash=$1",sessionIDHash(cookieID)) }()
	var storedEmail string
	if err := s.pg.QueryRow(ctx,"SELECT email FROM auth_sessions WHERE id_hash=$1",sessionIDHash(cookieID)).Scan(&storedEmail); err != nil { t.Fatal(err) }
	if storedEmail != "owner@example.test" { t.Fatalf("persisted PostgreSQL email=%q, want normalized identity",storedEmail) }
	listed, err := s.listManagedSessions(ctx," OWNER@example.test ",sessionIDHash(cookieID),time.Now())
	if err != nil || len(listed) != 1 || !listed[0].Current { t.Fatalf("PostgreSQL normalized list=(%+v,%v), want one current session",listed,err) }
	revoked, err := s.revokeManagedSession(ctx," OWNER@example.test ","pg-normalized-public")
	if err != nil || !revoked { t.Fatalf("PostgreSQL normalized revoke=(%v,%v), want true,nil",revoked,err) }
}


func TestJSONBulkSessionRevocationSaveFailureRestoresAllSessions(t *testing.T) {
	s := newJSONSaveFailureStore(t)
	const email = "json-bulk-revoke-failure@example.test"
	currentHash, firstHash, secondHash := "json-bulk-current", "json-bulk-first", "json-bulk-second"
	current := &StoredSession{Email:email,SessionID:"current",ExpiresAt:time.Now().Add(time.Hour)}
	first := &StoredSession{Email:email,SessionID:"first",ExpiresAt:time.Now().Add(time.Hour)}
	second := &StoredSession{Email:email,SessionID:"second",ExpiresAt:time.Now().Add(time.Hour)}
	s.Sessions[currentHash], s.Sessions[firstHash], s.Sessions[secondHash] = current, first, second
	count, err := s.revokeOtherManagedSessions(context.Background(), email, currentHash)
	if count != 0 || !errors.Is(err,errAuthStoreUnavailable) { t.Fatalf("JSON bulk revoke=(%d,%v), want storage unavailable",count,err) }
	if s.Sessions[currentHash] != current || s.Sessions[firstHash] != first || s.Sessions[secondHash] != second {
		t.Fatal("failed JSON bulk revoke did not restore the complete session set")
	}
}

func TestPostgresBulkSessionRevocationTriggerFailureRollsBackAllRows(t *testing.T) {
	s, _ := billingTestStores(t)
	ctx := context.Background()
	const email = "pg-bulk-revoke-failure@example.test"
	ids := []string{"pg-bulk-current-"+newID(),"pg-bulk-first-"+newID(),"pg-bulk-second-"+newID()}
	for i,id := range ids {
		if err := (&authService{store:s}).persistSession(id,&session{Email:email,SessionID:"bulk-public-"+strconv.Itoa(i),ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
	}
	currentHash := sessionIDHash(ids[0])
	failureHash := sessionIDHash(ids[2])
	triggerName := "zillbill_bulk_revoke_fail_"+newID()
	functionName := triggerName+"_fn"
	if _,err := s.pg.Exec(ctx,"CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+failureHash+"' THEN RAISE EXCEPTION 'synthetic bulk revoke failure'; END IF; RETURN OLD; END $$");err!=nil{t.Fatal(err)}
	if _,err := s.pg.Exec(ctx,"CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()");err!=nil{t.Fatal(err)}
	t.Cleanup(func(){_,_=s.pg.Exec(context.Background(),"DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions");_,_=s.pg.Exec(context.Background(),"DROP FUNCTION IF EXISTS "+functionName+"()");_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_sessions WHERE id_hash IN ($1,$2,$3)",sessionIDHash(ids[0]),sessionIDHash(ids[1]),sessionIDHash(ids[2]))})
	count,err:=s.revokeOtherManagedSessions(ctx,email,currentHash)
	if count!=0 || !errors.Is(err,errAuthStoreUnavailable){t.Fatalf("PostgreSQL bulk revoke=(%d,%v), want storage unavailable",count,err)}
	for _,id:=range ids {
		var n int
		if err:=s.pg.QueryRow(ctx,"SELECT count(*) FROM auth_sessions WHERE id_hash=$1",sessionIDHash(id)).Scan(&n);err!=nil{t.Fatal(err)}
		if n!=1{t.Fatalf("failed bulk revoke retained %d rows for session %q, want 1",n,id)}
	}
}


func TestJSONLegacyMixedCaseSessionEmailSupportsRevocationAndPasswordChange(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	const email = "owner@example.test"
	user := &AuthUser{ID:"legacy-json-owner",Email:" Owner@Example.Test ",Name:"Owner",PasswordHash:regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[user.ID] = user
	currentHash, otherHash := "legacy-json-current", "legacy-json-other"
	current := &StoredSession{Email:" OWNER@EXAMPLE.TEST ",SessionID:"legacy-current",ExpiresAt:time.Now().Add(time.Hour)}
	other := &StoredSession{Email:"Owner@Example.Test",SessionID:"legacy-other",ExpiresAt:time.Now().Add(time.Hour)}
	s.Sessions[currentHash],s.Sessions[otherHash]=current,other
	if revoked,err:=s.revokeManagedSession(context.Background(),email,"legacy-other");err!=nil||!revoked{t.Fatalf("legacy JSON individual revoke=(%v,%v)",revoked,err)}
	count,err:=s.changeCustomerPassword(context.Background(),email,"OldPass123","NewStrongPass123",currentHash,time.Now())
	if err!=nil||count!=0{t.Fatalf("legacy JSON password change=(%d,%v), want current retained and no other sessions",count,err)}
	if ok,_:=verifyPassword(user.PasswordHash,"NewStrongPass123");!ok{t.Fatal("legacy JSON password identity did not update")}
	if s.Sessions[currentHash]!=current{t.Fatal("legacy JSON current session was not preserved")}
	if _,ok:=s.Sessions[otherHash];ok{t.Fatal("legacy JSON revoked session remains")}
}

func TestPostgresLegacyMixedCaseSessionEmailSupportsListRevokeAndPasswordChange(t *testing.T) {
	s,_:=billingTestStores(t)
	ctx:=context.Background()
	normalizedEmail:="legacy-pg-session-"+newID()+"@example.test"
	legacyEmail:="  "+strings.ToUpper(normalizedEmail)+"  "
	userID:="legacy-pg-owner-"+newID()
	oldPassword,newPassword:="OldPass123","NewStrongPass123"
	if _,err:=s.pg.Exec(ctx,"INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())",userID,legacyEmail,regressionLegacyPasswordHash(oldPassword));err!=nil{t.Fatal(err)}
	ids:=[]string{"legacy-pg-current-"+newID(),"legacy-pg-other-"+newID(),"legacy-pg-individual-"+newID()}
	publicIDs:=[]string{"legacy-current-public","legacy-other-public","legacy-individual-public"}
	for i,id:=range ids {
		if _,err:=s.pg.Exec(ctx,`INSERT INTO auth_sessions(id_hash,email,name,master_admin,expires_at,subject,session_id,created_at,last_seen_at,device_label)
			VALUES($1,$2,'Owner',false,$3,$4,$5,$6,$6,'Legacy device')`,sessionIDHash(id),legacyEmail,time.Now().Add(time.Hour),"own:"+normalizedEmail,publicIDs[i],time.Now().UTC());err!=nil{t.Fatal(err)}
	}
	defer func(){_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_sessions WHERE id_hash IN ($1,$2,$3)",sessionIDHash(ids[0]),sessionIDHash(ids[1]),sessionIDHash(ids[2]));_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_users WHERE id=$1",userID)}()
	listed,err:=s.listManagedSessions(ctx,normalizedEmail,sessionIDHash(ids[0]),time.Now())
	if err!=nil||len(listed)!=3{t.Fatalf("legacy PostgreSQL list count=%d err=%v, want 3",len(listed),err)}
	revoked,err:=s.revokeManagedSession(ctx,normalizedEmail,publicIDs[2])
	if err!=nil||!revoked{t.Fatalf("legacy PostgreSQL individual revoke=(%v,%v)",revoked,err)}
	bulkCount,err:=s.revokeOtherManagedSessions(ctx,normalizedEmail,sessionIDHash(ids[0]))
	if err!=nil||bulkCount!=1{t.Fatalf("legacy PostgreSQL bulk revoke=(%d,%v), want 1",bulkCount,err)}
	changed,err:=s.changeCustomerPassword(ctx,normalizedEmail,oldPassword,newPassword,sessionIDHash(ids[0]),time.Now())
	if err!=nil||changed!=0{t.Fatalf("legacy PostgreSQL password change=(%d,%v), want 0",changed,err)}
	var storedHash string
	if err:=s.pg.QueryRow(ctx,"SELECT password_hash FROM auth_users WHERE id=$1",userID).Scan(&storedHash);err!=nil{t.Fatal(err)}
	if ok,_:=verifyPassword(storedHash,newPassword);!ok{t.Fatal("legacy PostgreSQL password identity did not update")}
	var remaining int
	if err:=s.pg.QueryRow(ctx,"SELECT count(*) FROM auth_sessions WHERE lower(btrim(email))=$1",normalizedEmail).Scan(&remaining);err!=nil{t.Fatal(err)}
	if remaining!=1{t.Fatalf("legacy PostgreSQL remaining sessions=%d, want current session only",remaining)}
}


func TestPostgresConcurrentExpiredCleanupAndPasswordChangeSerializePerAccount(t *testing.T) {
	s, _ := billingTestStores(t)
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	// Twelve Argon2 password changes run serially through one shared
	// account lock test fixture; leave enough budget for slower race-enabled CI.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const iterations = 12
	for i := 0; i < iterations; i++ {
		email := "expiry-password-race-" + strconv.Itoa(i) + "@example.test"
		if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())", newID(), email, regressionLegacyPasswordHash("OldPass123")); err != nil { t.Fatal(err) }
		currentCookie := "expiry-password-current-" + strconv.Itoa(i) + "-" + newID()
		expiredCookie := "expiry-password-expired-" + strconv.Itoa(i) + "-" + newID()
		if err := a.persistSession(currentCookie, &session{Email:email, SessionID:"current-"+strconv.Itoa(i), ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
		if err := a.persistSession(expiredCookie, &session{Email:email, SessionID:"expired-"+strconv.Itoa(i), ExpiresAt:time.Now().Add(-time.Minute)}); err != nil { t.Fatal(err) }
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
		if !errors.Is(lookupErr, errSessionNotFound) { t.Fatalf("iteration %d expired lookup=%v, want session not found", i, lookupErr) }
		if changeErr != nil { t.Fatalf("iteration %d password change=%v", i, changeErr) }
		var currentCount, expiredCount int
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(currentCookie)).Scan(&currentCount); err != nil { t.Fatal(err) }
		if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(expiredCookie)).Scan(&expiredCount); err != nil { t.Fatal(err) }
		if currentCount != 1 || expiredCount != 0 { t.Fatalf("iteration %d current/expired rows=%d/%d, want 1/0", i, currentCount, expiredCount) }
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE email=$1", email); err != nil { t.Fatal(err) }
		if _, err := s.pg.Exec(ctx, "DELETE FROM auth_users WHERE email=$1", email); err != nil { t.Fatal(err) }
	}
}


func TestJSONExpiredCleanupDoesNotDeleteRefreshedSessionSnapshot(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	cookieID := "json-expiry-snapshot-refresh"
	observedExpiry := time.Now().Add(-time.Minute)
	refreshedExpiry := time.Now().Add(time.Hour)
	key := sessionIDHash(cookieID)
	current := &StoredSession{Email:"expiry-refresh@example.test",SessionID:"refreshed",ExpiresAt:refreshedExpiry}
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
	if err := a.persistSession(cookieID, &session{Email:"pg-expiry-refresh@example.test",SessionID:"refreshed",ExpiresAt:refreshedExpiry}); err != nil { t.Fatal(err) }
	defer func(){ _,_ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)) }()
	if err := a.deleteStoredSession(cookieID, observedExpiry); err != nil {
		t.Fatalf("stale PostgreSQL expiry cleanup error=%v, want no-op", err)
	}
	var got time.Time
	if err := s.pg.QueryRow(context.Background(), "SELECT expires_at FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)).Scan(&got); err != nil { t.Fatal(err) }
	if !got.Equal(refreshedExpiry) {
		t.Fatalf("stale PostgreSQL expiry cleanup left expires_at=%s, want refreshed %s",got,refreshedExpiry)
	}
}


func TestJSONConcurrentExpiredCleanupAndPasswordChangePreserveCurrentSession(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	a := newAuthService(OIDCConfig{}, nil)
	a.store = s
	const email = "json-expiry-password-race@example.test"
	user := &AuthUser{ID:"json-expiry-password-owner",Email:email,Name:"Owner",PasswordHash:regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[user.ID] = user
	currentCookie := "json-expiry-password-current"
	expiredCookie := "json-expiry-password-expired"
	if err := a.persistSession(currentCookie, &session{Email:email,SessionID:"current",ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
	s.Sessions[sessionIDHash(expiredCookie)] = &StoredSession{Email:email,SessionID:"expired",ExpiresAt:time.Now().Add(-time.Minute)}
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
		_, changeErr = s.changeCustomerPassword(context.Background(),email,"OldPass123","NewStrongPass123",sessionIDHash(currentCookie),time.Now())
	}()
	close(start)
	wg.Wait()
	if !errors.Is(lookupErr,errSessionNotFound) { t.Fatalf("expired JSON lookup=%v, want session not found",lookupErr) }
	if changeErr != nil { t.Fatalf("JSON password change=%v",changeErr) }
	if s.Sessions[sessionIDHash(currentCookie)] == nil { t.Fatal("JSON password change/expiry cleanup removed current session") }
	if _,exists:=s.Sessions[sessionIDHash(expiredCookie)]; exists { t.Fatal("expired JSON session survived concurrent cleanup") }
	if ok,_:=verifyPassword(user.PasswordHash,"NewStrongPass123"); !ok { t.Fatal("JSON password change did not persist") }
}

func TestPostgresConcurrentMultiAccountLogoutUsesStableAdvisoryLockOrder(t *testing.T) {
	s, _ := billingTestStores(t)
	a := &authService{store:s}
	ctx, cancel := context.WithTimeout(context.Background(),10*time.Second)
	defer cancel()
	firstID := "pg-multi-account-logout-a-" + newID()
	secondID := "pg-multi-account-logout-b-" + newID()
	if err := a.persistSession(firstID,&session{Email:"z-last@example.test",ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
	if err := a.persistSession(secondID,&session{Email:"a-first@example.test",ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
	firstHash,secondHash:=sessionIDHash(firstID),sessionIDHash(secondID)
	defer func(){ _,_=s.pg.Exec(context.Background(),"DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)",firstHash,secondHash) }()
	start:=make(chan struct{})
	var wg sync.WaitGroup
	var firstErr,secondErr error
	wg.Add(2)
	go func(){ defer wg.Done(); <-start; firstErr=s.deleteStoredSessions([]string{firstID,secondID}) }()
	go func(){ defer wg.Done(); <-start; secondErr=s.deleteStoredSessions([]string{secondID,firstID}) }()
	close(start)
	done:=make(chan struct{})
	go func(){ wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("concurrent multi-account logout deadlocked while acquiring advisory locks")
	}
	if firstErr!=nil || secondErr!=nil { t.Fatalf("concurrent multi-account logout errors: %v / %v",firstErr,secondErr) }
	var count int
	if err:=s.pg.QueryRow(ctx,"SELECT count(*) FROM auth_sessions WHERE id_hash IN ($1,$2)",firstHash,secondHash).Scan(&count); err!=nil { t.Fatal(err) }
	if count!=0 { t.Fatalf("multi-account logout left %d durable rows, want 0",count) }
}


func TestPostgresPasswordChangeRejectsAmbiguousNormalizedAuthIdentities(t *testing.T) {
	s, _ := billingTestStores(t)
	ctx := context.Background()
	const canonical = "ambiguous-password-identity@example.test"
	firstID, secondID := newID(), newID()
	oldPassword := "OldPass123"
	if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'First','111',$3,now()),($4,$5,'Second','222',$6,now())",
		firstID, canonical, regressionLegacyPasswordHash(oldPassword),
		secondID, " "+strings.ToUpper(canonical)+" ", regressionLegacyPasswordHash(oldPassword)); err != nil { t.Fatal(err) }
	cookieID := "ambiguous-identity-current-" + newID()
	if err := (&authService{store:s}).persistSession(cookieID,&session{Email:canonical,SessionID:"ambiguous-current",ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
	defer func(){
		_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_sessions WHERE id_hash=$1",sessionIDHash(cookieID))
		_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_users WHERE id IN ($1,$2)",firstID,secondID)
	}()
	count, err := s.changeCustomerPassword(ctx,canonical,oldPassword,"NewStrongPass123",sessionIDHash(cookieID),time.Now())
	if count!=0 || !errors.Is(err,errAuthStoreUnavailable) {
		t.Fatalf("password change with ambiguous normalized identities=(%d,%v), want storage unavailable",count,err)
	}
	var firstHash,secondHash string
	if err:=s.pg.QueryRow(ctx,"SELECT password_hash FROM auth_users WHERE id=$1",firstID).Scan(&firstHash);err!=nil{t.Fatal(err)}
	if err:=s.pg.QueryRow(ctx,"SELECT password_hash FROM auth_users WHERE id=$1",secondID).Scan(&secondHash);err!=nil{t.Fatal(err)}
	if ok,_:=verifyPassword(firstHash,oldPassword);!ok{t.Fatal("ambiguous identity changed first password hash")}
	if ok,_:=verifyPassword(secondHash,oldPassword);!ok{t.Fatal("ambiguous identity changed second password hash")}
	var sessions int
	if err:=s.pg.QueryRow(ctx,"SELECT count(*) FROM auth_sessions WHERE id_hash=$1",sessionIDHash(cookieID)).Scan(&sessions);err!=nil{t.Fatal(err)}
	if sessions!=1{t.Fatalf("ambiguous identity changed current session row count to %d, want 1",sessions)}
}


func TestJSONPasswordChangeRejectsAmbiguousNormalizedAuthUsersWithoutMutation(t *testing.T) {
	s, err := NewStore("")
	if err != nil { t.Fatal(err) }
	const email = "json-ambiguous-password@example.test"
	first := &AuthUser{ID:"json-ambiguous-first",Email:email,Name:"First",PasswordHash:regressionLegacyPasswordHash("OldPass123")}
	second := &AuthUser{ID:"json-ambiguous-second",Email:" "+strings.ToUpper(email)+" ",Name:"Second",PasswordHash:regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[first.ID],s.AuthUsers[second.ID]=first,second
	currentHash:="json-ambiguous-current"
	otherHash:="json-ambiguous-other"
	current:=&StoredSession{Email:email,SessionID:"current",ExpiresAt:time.Now().Add(time.Hour)}
	other:=&StoredSession{Email:email,SessionID:"other",ExpiresAt:time.Now().Add(time.Hour)}
	s.Sessions[currentHash],s.Sessions[otherHash]=current,other
	count,err:=s.changeCustomerPassword(context.Background(),email,"OldPass123","NewStrongPass123",currentHash,time.Now())
	if count!=0 || !errors.Is(err,errAuthStoreUnavailable) { t.Fatalf("JSON ambiguous password change=(%d,%v), want storage unavailable",count,err) }
	for _,user:=range []*AuthUser{first,second} { if ok,_:=verifyPassword(user.PasswordHash,"OldPass123");!ok { t.Fatalf("ambiguous JSON identity %s password mutated",user.ID) } }
	if s.Sessions[currentHash]!=current || s.Sessions[otherHash]!=other { t.Fatal("ambiguous JSON identity changed session set") }
}

func TestJSONHTTPPasswordChangeAmbiguousIdentityReturns503WithoutCookieClear(t *testing.T) {
	s,err:=NewStore("")
	if err!=nil { t.Fatal(err) }
	auth:=newAuthService(OIDCConfig{},nil); auth.store=s
	h:=handlerWithAuth(s,OIDCConfig{},auth)
	const email="json-http-ambiguous-password@example.test"
	first:=&AuthUser{ID:"json-http-ambiguous-first",Email:email,Name:"First",PasswordHash:regressionLegacyPasswordHash("OldPass123")}
	second:=&AuthUser{ID:"json-http-ambiguous-second",Email:" "+strings.ToUpper(email)+" ",Name:"Second",PasswordHash:regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[first.ID],s.AuthUsers[second.ID]=first,second
	cookieID:="json-http-ambiguous-cookie"
	if err:=auth.persistSession(cookieID,&session{Email:email,SessionID:"current",ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
	req:=httptest.NewRequest(http.MethodPost,"/api/v1/customer/password/change",strings.NewReader(`{"current_password":"OldPass123","new_password":"NewStrongPass123"}`))
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:cookieID})
	rec:=httptest.NewRecorder(); h.ServeHTTP(rec,req)
	if rec.Code!=http.StatusServiceUnavailable { t.Fatalf("ambiguous JSON HTTP password change=%d body=%s, want 503",rec.Code,rec.Body) }
	if len(rec.Result().Cookies())!=0 { t.Fatal("ambiguous JSON password change emitted cookie invalidation") }
	for _,user:=range []*AuthUser{first,second} { if ok,_:=verifyPassword(user.PasswordHash,"OldPass123");!ok { t.Fatalf("ambiguous JSON HTTP identity %s password mutated",user.ID) } }
	if s.Sessions[sessionIDHash(cookieID)]==nil { t.Fatal("ambiguous JSON HTTP password change removed current session") }
}

func TestPostgresHTTPPasswordChangeAmbiguousIdentityReturns503WithoutCookieClear(t *testing.T) {
	s,_:=billingTestStores(t)
	auth:=newAuthService(OIDCConfig{},nil); auth.store=s
	h:=handlerWithAuth(s,OIDCConfig{},auth)
	ctx:=context.Background()
	const email="pg-http-ambiguous-password@example.test"
	firstID,secondID:=newID(),newID()
	oldHash:=regressionLegacyPasswordHash("OldPass123")
	if _,err:=s.pg.Exec(ctx,"INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'First','111',$3,now()),($4,$5,'Second','222',$6,now())",firstID,email,oldHash,secondID," "+strings.ToUpper(email)+" ",oldHash);err!=nil{t.Fatal(err)}
	cookieID:="pg-http-ambiguous-cookie-"+newID()
	if err:=auth.persistSession(cookieID,&session{Email:email,SessionID:"pg-current",ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
	defer func(){_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_sessions WHERE id_hash=$1",sessionIDHash(cookieID));_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_users WHERE id IN ($1,$2)",firstID,secondID)}()
	req:=httptest.NewRequest(http.MethodPost,"/api/v1/customer/password/change",strings.NewReader(`{"current_password":"OldPass123","new_password":"NewStrongPass123"}`))
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:cookieID})
	rec:=httptest.NewRecorder();h.ServeHTTP(rec,req)
	if rec.Code!=http.StatusServiceUnavailable { t.Fatalf("ambiguous PostgreSQL HTTP password change=%d body=%s, want 503",rec.Code,rec.Body) }
	if len(rec.Result().Cookies())!=0 { t.Fatal("ambiguous PostgreSQL HTTP password change emitted cookie invalidation") }
	for _,id:=range []string{firstID,secondID} {
		var got string
		if err:=s.pg.QueryRow(ctx,"SELECT password_hash FROM auth_users WHERE id=$1",id).Scan(&got);err!=nil{t.Fatal(err)}
		if ok,_:=verifyPassword(got,"OldPass123");!ok{t.Fatalf("ambiguous PostgreSQL HTTP identity %s password mutated",id)}
	}
	var count int
	if err:=s.pg.QueryRow(ctx,"SELECT count(*) FROM auth_sessions WHERE id_hash=$1",sessionIDHash(cookieID)).Scan(&count);err!=nil{t.Fatal(err)}
	if count!=1{t.Fatalf("ambiguous PostgreSQL HTTP password change left %d current rows, want 1",count)}
}

func TestJSONConcurrentSessionCreateAndLogoutSerializeForSameCookie(t *testing.T) {
	s,err:=NewStore("");if err!=nil{t.Fatal(err)}
	a:=newAuthService(OIDCConfig{},nil);a.store=s
	cookieID:="json-login-logout-race"
	if err:=a.persistSession(cookieID,&session{Email:"login-logout@example.test",SessionID:"before",ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
	start:=make(chan struct{});var wg sync.WaitGroup
	var createErr,logoutErr error
	wg.Add(2)
	go func(){defer wg.Done();<-start;createErr=a.persistSession(cookieID,&session{Email:"login-logout@example.test",SessionID:"after",ExpiresAt:time.Now().Add(time.Hour)})}()
	go func(){defer wg.Done();<-start;logoutErr=s.deleteStoredSessions([]string{cookieID})}()
	close(start);wg.Wait()
	if logoutErr!=nil{t.Fatalf("JSON logout=%v",logoutErr)}
	stored:=s.Sessions[sessionIDHash(cookieID)]
	if createErr==nil {
		if stored==nil || stored.SessionID!="after"{t.Fatal("login succeeded after serialized logout but new session is missing")}
	} else {
		if !errors.Is(createErr,errAuthStoreUnavailable){t.Fatalf("JSON concurrent create error=%v",createErr)}
		if stored!=nil{t.Fatal("logout completed after rejected duplicate create but old session remains")}
	}
}

func TestPostgresConcurrentSessionCreateAndLogoutSerializeForSameCookie(t *testing.T) {
	s,_:=billingTestStores(t)
	a:=newAuthService(OIDCConfig{},nil);a.store=s
	ctx,cancel:=context.WithTimeout(context.Background(),10*time.Second);defer cancel()
	cookieID:="pg-login-logout-race-"+newID()
	if err:=a.persistSession(cookieID,&session{Email:"pg-login-logout@example.test",SessionID:"before",ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
	key:=sessionIDHash(cookieID);defer func(){_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_sessions WHERE id_hash=$1",key)}()
	start:=make(chan struct{});var wg sync.WaitGroup
	var createErr,logoutErr error
	wg.Add(2)
	go func(){defer wg.Done();<-start;createErr=a.persistSession(cookieID,&session{Email:"pg-login-logout@example.test",SessionID:"after",ExpiresAt:time.Now().Add(time.Hour)})}()
	go func(){defer wg.Done();<-start;logoutErr=s.deleteStoredSessions([]string{cookieID})}()
	close(start);done:=make(chan struct{});go func(){wg.Wait();close(done)}()
	select{case <-done:case <-ctx.Done():t.Fatal("PostgreSQL create/logout deadlocked on account lock")}
	if logoutErr!=nil{t.Fatalf("PostgreSQL logout=%v",logoutErr)}
	var count int;var sessionID string
	err:=s.pg.QueryRow(ctx,"SELECT count(*),COALESCE(max(session_id),'') FROM auth_sessions WHERE id_hash=$1",key).Scan(&count,&sessionID)
	if err!=nil{t.Fatal(err)}
	if createErr==nil {
		if count!=1 || sessionID!="after"{t.Fatalf("login succeeded after serialized logout but row count/session=%d/%q",count,sessionID)}
	} else {
		if !errors.Is(createErr,errAuthStoreUnavailable){t.Fatalf("PostgreSQL concurrent create error=%v",createErr)}
		if count!=0{t.Fatalf("logout completed after rejected duplicate create but %d old rows remain",count)}
	}
}


func TestJSONHTTPBulkRevokeSaveFailureReturns503AndRestoresAllSessions(t *testing.T) {
	s:=newJSONSaveFailureStore(t)
	auth:=newAuthService(OIDCConfig{},nil);auth.store=s
	h:=handlerWithAuth(s,OIDCConfig{},auth)
	const email="json-http-bulk-revoke-failure@example.test"
	cookieID:="json-http-bulk-current"
	currentHash:=sessionIDHash(cookieID)
	current:=&StoredSession{Email:email,SessionID:"current",ExpiresAt:time.Now().Add(time.Hour),CreatedAt:time.Now(),LastSeenAt:time.Now()}
	other:=&StoredSession{Email:email,SessionID:"other",ExpiresAt:time.Now().Add(time.Hour)}
	s.Sessions[currentHash]=current
	s.Sessions["json-http-bulk-other"]=other
	req:=httptest.NewRequest(http.MethodDelete,"/api/v1/customer/sessions",nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:cookieID})
	rec:=httptest.NewRecorder();h.ServeHTTP(rec,req)
	if rec.Code!=http.StatusServiceUnavailable{t.Fatalf("JSON bulk revoke HTTP=%d body=%s, want 503",rec.Code,rec.Body)}
	if len(rec.Result().Cookies())!=0{t.Fatal("failed JSON bulk revoke emitted cookie invalidation")}
	if s.Sessions[currentHash]!=current || s.Sessions["json-http-bulk-other"]!=other{t.Fatal("failed JSON bulk revoke did not restore complete session set")}
}

func TestPostgresHTTPBulkRevokeFailureReturns503AndPreservesAllSessions(t *testing.T) {
	s,_:=billingTestStores(t)
	auth:=newAuthService(OIDCConfig{},nil);auth.store=s
	h:=handlerWithAuth(s,OIDCConfig{},auth)
	ctx:=context.Background()
	const email="pg-http-bulk-revoke-failure@example.test"
	currentID:="pg-http-bulk-current-"+newID()
	otherID:="pg-http-bulk-other-"+newID()
	for _,item:=range []struct{id,sid string}{{currentID,"current"},{otherID,"other"}}{
		if err:=auth.persistSession(item.id,&session{Email:email,SessionID:item.sid,ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
	}
	currentHash,otherHash:=sessionIDHash(currentID),sessionIDHash(otherID)
	triggerName:="zillbill_http_bulk_revoke_fail_"+newID()
	functionName:=triggerName+"_fn"
	if _,err:=s.pg.Exec(ctx,"CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+otherHash+"' THEN RAISE EXCEPTION 'synthetic HTTP bulk revoke failure'; END IF; RETURN OLD; END $$");err!=nil{t.Fatal(err)}
	if _,err:=s.pg.Exec(ctx,"CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()");err!=nil{t.Fatal(err)}
	t.Cleanup(func(){_,_=s.pg.Exec(context.Background(),"DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions");_,_=s.pg.Exec(context.Background(),"DROP FUNCTION IF EXISTS "+functionName+"()");_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)",currentHash,otherHash)})
	req:=httptest.NewRequest(http.MethodDelete,"/api/v1/customer/sessions",nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:currentID})
	rec:=httptest.NewRecorder();h.ServeHTTP(rec,req)
	if rec.Code!=http.StatusServiceUnavailable{t.Fatalf("PostgreSQL bulk revoke HTTP=%d body=%s, want 503",rec.Code,rec.Body)}
	if len(rec.Result().Cookies())!=0{t.Fatal("failed PostgreSQL bulk revoke emitted cookie invalidation")}
	for _,hash:=range []string{currentHash,otherHash}{var count int;if err:=s.pg.QueryRow(ctx,"SELECT count(*) FROM auth_sessions WHERE id_hash=$1",hash).Scan(&count);err!=nil{t.Fatal(err)};if count!=1{t.Fatalf("failed PostgreSQL bulk revoke left %d rows for hash %s, want 1",count,hash)}}
}


func TestJSONRegistrationAndPasswordMigrationRejectLegacyNormalizedIdentity(t *testing.T) {
	s,err:=NewStore("");if err!=nil{t.Fatal(err)}
	const email="legacy-identity-write@example.test"
	legacy:=&AuthUser{ID:"legacy-padded-user",Email:" "+strings.ToUpper(email)+" ",Name:"Legacy",PasswordHash:regressionLegacyPasswordHash("OldPass123")}
	s.AuthUsers[legacy.ID]=legacy
	if _,err:=s.RegisterAuthUser(context.Background(),"New",email,"","NewStrongPass123",time.Now());!errors.Is(err,errAuthExists){t.Fatalf("JSON register against padded legacy auth identity=%v, want errAuthExists",err)}
	if err:=s.SetOwnPassword(context.Background(),email,"New","NewStrongPass123",time.Now());!errors.Is(err,errAuthExists){t.Fatalf("JSON password migration against padded legacy identity=%v, want errAuthExists",err)}
	if len(s.AuthUsers)!=1 || s.AuthUsers[legacy.ID]!=legacy {t.Fatal("JSON duplicate identity write mutated auth-user set")}
}

func TestJSONRegistrationRejectsLegacyPaddedTenantAccount(t *testing.T) {
	s,err:=NewStore("");if err!=nil{t.Fatal(err)}
	const email="legacy-account-registration@example.test"
	s.Accounts["legacy-account"]=&Account{ID:"legacy-account",Email:" "+strings.ToUpper(email)+" ",Restaurant:"Legacy"}
	if _,err:=s.RegisterAuthUser(context.Background(),"New",email,"","NewStrongPass123",time.Now());!errors.Is(err,errAuthExists){t.Fatalf("JSON register against padded tenant account=%v, want errAuthExists",err)}
	if len(s.AuthUsers)!=0{t.Fatal("JSON registration created auth identity for existing legacy account")}
}

func TestPostgresRegistrationAndPasswordMigrationRejectLegacyNormalizedIdentity(t *testing.T) {
	s,_:=billingTestStores(t)
	ctx:=context.Background()
	const email="pg-legacy-identity-write@example.test"
	id:=newID()
	if _,err:=s.pg.Exec(ctx,"INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Legacy','111',$3,now())",id," "+strings.ToUpper(email)+" ",regressionLegacyPasswordHash("OldPass123"));err!=nil{t.Fatal(err)}
	defer func(){_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_users WHERE id=$1",id)}()
	if _,err:=s.RegisterAuthUser(ctx,"New",email,"","NewStrongPass123",time.Now());!errors.Is(err,errAuthExists){t.Fatalf("PostgreSQL register against padded legacy auth identity=%v, want errAuthExists",err)}
	if err:=s.SetOwnPassword(ctx,email,"New","NewStrongPass123",time.Now());!errors.Is(err,errAuthExists){t.Fatalf("PostgreSQL password migration against padded legacy identity=%v, want errAuthExists",err)}
	var count int
	if err:=s.pg.QueryRow(ctx,"SELECT count(*) FROM auth_users WHERE lower(btrim(email))=$1",email).Scan(&count);err!=nil{t.Fatal(err)}
	if count!=1{t.Fatalf("PostgreSQL legacy identity writes left %d normalized rows, want 1",count)}
}

func TestPostgresRegistrationRejectsLegacyPaddedTenantAccount(t *testing.T) {
	s,_:=billingTestStores(t)
	ctx:=context.Background()
	const email="pg-legacy-account-registration@example.test"
	accountID:=newID()
	if _,err:=s.pg.Exec(ctx,"INSERT INTO accounts(id,email,restaurant_name,slug,password_hash,created_at) VALUES($1,$2,'Legacy Cafe',$3,'legacy-test-hash',now())",accountID," "+strings.ToUpper(email)+" ","legacy-"+accountID[:8]);err!=nil{t.Fatal(err)}
	defer func(){_,_=s.pg.Exec(context.Background(),"DELETE FROM accounts WHERE id=$1",accountID)}()
	if _,err:=s.RegisterAuthUser(ctx,"New",email,"","NewStrongPass123",time.Now());!errors.Is(err,errAuthExists){t.Fatalf("PostgreSQL register against padded tenant account=%v, want errAuthExists",err)}
	var count int
	if err:=s.pg.QueryRow(ctx,"SELECT count(*) FROM auth_users WHERE lower(btrim(email))=$1",email).Scan(&count);err!=nil{t.Fatal(err)}
	if count!=0{t.Fatalf("PostgreSQL registration created %d auth rows for existing account",count)}
}


func TestJSONConcurrentIndividualAndBulkRevocationSerialize(t *testing.T) {
	s,err:=NewStore("");if err!=nil{t.Fatal(err)}
	a:=newAuthService(OIDCConfig{},nil);a.store=s
	const iterations=20
	for i:=0;i<iterations;i++{
		email:="json-individual-bulk-revoke-"+strconv.Itoa(i)+"@example.test"
		currentID:="json-revoke-current-"+strconv.Itoa(i)
		otherID:="json-revoke-other-"+strconv.Itoa(i)
		if err:=a.persistSession(currentID,&session{Email:email,SessionID:"current-"+strconv.Itoa(i),ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
		if err:=a.persistSession(otherID,&session{Email:email,SessionID:"other-"+strconv.Itoa(i),ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
		start:=make(chan struct{});var wg sync.WaitGroup
		var individualErr,bulkErr error
		wg.Add(2)
		go func(){defer wg.Done();<-start;_,individualErr=s.revokeManagedSession(context.Background(),email,"other-"+strconv.Itoa(i))}()
		go func(){defer wg.Done();<-start;_,bulkErr=s.revokeOtherManagedSessions(context.Background(),email,sessionIDHash(currentID))}()
		close(start);wg.Wait()
		if individualErr!=nil && !errors.Is(individualErr,errManagedSessionNotFound){t.Fatalf("iteration %d JSON individual revoke=%v",i,individualErr)}
		if bulkErr!=nil{t.Fatalf("iteration %d JSON bulk revoke=%v",i,bulkErr)}
		if s.Sessions[sessionIDHash(currentID)]==nil{t.Fatalf("iteration %d JSON bulk revoke removed current session",i)}
		if s.Sessions[sessionIDHash(otherID)]!=nil{t.Fatalf("iteration %d JSON individual/bulk revoke left other session",i)}
	}
}

func TestPostgresConcurrentIndividualAndBulkRevocationSerialize(t *testing.T) {
	s,_:=billingTestStores(t)
	ctx,cancel:=context.WithTimeout(context.Background(),20*time.Second);defer cancel()
	const iterations=20
	for i:=0;i<iterations;i++{
		email:="pg-individual-bulk-revoke-"+strconv.Itoa(i)+"@example.test"
		currentID:="pg-revoke-current-"+strconv.Itoa(i)+"-"+newID()
		otherID:="pg-revoke-other-"+strconv.Itoa(i)+"-"+newID()
		if err:=(&authService{store:s}).persistSession(currentID,&session{Email:email,SessionID:"current-"+strconv.Itoa(i),ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
		if err:=(&authService{store:s}).persistSession(otherID,&session{Email:email,SessionID:"other-"+strconv.Itoa(i),ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
		start:=make(chan struct{});var wg sync.WaitGroup
		var individualErr,bulkErr error
		wg.Add(2)
		go func(){defer wg.Done();<-start;_,individualErr=s.revokeManagedSession(ctx,email,"other-"+strconv.Itoa(i))}()
		go func(){defer wg.Done();<-start;_,bulkErr=s.revokeOtherManagedSessions(ctx,email,sessionIDHash(currentID))}()
		close(start);done:=make(chan struct{});go func(){wg.Wait();close(done)}()
		select{case <-done:case <-ctx.Done():t.Fatalf("iteration %d PostgreSQL individual/bulk revoke deadlocked",i)}
		if individualErr!=nil && !errors.Is(individualErr,errManagedSessionNotFound){t.Fatalf("iteration %d PostgreSQL individual revoke=%v",i,individualErr)}
		if bulkErr!=nil{t.Fatalf("iteration %d PostgreSQL bulk revoke=%v",i,bulkErr)}
		var currentCount,otherCount int
		if err:=s.pg.QueryRow(ctx,"SELECT count(*) FROM auth_sessions WHERE id_hash=$1",sessionIDHash(currentID)).Scan(&currentCount);err!=nil{t.Fatal(err)}
		if err:=s.pg.QueryRow(ctx,"SELECT count(*) FROM auth_sessions WHERE id_hash=$1",sessionIDHash(otherID)).Scan(&otherCount);err!=nil{t.Fatal(err)}
		if currentCount!=1 || otherCount!=0{t.Fatalf("iteration %d PostgreSQL revoke left current/other=%d/%d, want 1/0",i,currentCount,otherCount)}
		if _,err:=s.pg.Exec(ctx,"DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)",sessionIDHash(currentID),sessionIDHash(otherID));err!=nil{t.Fatal(err)}
	}
}


func TestJSONHTTPIndividualRevokeSaveFailureReturns503AndPreservesRecord(t *testing.T) {
	s:=newJSONSaveFailureStore(t)
	auth:=newAuthService(OIDCConfig{},nil);auth.store=s
	h:=handlerWithAuth(s,OIDCConfig{},auth)
	cookieID:="json-http-individual-revoke-cookie"
	currentHash:=sessionIDHash(cookieID)
	current:=&StoredSession{Email:"json-http-individual-revoke@example.test",SessionID:"public-json-revoke",ExpiresAt:time.Now().Add(time.Hour),CreatedAt:time.Now(),LastSeenAt:time.Now()}
	s.Sessions[currentHash]=current
	req:=httptest.NewRequest(http.MethodDelete,"/api/v1/customer/sessions/public-json-revoke",nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:cookieID})
	rec:=httptest.NewRecorder();h.ServeHTTP(rec,req)
	if rec.Code!=http.StatusServiceUnavailable{t.Fatalf("JSON individual revoke HTTP=%d body=%s, want 503",rec.Code,rec.Body)}
	if len(rec.Result().Cookies())!=0{t.Fatal("failed JSON individual revoke emitted cookie invalidation")}
	if s.Sessions[currentHash]!=current{t.Fatal("failed JSON individual revoke did not restore session record")}
}

func TestJSONHTTPMultiCookieLogoutSaveFailureIsAtomicAndKeepsCookies(t *testing.T) {
	s:=newJSONSaveFailureStore(t)
	auth:=newAuthService(OIDCConfig{},nil);auth.store=s
	firstID,secondID:="json-http-logout-first","json-http-logout-second"
	firstHash,secondHash:=sessionIDHash(firstID),sessionIDHash(secondID)
	now:=time.Now()
	first:=&StoredSession{Email:"json-http-logout@example.test",SessionID:"first",ExpiresAt:now.Add(time.Hour),CreatedAt:now,LastSeenAt:now}
	second:=&StoredSession{Email:"json-http-logout@example.test",SessionID:"second",ExpiresAt:now.Add(time.Hour),CreatedAt:now,LastSeenAt:now}
	s.Sessions[firstHash],s.Sessions[secondHash]=first,second
	req:=httptest.NewRequest(http.MethodPost,"/api/v1/auth/logout",nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:firstID})
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:secondID})
	rec:=httptest.NewRecorder();auth.handleLogout(rec,req)
	if rec.Code!=http.StatusServiceUnavailable{t.Fatalf("JSON multi-cookie logout HTTP=%d body=%s, want 503",rec.Code,rec.Body)}
	if len(rec.Result().Cookies())!=0{t.Fatal("failed JSON multi-cookie logout emitted cookie invalidation")}
	if s.Sessions[firstHash]!=first || s.Sessions[secondHash]!=second{t.Fatal("failed JSON multi-cookie logout did not restore both session records")}
}


func TestPostgresHTTPMultiAccountLogoutFailureRollsBackAllAccounts(t *testing.T) {
	s,_:=billingTestStores(t)
	auth:=newAuthService(OIDCConfig{},nil);auth.store=s
	firstID,secondID:="pg-multi-account-first-"+newID(),"pg-multi-account-second-"+newID()
	firstEmail,secondEmail:="a-multi-account@example.test","z-multi-account@example.test"
	if err:=auth.persistSession(firstID,&session{Email:firstEmail,SessionID:"first",ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
	if err:=auth.persistSession(secondID,&session{Email:secondEmail,SessionID:"second",ExpiresAt:time.Now().Add(time.Hour)});err!=nil{t.Fatal(err)}
	firstHash,secondHash:=sessionIDHash(firstID),sessionIDHash(secondID)
	triggerName:="zillbill_multi_account_logout_fail_"+newID()
	functionName:=triggerName+"_fn"
	if _,err:=s.pg.Exec(context.Background(),"CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+secondHash+"' THEN RAISE EXCEPTION 'synthetic cross-account logout failure'; END IF; RETURN OLD; END $$");err!=nil{t.Fatal(err)}
	if _,err:=s.pg.Exec(context.Background(),"CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()");err!=nil{t.Fatal(err)}
	t.Cleanup(func(){_,_=s.pg.Exec(context.Background(),"DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions");_,_=s.pg.Exec(context.Background(),"DROP FUNCTION IF EXISTS "+functionName+"()");_,_=s.pg.Exec(context.Background(),"DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)",firstHash,secondHash)})
	req:=httptest.NewRequest(http.MethodPost,"/api/v1/auth/logout",nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:firstID})
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:secondID})
	rec:=httptest.NewRecorder();auth.handleLogout(rec,req)
	if rec.Code!=http.StatusServiceUnavailable{t.Fatalf("cross-account logout HTTP=%d body=%s, want 503",rec.Code,rec.Body)}
	if len(rec.Result().Cookies())!=0{t.Fatal("failed cross-account logout emitted cookie invalidation")}
	for _,hash:=range []string{firstHash,secondHash}{var count int;if err:=s.pg.QueryRow(context.Background(),"SELECT count(*) FROM auth_sessions WHERE id_hash=$1",hash).Scan(&count);err!=nil{t.Fatal(err)};if count!=1{t.Fatalf("cross-account logout failure left %d rows for %s, want 1",count,hash)}}
}

func TestJSONHTTPMultiAccountLogoutSaveFailureRollsBackAllAccounts(t *testing.T) {
	s:=newJSONSaveFailureStore(t)
	auth:=newAuthService(OIDCConfig{},nil);auth.store=s
	firstID,secondID:="json-multi-account-first","json-multi-account-second"
	firstHash,secondHash:=sessionIDHash(firstID),sessionIDHash(secondID)
	now:=time.Now()
	first:=&StoredSession{Email:"a-json-multi-account@example.test",SessionID:"first",ExpiresAt:now.Add(time.Hour),CreatedAt:now,LastSeenAt:now}
	second:=&StoredSession{Email:"z-json-multi-account@example.test",SessionID:"second",ExpiresAt:now.Add(time.Hour),CreatedAt:now,LastSeenAt:now}
	s.Sessions[firstHash],s.Sessions[secondHash]=first,second
	req:=httptest.NewRequest(http.MethodPost,"/api/v1/auth/logout",nil)
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:firstID})
	req.AddCookie(&http.Cookie{Name:sessionCookieName,Value:secondID})
	rec:=httptest.NewRecorder();auth.handleLogout(rec,req)
	if rec.Code!=http.StatusServiceUnavailable{t.Fatalf("JSON cross-account logout HTTP=%d body=%s, want 503",rec.Code,rec.Body)}
	if len(rec.Result().Cookies())!=0{t.Fatal("failed JSON cross-account logout emitted cookie invalidation")}
	if s.Sessions[firstHash]!=first || s.Sessions[secondHash]!=second{t.Fatal("failed JSON cross-account logout did not restore both account sessions")}
}


// Deterministic login/revocation ordering regressions. Competing goroutines are
// coordinated to force both serialization orders. A prior current session must
// survive either order; a login before bulk revocation is revoked, while a login
// after bulk revocation remains durable.
func TestJSONConcurrentLoginAndBulkRevocationBothOrders(t *testing.T) {
 s, err := NewStore("")
 if err != nil { t.Fatal(err) }
 auth := newAuthService(OIDCConfig{}, nil)
 auth.store = s
 for _, loginFirst := range []bool{true, false} {
  suffix := "revoke-first"
  if loginFirst { suffix = "login-first" }
  email := "json-login-revoke-" + suffix + "@example.test"
  currentID := "json-login-revoke-current-" + suffix
  loginID := "json-login-revoke-new-" + suffix
  if err := auth.persistSession(currentID, &session{Email:email, SessionID:"current-"+suffix, ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
  currentHash := sessionIDHash(currentID)
  loginDone := make(chan error, 1)
  revokeDone := make(chan error, 1)
  handoff := make(chan struct{})
  if loginFirst {
   go func() { loginDone <- auth.persistSession(loginID, &session{Email:email, SessionID:"login-"+suffix, ExpiresAt:time.Now().Add(time.Hour)}); close(handoff) }()
   go func() { <-handoff; _, err := s.revokeOtherManagedSessions(context.Background(), email, currentHash); revokeDone <- err }()
  } else {
   go func() { _, err := s.revokeOtherManagedSessions(context.Background(), email, currentHash); revokeDone <- err; close(handoff) }()
   go func() { <-handoff; loginDone <- auth.persistSession(loginID, &session{Email:email, SessionID:"login-"+suffix, ExpiresAt:time.Now().Add(time.Hour)}) }()
  }
  if err := <-loginDone; err != nil { t.Fatalf("%s JSON login: %v", suffix, err) }
  if err := <-revokeDone; err != nil { t.Fatalf("%s JSON bulk revoke: %v", suffix, err) }
  if s.Sessions[currentHash] == nil { t.Fatalf("%s JSON revocation removed current session", suffix) }
  _, loginExists := s.Sessions[sessionIDHash(loginID)]
  if loginExists != !loginFirst { t.Fatalf("%s JSON login session exists=%v, want %v", suffix, loginExists, !loginFirst) }
 }
}

func TestPostgresConcurrentLoginAndBulkRevocationBothOrders(t *testing.T) {
 s, _ := billingTestStores(t)
 ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
 defer cancel()
 auth := newAuthService(OIDCConfig{}, nil)
 auth.store = s
 for _, loginFirst := range []bool{true, false} {
  suffix := "revoke-first"
  if loginFirst { suffix = "login-first" }
  email := "pg-login-revoke-" + suffix + "@example.test"
  currentID := "pg-login-revoke-current-" + suffix + "-" + newID()
  loginID := "pg-login-revoke-new-" + suffix + "-" + newID()
  if err := auth.persistSession(currentID, &session{Email:email, SessionID:"current-"+suffix, ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
  currentHash := sessionIDHash(currentID)
  loginDone := make(chan error, 1)
  revokeDone := make(chan error, 1)
  handoff := make(chan struct{})
  if loginFirst {
   go func() { loginDone <- auth.persistSession(loginID, &session{Email:email, SessionID:"login-"+suffix, ExpiresAt:time.Now().Add(time.Hour)}); close(handoff) }()
   go func() { <-handoff; _, err := s.revokeOtherManagedSessions(ctx, email, currentHash); revokeDone <- err }()
  } else {
   go func() { _, err := s.revokeOtherManagedSessions(ctx, email, currentHash); revokeDone <- err; close(handoff) }()
   go func() { <-handoff; loginDone <- auth.persistSession(loginID, &session{Email:email, SessionID:"login-"+suffix, ExpiresAt:time.Now().Add(time.Hour)}) }()
  }
  if err := <-loginDone; err != nil { t.Fatalf("%s PostgreSQL login: %v", suffix, err) }
  if err := <-revokeDone; err != nil { t.Fatalf("%s PostgreSQL bulk revoke: %v", suffix, err) }
  var currentCount, loginCount int
  if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", currentHash).Scan(&currentCount); err != nil { t.Fatal(err) }
  if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(loginID)).Scan(&loginCount); err != nil { t.Fatal(err) }
  if currentCount != 1 { t.Fatalf("%s PostgreSQL current session count=%d, want 1", suffix, currentCount) }
  wantLogin := 0
  if !loginFirst { wantLogin = 1 }
  if loginCount != wantLogin { t.Fatalf("%s PostgreSQL login session count=%d, want %d", suffix, loginCount, wantLogin) }
  if _, err := s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)", currentHash, sessionIDHash(loginID)); err != nil { t.Fatal(err) }
 }
}


// A failure after the password UPDATE but during session deletion must roll
// back both mutations in the same PostgreSQL transaction. This complements the
// UPDATE-trigger failure test, which fails before the session DELETE is reached.
func TestPostgresPasswordChangeDeleteFailureRollsBackPasswordAndSessions(t *testing.T) {
 s, _ := billingTestStores(t)
 ctx := context.Background()
 fixture := seedBillingFixture(t, s, "password-change-delete-failure", time.Now().UTC())
 email := fixture.slug + "@example.test"
 oldPassword := "OldPass123"
 if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())", newID(), email, regressionLegacyPasswordHash(oldPassword)); err != nil { t.Fatal(err) }
 currentID := "password-delete-failure-current-" + newID()
 otherID := "password-delete-failure-other-" + newID()
 auth := &authService{store:s}
 if err := auth.persistSession(currentID, &session{Email:email, SessionID:"current", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
 if err := auth.persistSession(otherID, &session{Email:email, SessionID:"other", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
 currentHash, otherHash := sessionIDHash(currentID), sessionIDHash(otherID)
 triggerName := "zillbill_password_delete_fail_" + newID()
 functionName := triggerName + "_fn"
 if _, err := s.pg.Exec(ctx, "CREATE FUNCTION "+functionName+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '"+otherHash+"' THEN RAISE EXCEPTION 'synthetic password session deletion failure'; END IF; RETURN OLD; END $$"); err != nil { t.Fatal(err) }
 if _, err := s.pg.Exec(ctx, "CREATE TRIGGER "+triggerName+" BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION "+functionName+"()"); err != nil { t.Fatal(err) }
 t.Cleanup(func() {
  _, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS "+triggerName+" ON auth_sessions")
  _, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+functionName+"()")
  _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)", currentHash, otherHash)
  _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE email=$1", email)
 })
 count, err := s.changeCustomerPassword(ctx, email, oldPassword, "NewStrongPass123", currentHash, time.Now())
 if count != 0 || !errors.Is(err, errAuthStoreUnavailable) { t.Fatalf("password change delete failure=(%d,%v), want storage unavailable", count, err) }
 var storedHash string
 if err := s.pg.QueryRow(ctx, "SELECT password_hash FROM auth_users WHERE email=$1", email).Scan(&storedHash); err != nil { t.Fatal(err) }
 if ok, _ := verifyPassword(storedHash, oldPassword); !ok { t.Fatal("session-delete failure did not roll back password hash") }
 var currentCount, otherCount int
 if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", currentHash).Scan(&currentCount); err != nil { t.Fatal(err) }
 if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", otherHash).Scan(&otherCount); err != nil { t.Fatal(err) }
 if currentCount != 1 || otherCount != 1 { t.Fatalf("session-delete failure left current/other rows=%d/%d, want 1/1", currentCount, otherCount) }
}


// Exercise login versus individual device revocation in both serialized orders.
// The revoke-before-login ordering must report not-found without preventing a
// subsequent login; login-before-revoke must durably remove only that new device.
func TestJSONConcurrentLoginAndIndividualRevocationBothOrders(t *testing.T) {
 s, err := NewStore("")
 if err != nil { t.Fatal(err) }
 auth := newAuthService(OIDCConfig{}, nil)
 auth.store = s
 for _, loginFirst := range []bool{true, false} {
  suffix := "revoke-first"
  if loginFirst { suffix = "login-first" }
  email := "json-login-individual-" + suffix + "@example.test"
  currentID := "json-login-individual-current-" + suffix
  newCookieID := "json-login-individual-new-" + suffix
  deviceID := "json-device-" + suffix
  if err := auth.persistSession(currentID, &session{Email:email, SessionID:"current-"+suffix, ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
  loginDone := make(chan error, 1)
  revokeDone := make(chan error, 1)
  handoff := make(chan struct{})
  if loginFirst {
   go func() { loginDone <- auth.persistSession(newCookieID, &session{Email:email, SessionID:deviceID, ExpiresAt:time.Now().Add(time.Hour)}); close(handoff) }()
   go func() { <-handoff; _, err := s.revokeManagedSession(context.Background(), email, deviceID); revokeDone <- err }()
  } else {
   go func() { _, err := s.revokeManagedSession(context.Background(), email, deviceID); revokeDone <- err; close(handoff) }()
   go func() { <-handoff; loginDone <- auth.persistSession(newCookieID, &session{Email:email, SessionID:deviceID, ExpiresAt:time.Now().Add(time.Hour)}) }()
  }
  if err := <-loginDone; err != nil { t.Fatalf("%s JSON login: %v", suffix, err) }
  revokeErr := <-revokeDone
  if loginFirst && revokeErr != nil { t.Fatalf("%s JSON individual revoke: %v", suffix, revokeErr) }
  if !loginFirst && !errors.Is(revokeErr, errManagedSessionNotFound) { t.Fatalf("%s JSON revoke-before-login=%v, want not found", suffix, revokeErr) }
  if s.Sessions[sessionIDHash(currentID)] == nil { t.Fatalf("%s JSON individual revoke removed current session", suffix) }
  _, exists := s.Sessions[sessionIDHash(newCookieID)]
  if exists != !loginFirst { t.Fatalf("%s JSON new login exists=%v, want %v", suffix, exists, !loginFirst) }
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
  if loginFirst { suffix = "login-first" }
  email := "pg-login-individual-" + suffix + "@example.test"
  currentID := "pg-login-individual-current-" + suffix + "-" + newID()
  newCookieID := "pg-login-individual-new-" + suffix + "-" + newID()
  deviceID := "pg-device-" + suffix
  if err := auth.persistSession(currentID, &session{Email:email, SessionID:"current-"+suffix, ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
  loginDone := make(chan error, 1)
  revokeDone := make(chan error, 1)
  handoff := make(chan struct{})
  if loginFirst {
   go func() { loginDone <- auth.persistSession(newCookieID, &session{Email:email, SessionID:deviceID, ExpiresAt:time.Now().Add(time.Hour)}); close(handoff) }()
   go func() { <-handoff; _, err := s.revokeManagedSession(ctx, email, deviceID); revokeDone <- err }()
  } else {
   go func() { _, err := s.revokeManagedSession(ctx, email, deviceID); revokeDone <- err; close(handoff) }()
   go func() { <-handoff; loginDone <- auth.persistSession(newCookieID, &session{Email:email, SessionID:deviceID, ExpiresAt:time.Now().Add(time.Hour)}) }()
  }
  if err := <-loginDone; err != nil { t.Fatalf("%s PostgreSQL login: %v", suffix, err) }
  revokeErr := <-revokeDone
  if loginFirst && revokeErr != nil { t.Fatalf("%s PostgreSQL individual revoke: %v", suffix, revokeErr) }
  if !loginFirst && !errors.Is(revokeErr, errManagedSessionNotFound) { t.Fatalf("%s PostgreSQL revoke-before-login=%v, want not found", suffix, revokeErr) }
  var currentCount, loginCount int
  if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(currentID)).Scan(&currentCount); err != nil { t.Fatal(err) }
  if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(newCookieID)).Scan(&loginCount); err != nil { t.Fatal(err) }
  if currentCount != 1 { t.Fatalf("%s PostgreSQL current session count=%d, want 1", suffix, currentCount) }
  wantLogin := 0
  if !loginFirst { wantLogin = 1 }
  if loginCount != wantLogin { t.Fatalf("%s PostgreSQL new login count=%d, want %d", suffix, loginCount, wantLogin) }
  if _, err := s.pg.Exec(ctx, "DELETE FROM auth_sessions WHERE id_hash IN ($1,$2)", sessionIDHash(currentID), sessionIDHash(newCookieID)); err != nil { t.Fatal(err) }
 }
}


func TestPostgresHTTPLoginSessionPersistenceFailureReturns503WithoutCookie(t *testing.T) {
    s, other := billingTestStores(t)
    ctx := context.Background()
    fixture := seedBillingFixture(t, s, "login-session-persist-failure", time.Now().UTC())
    email := fixture.slug + "@example.test"
    if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())", newID(), email, regressionLegacyPasswordHash("CorrectPass123")); err != nil {
        t.Fatal(err)
    }
    triggerName := "zillbill_login_session_insert_fail_" + newID()
    functionName := triggerName + "_fn"
    if _, err := s.pg.Exec(ctx, "CREATE FUNCTION " + functionName + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic login session persistence failure'; END $$"); err != nil {
        t.Fatal(err)
    }
    if _, err := s.pg.Exec(ctx, "CREATE TRIGGER " + triggerName + " BEFORE INSERT ON auth_sessions FOR EACH ROW EXECUTE FUNCTION " + functionName + "()"); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() {
        _, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS " + triggerName + " ON auth_sessions")
        _, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS " + functionName + "()")
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE email=$1", email)
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE email=$1", email)
    })
    h := HandlerWithConfig(other, OIDCConfig{AuthMode:"own", LoginRateLimit:-1, SignupRateLimit:-1})
    rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/login", "{\"email\":\""+email+"\",\"password\":\"CorrectPass123\"}", "")
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("login session persistence failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("failed login session persistence emitted an authentication cookie")
    }
    var sessions int
    if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE email=$1", email).Scan(&sessions); err != nil {
        t.Fatal(err)
    }
    if sessions != 0 {
        t.Fatalf("failed login session persistence left %d durable sessions, want 0", sessions)
    }
}


func TestLogoutSessionLookupStoreOutageReturns503WithoutClearingCookies(t *testing.T) {
    pool, err := pgxpool.New(context.Background(), "postgres://test:test@127.0.0.1:1/zillbill?sslmode=disable&connect_timeout=1")
    if err != nil {
        t.Fatal(err)
    }
    pool.Close()
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = &Store{pg:pool}
    auth.sessions["logout-outage-cache"] = &session{
        Email:"synthetic@example.test",
        ExpiresAt:time.Now().Add(time.Hour),
        Durable:true,
    }
    req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
    req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:"logout-outage-cookie"})
    rec := httptest.NewRecorder()
    auth.handleLogout(rec, req)
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("logout lookup outage HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("logout lookup outage emitted cookie invalidation headers")
    }
    if auth.sessions["logout-outage-cache"] == nil {
        t.Fatal("logout lookup outage mutated in-memory session cache")
    }
}


func TestJSONRevokedDurableSessionCannotAuthenticateFromStaleCache(t *testing.T) {
    s, err := NewStore("")
    if err != nil {
        t.Fatal(err)
    }
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    cookieID := "json-stale-revoked-" + newID()
    sess := &session{Email:"stale-cache@example.test", SessionID:"stale-cache-session", ExpiresAt:time.Now().Add(time.Hour), Durable:true}
    if err := auth.persistSession(cookieID, sess); err != nil {
        t.Fatal(err)
    }
    auth.mu.Lock()
    auth.sessions[cookieID] = sess
    auth.mu.Unlock()
    if err := auth.deleteStoredSession(cookieID); err != nil {
        t.Fatal(err)
    }
    req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
    req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    rec := httptest.NewRecorder()
    auth.handleMe(rec, req)
    if rec.Code != http.StatusUnauthorized {
        t.Fatalf("revoked JSON cached session auth/me=%d body=%s, want 401", rec.Code, rec.Body.String())
    }
    auth.mu.Lock()
    _, cached := auth.sessions[cookieID]
    auth.mu.Unlock()
    if cached {
        t.Fatal("revoked JSON durable session remained in the in-memory authentication cache")
    }
}

func TestPostgresRevokedDurableSessionCannotAuthenticateFromStaleCache(t *testing.T) {
    s, _ := billingTestStores(t)
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    cookieID := "pg-stale-revoked-" + newID()
    sess := &session{Email:"stale-cache-pg@example.test", SessionID:"stale-cache-session", ExpiresAt:time.Now().Add(time.Hour), Durable:true}
    if err := auth.persistSession(cookieID, sess); err != nil {
        t.Fatal(err)
    }
    auth.mu.Lock()
    auth.sessions[cookieID] = sess
    auth.mu.Unlock()
    if err := auth.deleteStoredSession(cookieID); err != nil {
        t.Fatal(err)
    }
    req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
    req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    rec := httptest.NewRecorder()
    auth.handleMe(rec, req)
    if rec.Code != http.StatusUnauthorized {
        t.Fatalf("revoked PostgreSQL cached session auth/me=%d body=%s, want 401", rec.Code, rec.Body.String())
    }
    auth.mu.Lock()
    _, cached := auth.sessions[cookieID]
    auth.mu.Unlock()
    if cached {
        t.Fatal("revoked PostgreSQL durable session remained in the in-memory authentication cache")
    }
}


func TestDurableSessionStoreOutageDoesNotEvictCachedSession(t *testing.T) {
    pool, err := pgxpool.New(context.Background(), "postgres://test:test@127.0.0.1:1/zillbill?sslmode=disable&connect_timeout=1")
    if err != nil {
        t.Fatal(err)
    }
    pool.Close()
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = &Store{pg:pool}
    cookieID := "cached-durable-outage-" + newID()
    cached := &session{
        Email:"cached-outage@example.test",
        SessionID:"cached-device",
        ExpiresAt:time.Now().Add(time.Hour),
        Durable:true,
    }
    auth.sessions[cookieID] = cached
    req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
    req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    rec := httptest.NewRecorder()
    auth.handleMe(rec, req)
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("durable session store outage auth/me=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("durable session store outage emitted cookie invalidation")
    }
    if auth.sessions[cookieID] != cached {
        t.Fatal("temporary durable-store outage evicted cached session")
    }
}


func TestJSONCurrentSessionRevocationCannotReuseCachedCookie(t *testing.T) {
    s, err := NewStore("")
    if err != nil { t.Fatal(err) }
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    h := handlerWithAuth(s, OIDCConfig{}, auth)
    cookieID := "json-current-revoke-cache-" + newID()
    sess := &session{Email:"json-current-revoke@example.test", SessionID:"json-current-revoke-device", ExpiresAt:time.Now().Add(time.Hour), Durable:true}
    if err := auth.persistSession(cookieID, sess); err != nil { t.Fatal(err) }
    auth.mu.Lock()
    auth.sessions[cookieID] = sess
    auth.mu.Unlock()
    revoke := httptest.NewRequest(http.MethodDelete, "/api/v1/customer/sessions/"+sess.SessionID, nil)
    revoke.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    revoked := httptest.NewRecorder()
    h.ServeHTTP(revoked, revoke)
    if revoked.Code != http.StatusOK { t.Fatalf("JSON current revoke HTTP=%d body=%s", revoked.Code, revoked.Body.String()) }
    verify := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
    verify.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    verified := httptest.NewRecorder()
    h.ServeHTTP(verified, verify)
    if verified.Code != http.StatusUnauthorized { t.Fatalf("revoked JSON cookie reused: auth/me HTTP=%d body=%s, want 401", verified.Code, verified.Body.String()) }
    auth.mu.Lock()
    _, cached := auth.sessions[cookieID]
    auth.mu.Unlock()
    if cached { t.Fatal("revoked JSON current session remained cached after subsequent authorization check") }
}

func TestPostgresCurrentSessionRevocationCannotReuseCachedCookie(t *testing.T) {
    s, _ := billingTestStores(t)
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    h := handlerWithAuth(s, OIDCConfig{}, auth)
    cookieID := "pg-current-revoke-cache-" + newID()
    sess := &session{Email:"pg-current-revoke@example.test", SessionID:"pg-current-revoke-device", ExpiresAt:time.Now().Add(time.Hour), Durable:true}
    if err := auth.persistSession(cookieID, sess); err != nil { t.Fatal(err) }
    auth.mu.Lock()
    auth.sessions[cookieID] = sess
    auth.mu.Unlock()
    revoke := httptest.NewRequest(http.MethodDelete, "/api/v1/customer/sessions/"+sess.SessionID, nil)
    revoke.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    revoked := httptest.NewRecorder()
    h.ServeHTTP(revoked, revoke)
    if revoked.Code != http.StatusOK { t.Fatalf("PostgreSQL current revoke HTTP=%d body=%s", revoked.Code, revoked.Body.String()) }
    verify := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
    verify.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    verified := httptest.NewRecorder()
    h.ServeHTTP(verified, verify)
    if verified.Code != http.StatusUnauthorized { t.Fatalf("revoked PostgreSQL cookie reused: auth/me HTTP=%d body=%s, want 401", verified.Code, verified.Body.String()) }
    auth.mu.Lock()
    _, cached := auth.sessions[cookieID]
    auth.mu.Unlock()
    if cached { t.Fatal("revoked PostgreSQL current session remained cached after subsequent authorization check") }
}


func TestJSONExpiredDurableSessionCannotAuthenticateFromStaleCache(t *testing.T) {
    s, err := NewStore("")
    if err != nil { t.Fatal(err) }
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    cookieID := "json-expired-cache-" + newID()
    expired := &session{Email:"expired-cache@example.test", SessionID:"expired-device", ExpiresAt:time.Now().Add(-time.Minute), Durable:true}
    if err := auth.persistSession(cookieID, expired); err != nil { t.Fatal(err) }
    auth.mu.Lock()
    auth.sessions[cookieID] = expired
    auth.mu.Unlock()
    req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
    req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    rec := httptest.NewRecorder()
    auth.handleMe(rec, req)
    if rec.Code != http.StatusUnauthorized { t.Fatalf("expired JSON cached session HTTP=%d body=%s, want 401", rec.Code, rec.Body.String()) }
    if _, exists := s.Sessions[sessionIDHash(cookieID)]; exists { t.Fatal("expired JSON durable session was not cleaned up") }
    auth.mu.Lock()
    _, cached := auth.sessions[cookieID]
    auth.mu.Unlock()
    if cached { t.Fatal("expired JSON session remained in the in-memory cache") }
}

func TestPostgresExpiredDurableSessionCannotAuthenticateFromStaleCache(t *testing.T) {
    s, _ := billingTestStores(t)
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    cookieID := "pg-expired-cache-" + newID()
    expired := &session{Email:"expired-cache-pg@example.test", SessionID:"expired-device", ExpiresAt:time.Now().Add(-time.Minute), Durable:true}
    if err := auth.persistSession(cookieID, expired); err != nil { t.Fatal(err) }
    auth.mu.Lock()
    auth.sessions[cookieID] = expired
    auth.mu.Unlock()
    req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
    req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    rec := httptest.NewRecorder()
    auth.handleMe(rec, req)
    if rec.Code != http.StatusUnauthorized { t.Fatalf("expired PostgreSQL cached session HTTP=%d body=%s, want 401", rec.Code, rec.Body.String()) }
    var count int
    if err := s.pg.QueryRow(context.Background(), "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", sessionIDHash(cookieID)).Scan(&count); err != nil { t.Fatal(err) }
    if count != 0 { t.Fatalf("expired PostgreSQL session cleanup left %d rows, want 0", count) }
    auth.mu.Lock()
    _, cached := auth.sessions[cookieID]
    auth.mu.Unlock()
    if cached { t.Fatal("expired PostgreSQL session remained in the in-memory cache") }
}


func TestJSONConcurrentMultiAccountLogoutUsesStableSerialization(t *testing.T) {
    s, err := NewStore("")
    if err != nil { t.Fatal(err) }
    auth := &authService{store:s}
    firstID := "json-multi-account-logout-a-" + newID()
    secondID := "json-multi-account-logout-b-" + newID()
    if err := auth.persistSession(firstID, &session{Email:"z-last-json@example.test", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
    if err := auth.persistSession(secondID, &session{Email:"a-first-json@example.test", ExpiresAt:time.Now().Add(time.Hour)}); err != nil { t.Fatal(err) }
    start := make(chan struct{})
    results := make(chan error, 2)
    var wg sync.WaitGroup
    for _, ids := range [][]string{{firstID, secondID}, {secondID, firstID}} {
        ids := ids
        wg.Add(1)
        go func() {
            defer wg.Done()
            <-start
            results <- s.deleteStoredSessions(ids)
        }()
    }
    close(start)
    done := make(chan struct{})
    go func() { wg.Wait(); close(done) }()
    select {
    case <-done:
    case <-time.After(5 * time.Second):
        t.Fatal("concurrent JSON multi-account logout did not complete")
    }
    close(results)
    for err := range results {
        if err != nil { t.Fatalf("concurrent JSON multi-account logout: %v", err) }
    }
    if len(s.Sessions) != 0 {
        t.Fatalf("concurrent JSON multi-account logout left %d durable sessions, want 0", len(s.Sessions))
    }
}


func TestLogoutSuccessEvictsAllDuplicateCookieCacheEntries(t *testing.T) {
    s, err := NewStore("")
    if err != nil { t.Fatal(err) }
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    ids := []string{"logout-cache-host-" + newID(), "logout-cache-domain-" + newID()}
    for _, id := range ids {
        sess := &session{Email:"logout-cache@example.test", SessionID:newID(), ExpiresAt:time.Now().Add(time.Hour), Durable:true}
        if err := auth.persistSession(id, sess); err != nil { t.Fatal(err) }
        auth.mu.Lock()
        auth.sessions[id] = sess
        auth.mu.Unlock()
    }
    req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
    for _, id := range ids { req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:id}) }
    rec := httptest.NewRecorder()
    auth.handleLogout(rec, req)
    if rec.Code != http.StatusOK { t.Fatalf("logout HTTP=%d body=%s, want 200", rec.Code, rec.Body.String()) }
    if len(s.Sessions) != 0 { t.Fatalf("successful logout left %d durable sessions", len(s.Sessions)) }
    auth.mu.Lock()
    for _, id := range ids {
        if _, exists := auth.sessions[id]; exists { auth.mu.Unlock(); t.Fatalf("successful logout retained cache entry for cookie %q", id) }
    }
    auth.mu.Unlock()
    cleared := 0
    for _, cookie := range rec.Result().Cookies() {
        if cookie.Name == sessionCookieName && cookie.MaxAge < 0 { cleared++ }
    }
    if cleared != 2 { t.Fatalf("successful logout cleared %d cookies, want 2", cleared) }
}


func TestPostgresLogoutSuccessEvictsAllDuplicateCookieCacheEntries(t *testing.T) {
    s, _ := billingTestStores(t)
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    ids := []string{"pg-logout-cache-host-" + newID(), "pg-logout-cache-domain-" + newID()}
    for _, id := range ids {
        sess := &session{Email:"pg-logout-cache@example.test", SessionID:newID(), ExpiresAt:time.Now().Add(time.Hour), Durable:true}
        if err := auth.persistSession(id, sess); err != nil { t.Fatal(err) }
        auth.mu.Lock()
        auth.sessions[id] = sess
        auth.mu.Unlock()
    }
    req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
    for _, id := range ids { req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:id}) }
    rec := httptest.NewRecorder()
    auth.handleLogout(rec, req)
    if rec.Code != http.StatusOK { t.Fatalf("PostgreSQL logout HTTP=%d body=%s, want 200", rec.Code, rec.Body.String()) }
    var remaining int
    if err := s.pg.QueryRow(context.Background(), "SELECT count(*) FROM auth_sessions WHERE id_hash = ANY($1::text[])", []string{sessionIDHash(ids[0]), sessionIDHash(ids[1])}).Scan(&remaining); err != nil {
        t.Fatal(err)
    }
    if remaining != 0 { t.Fatalf("successful PostgreSQL logout left %d durable sessions", remaining) }
    auth.mu.Lock()
    for _, id := range ids {
        if _, exists := auth.sessions[id]; exists { auth.mu.Unlock(); t.Fatalf("successful PostgreSQL logout retained cache entry for cookie %q", id) }
    }
    auth.mu.Unlock()
    cleared := 0
    for _, cookie := range rec.Result().Cookies() {
        if cookie.Name == sessionCookieName && cookie.MaxAge < 0 { cleared++ }
    }
    if cleared != 2 { t.Fatalf("successful PostgreSQL logout cleared %d cookies, want 2", cleared) }
}


func TestJSONHTTPCurrentSessionRevocationFailurePreservesCookieAndCache(t *testing.T) {
    s, err := NewStore("")
    if err != nil { t.Fatal(err) }
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    h := handlerWithAuth(s, OIDCConfig{}, auth)
    cookieID := "json-http-current-revoke-failure-" + newID()
    sess := &session{Email:"json-revoke-failure@example.test", SessionID:"json-revoke-failure-device", ExpiresAt:time.Now().Add(time.Hour), Durable:true}
    if err := auth.persistSession(cookieID, sess); err != nil { t.Fatal(err) }
    auth.mu.Lock()
    auth.sessions[cookieID] = sess
    auth.mu.Unlock()
    s.path = filepath.Join(t.TempDir(), "blocked-state")
    if err := os.Mkdir(s.path, 0700); err != nil { t.Fatal(err) }
    req := httptest.NewRequest(http.MethodDelete, "/api/v1/customer/sessions/"+sess.SessionID, nil)
    req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    if rec.Code != http.StatusServiceUnavailable { t.Fatalf("JSON current revoke failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String()) }
    if len(rec.Result().Cookies()) != 0 { t.Fatal("failed JSON current revocation emitted cookie invalidation") }
    if s.Sessions[sessionIDHash(cookieID)] == nil { t.Fatal("failed JSON current revocation removed durable session") }
    auth.mu.Lock()
    cached := auth.sessions[cookieID]
    auth.mu.Unlock()
    if cached != sess { t.Fatal("failed JSON current revocation evicted or replaced cached session") }
}


func TestPostgresHTTPCurrentSessionRevocationFailurePreservesCookieAndCache(t *testing.T) {
    s, _ := billingTestStores(t)
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    h := handlerWithAuth(s, OIDCConfig{}, auth)
    cookieID := "pg-http-current-revoke-failure-" + newID()
    sess := &session{Email:"pg-revoke-failure@example.test", SessionID:"pg-revoke-failure-device-" + newID(), ExpiresAt:time.Now().Add(time.Hour), Durable:true}
    if err := auth.persistSession(cookieID, sess); err != nil { t.Fatal(err) }
    auth.mu.Lock()
    auth.sessions[cookieID] = sess
    auth.mu.Unlock()
    targetHash := sessionIDHash(cookieID)
    triggerName := "zillbill_current_revoke_fail_" + newID()
    functionName := triggerName + "_fn"
    if _, err := s.pg.Exec(context.Background(), "CREATE FUNCTION " + functionName + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '" + targetHash + "' THEN RAISE EXCEPTION 'synthetic current session revoke failure'; END IF; RETURN OLD; END $$"); err != nil {
        t.Fatal(err)
    }
    if _, err := s.pg.Exec(context.Background(), "CREATE TRIGGER " + triggerName + " BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION " + functionName + "()"); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() {
        _, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS " + triggerName + " ON auth_sessions")
        _, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS " + functionName + "()")
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", targetHash)
    })
    req := httptest.NewRequest(http.MethodDelete, "/api/v1/customer/sessions/" + sess.SessionID, nil)
    req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("PostgreSQL current revoke failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("failed PostgreSQL current revocation emitted cookie invalidation")
    }
    var count int
    if err := s.pg.QueryRow(context.Background(), "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", targetHash).Scan(&count); err != nil {
        t.Fatal(err)
    }
    if count != 1 {
        t.Fatalf("failed PostgreSQL current revocation left %d durable rows, want 1", count)
    }
    auth.mu.Lock()
    cached := auth.sessions[cookieID]
    auth.mu.Unlock()
    if cached != sess {
        t.Fatal("failed PostgreSQL current revocation evicted or replaced cached session")
    }
}


func TestPostgresLogoutDeleteFailurePreservesAllCachedSessions(t *testing.T) {
    s, _ := billingTestStores(t)
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    ids := []string{"pg-logout-cache-first-" + newID(), "pg-logout-cache-second-" + newID()}
    hashes := []string{sessionIDHash(ids[0]), sessionIDHash(ids[1])}
    for i, id := range ids {
        sess := &session{
            Email:"logout-cache-atomic@example.test",
            SessionID:"logout-cache-device-" + newID(),
            ExpiresAt:time.Now().Add(time.Hour),
            Durable:true,
        }
        if err := auth.persistSession(id, sess); err != nil { t.Fatal(err) }
        auth.mu.Lock()
        auth.sessions[id] = sess
        auth.mu.Unlock()
        _ = i
    }
    triggerName := "zillbill_logout_cache_fail_" + newID()
    functionName := triggerName + "_fn"
    if _, err := s.pg.Exec(context.Background(), "CREATE FUNCTION " + functionName + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '" + hashes[1] + "' THEN RAISE EXCEPTION 'synthetic logout cache deletion failure'; END IF; RETURN OLD; END $$"); err != nil {
        t.Fatal(err)
    }
    if _, err := s.pg.Exec(context.Background(), "CREATE TRIGGER " + triggerName + " BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION " + functionName + "()"); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() {
        _, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS " + triggerName + " ON auth_sessions")
        _, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS " + functionName + "()")
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash = ANY($1::text[])", hashes)
    })
    req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
    for _, id := range ids { req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:id}) }
    rec := httptest.NewRecorder()
    auth.handleLogout(rec, req)
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("PostgreSQL logout delete failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("failed PostgreSQL logout emitted cookie invalidation headers")
    }
    for i, hash := range hashes {
        var count int
        if err := s.pg.QueryRow(context.Background(), "SELECT count(*) FROM auth_sessions WHERE id_hash=$1", hash).Scan(&count); err != nil { t.Fatal(err) }
        if count != 1 { t.Fatalf("failed logout deleted durable session %d: count=%d, want 1", i, count) }
        auth.mu.Lock()
        _, cached := auth.sessions[ids[i]]
        auth.mu.Unlock()
        if !cached { t.Fatalf("failed logout evicted cached session %d", i) }
    }
}


func TestJSONLogoutCorruptSessionLookupReturns503WithoutClearingCookies(t *testing.T) {
    s, err := NewStore("")
    if err != nil { t.Fatal(err) }
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    cookieID := "json-logout-corrupt-" + newID()
    key := sessionIDHash(cookieID)
    // A nil durable record represents a corrupt persisted snapshot. Keep a
    // compatibility-cache copy to prove the handler does not trust it when
    // durable lookup reports corruption.
    s.Sessions[key] = nil
    cached := &session{
        Email:"corrupt-logout@example.test",
        SessionID:"corrupt-logout-device",
        ExpiresAt:time.Now().Add(time.Hour),
        Durable:true,
    }
    auth.sessions[cookieID] = cached
    req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
    req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    rec := httptest.NewRecorder()
    auth.handleLogout(rec, req)
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("corrupt JSON logout lookup HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("corrupt JSON logout lookup emitted cookie invalidation")
    }
    if _, exists := s.Sessions[key]; !exists {
        t.Fatal("corrupt durable JSON record was removed after failed logout")
    }
    if auth.sessions[cookieID] != cached {
        t.Fatal("failed corrupt-record logout evicted cached session")
    }
}


func TestPostgresDurableSessionTouchFailureDoesNotAuthenticateStaleSnapshot(t *testing.T) {
    s, _ := billingTestStores(t)
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    cookieID := "pg-touch-failure-" + newID()
    lastSeen := time.Now().UTC().Add(-sessionLastSeenInterval - time.Minute).Truncate(time.Microsecond)
    if err := auth.persistSession(cookieID, &session{
        Email:"pg-touch-failure@example.test",
        SessionID:"pg-touch-device",
        ExpiresAt:time.Now().Add(time.Hour),
        CreatedAt:lastSeen,
        LastSeenAt:lastSeen,
    }); err != nil { t.Fatal(err) }
    targetHash := sessionIDHash(cookieID)
    triggerName := "zillbill_touch_fail_" + newID()
    functionName := triggerName + "_fn"
    if _, err := s.pg.Exec(context.Background(), "CREATE FUNCTION " + functionName + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '" + targetHash + "' THEN RAISE EXCEPTION 'synthetic last-seen persistence failure'; END IF; RETURN NEW; END $$"); err != nil {
        t.Fatal(err)
    }
    if _, err := s.pg.Exec(context.Background(), "CREATE TRIGGER " + triggerName + " BEFORE UPDATE OF last_seen_at ON auth_sessions FOR EACH ROW EXECUTE FUNCTION " + functionName + "()"); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() {
        _, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS " + triggerName + " ON auth_sessions")
        _, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS " + functionName + "()")
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", targetHash)
    })
    if loaded, err := auth.loadStoredSessionResult(cookieID); loaded != nil || !errors.Is(err, errAuthStoreUnavailable) {
        t.Fatalf("PostgreSQL lookup with failed last-seen persistence=(%v,%v), want storage unavailable", loaded, err)
    }
    var storedLastSeen time.Time
    if err := s.pg.QueryRow(context.Background(), "SELECT last_seen_at FROM auth_sessions WHERE id_hash=$1", targetHash).Scan(&storedLastSeen); err != nil {
        t.Fatal(err)
    }
    if !storedLastSeen.Equal(lastSeen) {
        t.Fatalf("failed last-seen update changed timestamp to %s, want %s", storedLastSeen, lastSeen)
    }
}


func TestPostgresHTTPRegistrationSessionPersistenceFailureReturns503WithoutCookie(t *testing.T) {
    s, other := billingTestStores(t)
    ctx := context.Background()
    email := "register-session-failure-" + newID() + "@example.test"
    triggerName := "zillbill_register_session_insert_fail_" + newID()
    functionName := triggerName + "_fn"
    if _, err := s.pg.Exec(ctx, "CREATE FUNCTION " + functionName + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic registration session persistence failure'; END $$"); err != nil {
        t.Fatal(err)
    }
    if _, err := s.pg.Exec(ctx, "CREATE TRIGGER " + triggerName + " BEFORE INSERT ON auth_sessions FOR EACH ROW EXECUTE FUNCTION " + functionName + "()"); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() {
        _, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS " + triggerName + " ON auth_sessions")
        _, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS " + functionName + "()")
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE email=$1", email)
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE email=$1", email)
    })
    h := HandlerWithConfig(other, OIDCConfig{AuthMode:"own", LoginRateLimit:-1, SignupRateLimit:-1})
    body := "{\"name\":\"Synthetic Owner\",\"email\":\"" + email + "\",\"phone\":\"111\",\"password\":\"CorrectPass123\"}"
    rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/register", body, "")
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("registration session persistence failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("failed registration session persistence emitted an authentication cookie")
    }
    var users, sessions int
    if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_users WHERE lower(btrim(email))=$1", email).Scan(&users); err != nil {
        t.Fatal(err)
    }
    if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE lower(btrim(email))=$1", email).Scan(&sessions); err != nil {
        t.Fatal(err)
    }
    if users != 1 {
        t.Fatalf("registration failure left %d user records, want created account preserved for subsequent login", users)
    }
    if sessions != 0 {
        t.Fatalf("registration failure left %d durable sessions, want 0", sessions)
    }
}


func TestPostgresHTTPLoginAttemptPersistenceFailureReturns503WithoutCookie(t *testing.T) {
    s, other := billingTestStores(t)
    ctx := context.Background()
    fixture := seedBillingFixture(t, s, "login-attempt-write-failure", time.Now().UTC())
    email := fixture.slug + "@example.test"
    if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())", newID(), email, regressionLegacyPasswordHash("CorrectPass123")); err != nil {
        t.Fatal(err)
    }
    triggerName := "zillbill_login_attempt_update_fail_" + newID()
    functionName := triggerName + "_fn"
    if _, err := s.pg.Exec(ctx, "CREATE FUNCTION " + functionName + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic failed-login counter persistence failure'; END $$"); err != nil {
        t.Fatal(err)
    }
    if _, err := s.pg.Exec(ctx, "CREATE TRIGGER " + triggerName + " BEFORE UPDATE OF failed_attempts ON auth_users FOR EACH ROW EXECUTE FUNCTION " + functionName + "()"); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() {
        _, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS " + triggerName + " ON auth_users")
        _, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS " + functionName + "()")
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE email=$1", email)
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE email=$1", email)
    })
    h := HandlerWithConfig(other, OIDCConfig{AuthMode:"own", LoginRateLimit:-1, SignupRateLimit:-1})
    rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/login", "{\"email\":\"" + email + "\",\"password\":\"WrongPass123\"}", "")
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("login failed-attempt persistence failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("failed login-attempt persistence emitted authentication cookie")
    }
    var failedAttempts int
    if err := s.pg.QueryRow(ctx, "SELECT failed_attempts FROM auth_users WHERE email=$1", email).Scan(&failedAttempts); err != nil {
        t.Fatal(err)
    }
    if failedAttempts != 0 {
        t.Fatalf("failed login-attempt write changed counter to %d, want rollback to 0", failedAttempts)
    }
}


func TestJSONHTTPLoginAttemptPersistenceFailureReturns503WithoutCookie(t *testing.T) {
    s := newJSONSaveFailureStore(t)
    user := &AuthUser{
        ID:"json-http-login-failure-" + newID(),
        Email:"json-http-login-failure@example.test",
        Name:"Synthetic Owner",
        PasswordHash:regressionLegacyPasswordHash("CorrectPass123"),
    }
    s.AuthUsers[user.ID] = user
    h := HandlerWithConfig(s, OIDCConfig{AuthMode:"own", LoginRateLimit:-1, SignupRateLimit:-1})
    rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/login",
        "{\"email\":\"" + user.Email + "\",\"password\":\"WrongPass123\"}", "")
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("JSON login failed-attempt persistence HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("JSON failed-attempt persistence emitted authentication cookie")
    }
    if user.FailedAttempts != 0 || user.LockedUntil != nil {
        t.Fatalf("JSON failed-attempt persistence changed in-memory state: attempts=%d lock=%v", user.FailedAttempts, user.LockedUntil)
    }
}


func TestJSONHTTPAuthMeLastSeenPersistenceFailureReturns503WithoutCookieClear(t *testing.T) {
    s := newJSONSaveFailureStore(t)
    now := time.Now().UTC()
    auth := newAuthService(OIDCConfig{Now:func() time.Time { return now }}, nil)
    h := handlerWithAuth(s, OIDCConfig{}, auth)
    cookieID := "json-http-touch-failure-" + newID()
    lastSeen := now.Add(-sessionLastSeenInterval - time.Minute)
    key := sessionIDHash(cookieID)
    original := &StoredSession{
        Email:"json-http-touch@example.test",
        SessionID:"json-http-touch-device",
        ExpiresAt:now.Add(time.Hour),
        CreatedAt:lastSeen,
        LastSeenAt:lastSeen,
    }
    s.Sessions[key] = original
    req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
    req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("JSON auth/me touch persistence failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("failed JSON last-seen persistence emitted cookie invalidation")
    }
    stored := s.Sessions[key]
    if stored != original || !stored.LastSeenAt.Equal(lastSeen) {
        t.Fatal("failed JSON last-seen persistence changed the durable session snapshot")
    }
}


func TestSetPasswordSessionLookupOutageReturns503WithoutCookieInvalidation(t *testing.T) {
    pool, err := pgxpool.New(context.Background(), "postgres://test:test@127.0.0.1:1/zillbill?sslmode=disable&connect_timeout=1")
    if err != nil { t.Fatal(err) }
    pool.Close()
    s, err := NewStore("")
    if err != nil { t.Fatal(err) }
    auth := newAuthService(OIDCConfig{AuthMode:"own"}, nil)
    h := handlerWithAuth(s, OIDCConfig{AuthMode:"own"}, auth)
    auth.store = &Store{pg:pool}
    req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/set-password", strings.NewReader("{\"password\":\"NewStrongPass123\"}"))
    req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:"set-password-storage-outage"})
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("set-password session lookup outage HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("set-password session lookup outage emitted cookie invalidation")
    }
}


func TestJSONHTTPRegistrationPersistenceFailureReturns503WithoutCookie(t *testing.T) {
    s := newJSONSaveFailureStore(t)
    email := "json-register-persist-failure-" + newID() + "@example.test"
    h := HandlerWithConfig(s, OIDCConfig{AuthMode:"own", LoginRateLimit:-1, SignupRateLimit:-1})
    body := "{\"name\":\"Synthetic Owner\",\"email\":\"" + email + "\",\"phone\":\"111\",\"password\":\"CorrectPass123\"}"
    rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/register", body, "")
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("JSON registration persistence failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("failed JSON registration persistence emitted authentication cookie")
    }
    if len(s.AuthUsers) != 0 {
        t.Fatalf("failed JSON registration left %d in-memory auth users, want rollback", len(s.AuthUsers))
    }
    if len(s.Sessions) != 0 {
        t.Fatalf("failed JSON registration left %d durable sessions, want 0", len(s.Sessions))
    }
}


func TestAuthTokenConfirmationStorageOutageReturns503WithoutCookieMutation(t *testing.T) {
    cases := []struct{name, purpose, path, password string}{
        {"password reset", "reset", "/api/v1/auth/reset/confirm", "NewStrongPass123"},
        {"email verification", "verify", "/api/v1/auth/verify/confirm", ""},
    }
    for _, tc := range cases {
        t.Run(tc.name, func(t *testing.T) {
            s, _ := billingTestStores(t)
            ctx := context.Background()
            email := "token-outage-" + newID() + "@example.test"
            passwordHash := regressionLegacyPasswordHash("OldStrongPass123")
            if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at,email_verified) VALUES($1,$2,'Owner','111',$3,now(),FALSE)", newID(), email, passwordHash); err != nil {
                t.Fatal(err)
            }
            token, err := s.issueAuthToken(email, tc.purpose, time.Now().UTC())
            if err != nil {
                t.Fatalf("issue valid %s token: %v", tc.purpose, err)
            }
            h := HandlerWithConfig(s, OIDCConfig{AuthMode:"own", LoginRateLimit:-1, SignupRateLimit:-1})
            s.pg.Close()
            body := `{"token":"` + token + `"`
            if tc.password != "" {
                body += `,"password":"` + tc.password + `"`
            }
            body += `}`
            rec := ownAuthCall(t, h, http.MethodPost, tc.path, body, "")
            if rec.Code != http.StatusServiceUnavailable {
                t.Fatalf("%s storage outage HTTP=%d body=%s, want 503", tc.name, rec.Code, rec.Body.String())
            }
            if len(rec.Result().Cookies()) != 0 {
                t.Fatalf("%s storage outage mutated authentication cookies", tc.name)
            }
        })
    }
}


func TestJSONEmailVerificationConsumeFailureRestoresTokenAndIdentity(t *testing.T) {
    s, path := newPersistedJSONSnapshotStore(t)
    now := time.Now().UTC()
    email := "verify-consume-rollback@example.test"
    user := &AuthUser{
        ID:"verify-consume-rollback",
        Email:email,
        Name:"Owner",
        PasswordHash:regressionLegacyPasswordHash("OldStr0ngPass123"),
        EmailVerified:false,
    }
    s.AuthUsers[user.ID] = user
    if err := s.save(); err != nil { t.Fatal(err) }
    token, err := s.issueAuthToken(email, "verify", now)
    if err != nil { t.Fatal(err) }
    before, err := os.ReadFile(path)
    if err != nil { t.Fatal(err) }
    breakJSONSaveWithoutChangingExistingSnapshot(s, path)
    if _, err := s.consumeAuthToken(context.Background(), token, "verify", "", now); !errors.Is(err, errAuthStoreUnavailable) {
        t.Fatalf("verification consume save failure=%v, want errAuthStoreUnavailable", err)
    }
    after, err := os.ReadFile(path)
    if err != nil { t.Fatal(err) }
    if !bytes.Equal(before, after) {
        t.Fatal("failed verification consume changed persisted JSON snapshot")
    }
    if user.EmailVerified {
        t.Fatal("failed verification consume left identity marked verified")
    }
    if s.AuthTokens["verify:"+email] == nil {
        t.Fatal("failed verification consume removed the retryable verification token")
    }
}


func TestPostgresEmailVerificationConsumeFailureRollsBackTokenAndIdentity(t *testing.T) {
    s, _ := billingTestStores(t)
    ctx := context.Background()
    fixture := seedBillingFixture(t, s, "verify-consume-rollback", time.Now().UTC())
    email := fixture.slug + "@example.test"
    if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at,email_verified) VALUES($1,$2,'Owner','111',$3,now(),FALSE)", newID(), email, regressionLegacyPasswordHash("OldStrongPass123")); err != nil {
        t.Fatal(err)
    }
    token, err := s.issueAuthToken(email, "verify", time.Now().UTC())
    if err != nil { t.Fatal(err) }
    triggerName := "zillbill_verify_consume_fail_" + newID()
    functionName := triggerName + "_fn"
    if _, err := s.pg.Exec(ctx, "CREATE FUNCTION " + functionName + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic verification consume failure'; END $$"); err != nil {
        t.Fatal(err)
    }
    if _, err := s.pg.Exec(ctx, "CREATE TRIGGER " + triggerName + " BEFORE UPDATE OF email_verified ON auth_users FOR EACH ROW EXECUTE FUNCTION " + functionName + "()"); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() {
        _, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS " + triggerName + " ON auth_users")
        _, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS " + functionName + "()")
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_tokens WHERE email=$1", email)
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE email=$1", email)
    })
    if _, err := s.consumeAuthToken(ctx, token, "verify", "", time.Now().UTC()); !errors.Is(err, errAuthStoreUnavailable) {
        t.Fatalf("PostgreSQL verification consume failure=%v, want storage unavailable", err)
    }
    var verified bool
    var tokens int
    if err := s.pg.QueryRow(ctx, "SELECT email_verified FROM auth_users WHERE email=$1", email).Scan(&verified); err != nil { t.Fatal(err) }
    if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_tokens WHERE email=$1 AND purpose='verify'", email).Scan(&tokens); err != nil { t.Fatal(err) }
    if verified || tokens != 1 {
        t.Fatalf("verification consume partially committed: verified=%v tokens=%d, want false/1", verified, tokens)
    }
}


func TestJSONConcurrentResetTokenConsumptionHasSingleWinner(t *testing.T) {
    s, err := NewStore("")
    if err != nil { t.Fatal(err) }
    now := time.Now().UTC()
    email := "json-reset-race-" + newID() + "@example.test"
    user := &AuthUser{
        ID:"json-reset-race-user-" + newID(),
        Email:email,
        Name:"Owner",
        PasswordHash:regressionLegacyPasswordHash("OldStrongPass123"),
    }
    s.AuthUsers[user.ID] = user
    if err := s.save(); err != nil { t.Fatal(err) }
    token, err := s.issueAuthToken(email, "reset", now)
    if err != nil { t.Fatal(err) }
    start := make(chan struct{})
    results := make(chan error, 2)
    for i:=0;i<2;i++ {
        go func() {
            <-start
            _, err := s.consumeAuthToken(context.Background(), token, "reset", "NewStrongPass123", now)
            results <- err
        }()
    }
    close(start)
    first, second := <-results, <-results
    successes, invalid := 0, 0
    for _, err := range []error{first, second} {
        if err == nil { successes++ } else if errors.Is(err, errInvalidAuthToken) { invalid++ } else { t.Fatalf("unexpected reset token consume error: %v", err) }
    }
    if successes != 1 || invalid != 1 {
        t.Fatalf("concurrent JSON reset-token results successes=%d invalid=%d, want 1/1", successes, invalid)
    }
    if _, exists := s.AuthTokens["reset:"+email]; exists {
        t.Fatal("successful JSON reset token consumption did not remove one-time token")
    }
}

func TestPostgresConcurrentResetTokenConsumptionHasSingleWinner(t *testing.T) {
    s, _ := billingTestStores(t)
    ctx := context.Background()
    fixture := seedBillingFixture(t, s, "pg-reset-token-race", time.Now().UTC())
    email := fixture.slug + "@example.test"
    if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at) VALUES($1,$2,'Owner','111',$3,now())", newID(), email, regressionLegacyPasswordHash("OldStrongPass123")); err != nil {
        t.Fatal(err)
    }
    now := time.Now().UTC()
    token, err := s.issueAuthToken(email, "reset", now)
    if err != nil { t.Fatal(err) }
    start := make(chan struct{})
    results := make(chan error, 2)
    for i:=0;i<2;i++ {
        go func() {
            <-start
            _, err := s.consumeAuthToken(ctx, token, "reset", "NewStrongPass123", now)
            results <- err
        }()
    }
    close(start)
    first, second := <-results, <-results
    successes, invalid := 0, 0
    for _, err := range []error{first, second} {
        if err == nil { successes++ } else if errors.Is(err, errInvalidAuthToken) { invalid++ } else { t.Fatalf("unexpected PostgreSQL reset token consume error: %v", err) }
    }
    if successes != 1 || invalid != 1 {
        t.Fatalf("concurrent PostgreSQL reset-token results successes=%d invalid=%d, want 1/1", successes, invalid)
    }
    var tokens, sessions int
    if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_tokens WHERE email=$1 AND purpose='reset'", email).Scan(&tokens); err != nil { t.Fatal(err) }
    if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE email=$1", email).Scan(&sessions); err != nil { t.Fatal(err) }
    if tokens != 0 || sessions != 0 {
        t.Fatalf("successful PostgreSQL reset left tokens=%d sessions=%d, want 0/0", tokens, sessions)
    }
    _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE email=$1", email)
}


func TestJSONConcurrentVerificationTokenConsumptionHasSingleWinner(t *testing.T) {
    s, err := NewStore("")
    if err != nil { t.Fatal(err) }
    now := time.Now().UTC()
    email := "json-verify-race-" + newID() + "@example.test"
    user := &AuthUser{ID:"json-verify-race-user-" + newID(), Email:email, Name:"Owner", PasswordHash:regressionLegacyPasswordHash("OldStrongPass123")}
    s.AuthUsers[user.ID] = user
    if err := s.save(); err != nil { t.Fatal(err) }
    token, err := s.issueAuthToken(email, "verify", now)
    if err != nil { t.Fatal(err) }
    start := make(chan struct{})
    results := make(chan error, 2)
    for i:=0;i<2;i++ {
        go func() {
            <-start
            _, err := s.consumeAuthToken(context.Background(), token, "verify", "", now)
            results <- err
        }()
    }
    close(start)
    first, second := <-results, <-results
    successes, invalid := 0, 0
    for _, err := range []error{first, second} {
        if err == nil { successes++ } else if errors.Is(err, errInvalidAuthToken) { invalid++ } else { t.Fatalf("unexpected JSON verification consume error: %v", err) }
    }
    if successes != 1 || invalid != 1 { t.Fatalf("JSON verification token results successes=%d invalid=%d, want 1/1", successes, invalid) }
    if !user.EmailVerified { t.Fatal("successful JSON verification did not mark identity verified") }
    if _, exists := s.AuthTokens["verify:"+email]; exists { t.Fatal("successful JSON verification did not consume one-time token") }
}

func TestPostgresConcurrentVerificationTokenConsumptionHasSingleWinner(t *testing.T) {
    s, _ := billingTestStores(t)
    ctx := context.Background()
    fixture := seedBillingFixture(t, s, "pg-verify-token-race", time.Now().UTC())
    email := fixture.slug + "@example.test"
    if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at,email_verified) VALUES($1,$2,'Owner','111',$3,now(),FALSE)", newID(), email, regressionLegacyPasswordHash("OldStrongPass123")); err != nil {
        t.Fatal(err)
    }
    now := time.Now().UTC()
    token, err := s.issueAuthToken(email, "verify", now)
    if err != nil { t.Fatal(err) }
    start := make(chan struct{})
    results := make(chan error, 2)
    for i:=0;i<2;i++ {
        go func() {
            <-start
            _, err := s.consumeAuthToken(ctx, token, "verify", "", now)
            results <- err
        }()
    }
    close(start)
    first, second := <-results, <-results
    successes, invalid := 0, 0
    for _, err := range []error{first, second} {
        if err == nil { successes++ } else if errors.Is(err, errInvalidAuthToken) { invalid++ } else { t.Fatalf("unexpected PostgreSQL verification consume error: %v", err) }
    }
    if successes != 1 || invalid != 1 { t.Fatalf("PostgreSQL verification token results successes=%d invalid=%d, want 1/1", successes, invalid) }
    var verified bool
    var tokens int
    if err := s.pg.QueryRow(ctx, "SELECT email_verified FROM auth_users WHERE email=$1", email).Scan(&verified); err != nil { t.Fatal(err) }
    if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_tokens WHERE email=$1 AND purpose='verify'", email).Scan(&tokens); err != nil { t.Fatal(err) }
    if !verified || tokens != 0 { t.Fatalf("PostgreSQL verification state verified=%v tokens=%d, want true/0", verified, tokens) }
    _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE email=$1", email)
}


func TestJSONHTTPAuthTokenConfirmationSaveFailurePreservesSnapshotAndCookies(t *testing.T) {
    cases := []struct{name, purpose, path, password string}{
        {"password reset", "reset", "/api/v1/auth/reset/confirm", "NewStrongPass123"},
        {"email verification", "verify", "/api/v1/auth/verify/confirm", ""},
    }
    for _, tc := range cases {
        t.Run(tc.name, func(t *testing.T) {
            s, path := newPersistedJSONSnapshotStore(t)
            now := time.Now().UTC()
            email := "json-token-http-" + newID() + "@example.test"
            oldHash := regressionLegacyPasswordHash("OldStrongPass123")
            user := &AuthUser{
                ID:"json-token-http-user-" + newID(),
                Email:email,
                Name:"Owner",
                PasswordHash:oldHash,
                FailedAttempts:2,
            }
            s.AuthUsers[user.ID] = user
            sessionKey := "json-token-http-session-" + newID()
            s.Sessions[sessionKey] = &StoredSession{Email:email, Name:"Owner", SessionID:"preserved-session"}
            if err := s.save(); err != nil { t.Fatal(err) }
            token, err := s.issueAuthToken(email, tc.purpose, now)
            if err != nil { t.Fatal(err) }
            before, err := os.ReadFile(path)
            if err != nil { t.Fatal(err) }
            breakJSONSaveWithoutChangingExistingSnapshot(s, path)
            h := HandlerWithConfig(s, OIDCConfig{AuthMode:"own", LoginRateLimit:-1, SignupRateLimit:-1})
            body := `{"token":"` + token + `"}`
            if tc.password != "" {
                body = `{"token":"` + token + `","password":"` + tc.password + `"}`
            }
            rec := ownAuthCall(t, h, http.MethodPost, tc.path, body, "")
            if rec.Code != http.StatusServiceUnavailable {
                t.Fatalf("%s JSON token consume failure HTTP=%d body=%s, want 503", tc.name, rec.Code, rec.Body.String())
            }
            if len(rec.Result().Cookies()) != 0 {
                t.Fatalf("%s JSON token consume failure emitted cookie mutation", tc.name)
            }
            after, err := os.ReadFile(path)
            if err != nil { t.Fatal(err) }
            if !bytes.Equal(before, after) {
                t.Fatalf("%s JSON token consume failure changed persisted snapshot", tc.name)
            }
            if s.AuthTokens[tc.purpose+":"+email] == nil {
                t.Fatalf("%s JSON token consume failure removed retryable token", tc.name)
            }
            if tc.purpose == "reset" {
                if user.PasswordHash != oldHash || user.FailedAttempts != 2 {
                    t.Fatal("failed JSON reset changed password or failed-attempt state")
                }
                if s.Sessions[sessionKey] == nil {
                    t.Fatal("failed JSON reset removed existing session")
                }
            } else if user.EmailVerified {
                t.Fatal("failed JSON verification marked identity verified")
            }
        })
    }
}


func TestPostgresHTTPEmailVerificationConsumeFailureReturns503AndPreservesToken(t *testing.T) {
    s, other := billingTestStores(t)
    ctx := context.Background()
    fixture := seedBillingFixture(t, s, "http-verify-consume-failure", time.Now().UTC())
    email := fixture.slug + "@example.test"
    if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,created_at,email_verified) VALUES($1,$2,'Owner','111',$3,now(),FALSE)", newID(), email, regressionLegacyPasswordHash("OldStrongPass123")); err != nil {
        t.Fatal(err)
    }
    token, err := s.issueAuthToken(email, "verify", time.Now().UTC())
    if err != nil { t.Fatal(err) }
    triggerName := "zillbill_http_verify_consume_fail_" + newID()
    functionName := triggerName + "_fn"
    if _, err := s.pg.Exec(ctx, "CREATE FUNCTION " + functionName + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic HTTP verification consume failure'; END $$"); err != nil {
        t.Fatal(err)
    }
    if _, err := s.pg.Exec(ctx, "CREATE TRIGGER " + triggerName + " BEFORE UPDATE OF email_verified ON auth_users FOR EACH ROW EXECUTE FUNCTION " + functionName + "()"); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() {
        _, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS " + triggerName + " ON auth_users")
        _, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS " + functionName + "()")
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_tokens WHERE email=$1", email)
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE email=$1", email)
    })
    h := HandlerWithConfig(other, OIDCConfig{AuthMode:"own", LoginRateLimit:-1, SignupRateLimit:-1})
    rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/verify/confirm", `{"token":"`+token+`"}`, "")
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("PostgreSQL verification consume HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("failed PostgreSQL verification consume emitted cookie mutation")
    }
    var verified bool
    var tokens int
    if err := s.pg.QueryRow(ctx, "SELECT email_verified FROM auth_users WHERE email=$1", email).Scan(&verified); err != nil { t.Fatal(err) }
    if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_tokens WHERE email=$1 AND purpose='verify'", email).Scan(&tokens); err != nil { t.Fatal(err) }
    if verified || tokens != 1 {
        t.Fatalf("failed PostgreSQL HTTP verification partially committed: verified=%v tokens=%d, want false/1", verified, tokens)
    }
}


func TestPostgresHTTPPasswordResetConsumeFailureReturns503AndPreservesTokenPasswordSessions(t *testing.T) {
    s, other := billingTestStores(t)
    ctx := context.Background()
    fixture := seedBillingFixture(t, s, "http-reset-consume-failure", time.Now().UTC())
    email := fixture.slug + "@example.test"
    oldHash := regressionLegacyPasswordHash("OldStrongPass123")
    if _, err := s.pg.Exec(ctx, "INSERT INTO auth_users(id,email,name,phone,password_hash,failed_attempts,created_at,email_verified) VALUES($1,$2,'Owner','111',$3,3,now(),FALSE)", newID(), email, oldHash); err != nil {
        t.Fatal(err)
    }
    sessionHash := sessionIDHash("http-reset-existing-session-" + newID())
    if _, err := s.pg.Exec(ctx, "INSERT INTO auth_sessions(id_hash,email,name,master_admin,expires_at,session_id) VALUES($1,$2,'Owner',false,now()+interval '1 hour',$3)", sessionHash, email, newID()); err != nil {
        t.Fatal(err)
    }
    token, err := s.issueAuthToken(email, "reset", time.Now().UTC())
    if err != nil { t.Fatal(err) }
    triggerName := "zillbill_http_reset_delete_fail_" + newID()
    functionName := triggerName + "_fn"
    if _, err := s.pg.Exec(ctx, "CREATE FUNCTION " + functionName + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic HTTP password reset session deletion failure'; END $$"); err != nil {
        t.Fatal(err)
    }
    if _, err := s.pg.Exec(ctx, "CREATE TRIGGER " + triggerName + " BEFORE DELETE ON auth_sessions FOR EACH ROW EXECUTE FUNCTION " + functionName + "()"); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() {
        _, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS " + triggerName + " ON auth_sessions")
        _, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS " + functionName + "()")
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE email=$1", email)
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_tokens WHERE email=$1", email)
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_users WHERE email=$1", email)
    })
    h := HandlerWithConfig(other, OIDCConfig{AuthMode:"own", LoginRateLimit:-1, SignupRateLimit:-1})
    body := `{"token":"` + token + `","password":"NewStrongPass123"}`
    rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/reset/confirm", body, "")
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("PostgreSQL HTTP reset consume failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("failed PostgreSQL HTTP reset emitted cookie mutation")
    }
    var passwordHash string
    var attempts, tokens, sessions int
    var verified bool
    if err := s.pg.QueryRow(ctx, "SELECT password_hash,failed_attempts,email_verified FROM auth_users WHERE email=$1", email).Scan(&passwordHash, &attempts, &verified); err != nil { t.Fatal(err) }
    if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_tokens WHERE email=$1 AND purpose='reset'", email).Scan(&tokens); err != nil { t.Fatal(err) }
    if err := s.pg.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE email=$1", email).Scan(&sessions); err != nil { t.Fatal(err) }
    if passwordHash != oldHash || attempts != 3 || verified || tokens != 1 || sessions != 1 {
        t.Fatalf("failed PostgreSQL HTTP reset partially committed: hashChanged=%v attempts=%d verified=%v tokens=%d sessions=%d",
            passwordHash != oldHash, attempts, verified, tokens, sessions)
    }
}


func TestPostgresHTTPAuthMeLastSeenPersistenceFailureReturns503WithoutCookieClear(t *testing.T) {
    s, _ := billingTestStores(t)
    auth := newAuthService(OIDCConfig{}, nil)
    auth.store = s
    h := handlerWithAuth(s, OIDCConfig{}, auth)
    cookieID := "pg-http-touch-failure-" + newID()
    lastSeen := time.Now().UTC().Add(-sessionLastSeenInterval - time.Minute).Truncate(time.Microsecond)
    sess := &session{
        Email:"pg-http-touch@example.test",
        SessionID:"pg-http-touch-device",
        ExpiresAt:time.Now().Add(time.Hour),
        CreatedAt:lastSeen,
        LastSeenAt:lastSeen,
        Durable:true,
    }
    if err := auth.persistSession(cookieID, sess); err != nil { t.Fatal(err) }
    targetHash := sessionIDHash(cookieID)
    triggerName := "zillbill_http_touch_fail_" + newID()
    functionName := triggerName + "_fn"
    if _, err := s.pg.Exec(context.Background(), "CREATE FUNCTION " + functionName + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.id_hash = '" + targetHash + "' THEN RAISE EXCEPTION 'synthetic HTTP last-seen persistence failure'; END IF; RETURN NEW; END $$"); err != nil {
        t.Fatal(err)
    }
    if _, err := s.pg.Exec(context.Background(), "CREATE TRIGGER " + triggerName + " BEFORE UPDATE OF last_seen_at ON auth_sessions FOR EACH ROW EXECUTE FUNCTION " + functionName + "()"); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() {
        _, _ = s.pg.Exec(context.Background(), "DROP TRIGGER IF EXISTS " + triggerName + " ON auth_sessions")
        _, _ = s.pg.Exec(context.Background(), "DROP FUNCTION IF EXISTS " + functionName + "()")
        _, _ = s.pg.Exec(context.Background(), "DELETE FROM auth_sessions WHERE id_hash=$1", targetHash)
    })
    req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
    req.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("PostgreSQL HTTP auth/me touch failure HTTP=%d body=%s, want 503", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("failed PostgreSQL last-seen persistence emitted cookie invalidation")
    }
    var storedLastSeen time.Time
    if err := s.pg.QueryRow(context.Background(), "SELECT last_seen_at FROM auth_sessions WHERE id_hash=$1", targetHash).Scan(&storedLastSeen); err != nil {
        t.Fatal(err)
    }
    if !storedLastSeen.Equal(lastSeen) {
        t.Fatalf("failed PostgreSQL HTTP last-seen write changed timestamp to %s, want %s", storedLastSeen, lastSeen)
    }
    if _, err := s.pg.Exec(context.Background(), "DROP TRIGGER " + triggerName + " ON auth_sessions"); err != nil {
        t.Fatal(err)
    }
    retry := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
    retry.AddCookie(&http.Cookie{Name:sessionCookieName, Value:cookieID})
    recovered := httptest.NewRecorder()
    h.ServeHTTP(recovered, retry)
    if recovered.Code != http.StatusOK {
        t.Fatalf("HTTP recovery status=%d, want 200", recovered.Code)
    }
    var recoveredLastSeen time.Time
    if err := s.pg.QueryRow(context.Background(), "SELECT last_seen_at FROM auth_sessions WHERE id_hash=$1", targetHash).Scan(&recoveredLastSeen); err != nil {
        t.Fatal(err)
    }
    if !recoveredLastSeen.After(lastSeen) {
        t.Fatal("successful retry did not advance last-seen timestamp")
    }
}


func TestJSONHTTPPasswordResetRequestPersistenceFailureKeepsGenericResponse(t *testing.T) {
    s := newJSONSaveFailureStore(t)
    email := "json-reset-request-failure-" + newID() + "@example.test"
    user := &AuthUser{
        ID:"json-reset-request-user-" + newID(),
        Email:email,
        Name:"Owner",
        PasswordHash:regressionLegacyPasswordHash("OldStrongPass123"),
    }
    s.AuthUsers[user.ID] = user
    h := HandlerWithConfig(s, OIDCConfig{AuthMode:"own", LoginRateLimit:-1, SignupRateLimit:-1})
    body := `{"email":"` + email + `"}`
    rec := ownAuthCall(t, h, http.MethodPost, "/api/v1/auth/reset/request", body, "")
    if rec.Code != http.StatusOK {
        t.Fatalf("JSON reset request persistence failure HTTP=%d body=%s, want generic 200", rec.Code, rec.Body.String())
    }
    if len(rec.Result().Cookies()) != 0 {
        t.Fatal("JSON reset request persistence failure emitted cookie mutation")
    }
    if len(s.AuthTokens) != 0 {
        t.Fatalf("failed JSON reset-token issuance left %d in-memory tokens, want rollback", len(s.AuthTokens))
    }
}
