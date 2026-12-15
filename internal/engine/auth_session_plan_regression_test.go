package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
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

	if _, err := s.updateCustomerProfile(context.Background(), email, "After", "222", time.Now().UTC()); !errors.Is(err, errCustomerStoreUnavailable) {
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
	if signupErr != nil {
		t.Fatalf("onboarding lost registration race: %v", signupErr)
	}
	if registerErr != nil && !errors.Is(registerErr, errAuthExists) {
		t.Fatalf("registration race error=%v, want nil or errAuthExists", registerErr)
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
		wantAuthUsers := 0
		if registerErr == nil {
			wantAuthUsers = 1
		}
		if accounts != 1 || subscriptions != 1 || tenants != 1 || authUsers != wantAuthUsers {
			t.Fatalf("race produced accounts=%d subscriptions=%d tenants=%d authUsers=%d, registerErr=%v", accounts, subscriptions, tenants, authUsers, registerErr)
		}
		return
	}
	wantAuthUsers := 0
	if registerErr == nil {
		wantAuthUsers = 1
	}
	if len(signupStore.Accounts) != 1 || len(signupStore.Subs) != 1 || len(signupStore.Tenants) != 1 || len(signupStore.AuthUsers) != wantAuthUsers {
		t.Fatalf("JSON race produced accounts=%d subscriptions=%d tenants=%d authUsers=%d, registerErr=%v",
			len(signupStore.Accounts), len(signupStore.Subs), len(signupStore.Tenants), len(signupStore.AuthUsers), registerErr)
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
	if passwordErr != nil || signupErr != nil {
		t.Fatalf("password migration/onboarding race failed: passwordErr=%v signupErr=%v", passwordErr, signupErr)
	}
	if signupStore.pg != nil {
		var accounts, authUsers int
		if err := signupStore.pg.QueryRow(ctx, "SELECT count(*) FROM accounts WHERE lower(email)=$1", email).Scan(&accounts); err != nil {
			t.Fatal(err)
		}
		if err := signupStore.pg.QueryRow(ctx, "SELECT count(*) FROM auth_users WHERE lower(email)=$1", email).Scan(&authUsers); err != nil {
			t.Fatal(err)
		}
		if accounts != 1 || authUsers != 1 {
			t.Fatalf("migration race produced accounts=%d authUsers=%d", accounts, authUsers)
		}
		return
	}
	if len(signupStore.Accounts) != 1 || len(signupStore.AuthUsers) != 1 {
		t.Fatalf("JSON migration race produced accounts=%d authUsers=%d", len(signupStore.Accounts), len(signupStore.AuthUsers))
	}
}

func TestJSONRegistrationAndPasswordMigrationSerializeWithOnboarding(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	runRegisterOnboardingRace(t, s, s, "json")
	runSetPasswordOnboardingRace(t, s, s, "json")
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
	var locked time.Time
	if err := s.pg.QueryRow(ctx, "SELECT failed_attempts,locked_until FROM auth_users WHERE email=$1", email).Scan(&attempts, &locked); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 || !locked.IsZero() {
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
	if _, err := other.updateCustomerProfile(ctx, email, "After", "222", time.Now().UTC()); !errors.Is(err, errCustomerStoreUnavailable) {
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
