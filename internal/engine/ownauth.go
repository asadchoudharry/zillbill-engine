package engine

// Zill Bill's own hosted login (owner order 2026-12-14): the login and
// signup pages live on zillbill.com itself — no redirect to an outside
// address. Identity records live in auth_users; the tenant account is
// still created by onboarding after signup, exactly as before.
// Keycloak stays optional: AUTH_MODE=own|both|keycloak (default both).
// Existing Keycloak-created accounts cannot be claimed by registering
// the same email; their owner signs in once via Rektrs ID and sets an
// own password through POST /api/v1/auth/set-password.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
)

type AuthUser struct {
	ID             string     `json:"id"`
	Email          string     `json:"email"`
	Name           string     `json:"name"`
	Phone          string     `json:"phone,omitempty"`
	PasswordHash   string     `json:"password_hash"`
	FailedAttempts int        `json:"failed_attempts,omitempty"`
	LockedUntil    *time.Time `json:"locked_until,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	EmailVerified  bool       `json:"email_verified"`
	Provider       string     `json:"provider,omitempty"`
}

var (
	errAuthExists           = errors.New("account already exists")
	errAuthInvalid          = errors.New("invalid credentials")
	errAuthLocked           = errors.New("account temporarily locked")
	errAuthStoreUnavailable = errors.New("authentication store unavailable")
	errWeakPassword         = errors.New("password must be 10 to 256 characters with upper, lower and a number")
	errInvalidIdentity      = errors.New("name and a valid email are required")
)

func validOwnPassword(pw string) bool {
	if len(pw) < 10 || len(pw) > 256 {
		return false
	}
	var upper, lower, digit bool
	for _, r := range pw {
		switch {
		case unicode.IsUpper(r):
			upper = true
		case unicode.IsLower(r):
			lower = true
		case unicode.IsDigit(r):
			digit = true
		}
	}
	return upper && lower && digit
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// RegisterAuthUser creates an own-login identity. It refuses when an
// auth user OR a tenant account already exists for the email, so an
// existing (Keycloak-created) workspace can never be claimed.
func (s *Store) RegisterAuthUser(ctx context.Context, name, email, phone, password string, now time.Time) (*AuthUser, error) {
	email = normalizeEmail(email)
	name = strings.TrimSpace(name)
	if name == "" || !validEmail(email) {
		return nil, errInvalidIdentity
	}
	if IsMasterAdmin(email) {
		return nil, errAuthExists
	}
	if !validOwnPassword(password) {
		return nil, errWeakPassword
	}
	if ctx == nil || ctx.Err() != nil {
		return nil, errAuthStoreUnavailable
	}
	hash, err := hashPassword(password)
	if err != nil {
		return nil, err
	}
	u := &AuthUser{ID: newID(), Email: email, Name: name, Phone: strings.TrimSpace(phone),
		PasswordHash: hash, CreatedAt: now, Provider: "local"}
	if s.pg != nil {
		tx, err := s.pg.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return nil, errAuthStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		// Serialize registration with onboarding and password migration for
		// the same normalized email. The unique constraints remain the final guard.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1)::bigint)`, email); err != nil {
			return nil, errAuthStoreUnavailable
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM auth_users WHERE lower(btrim(email))=$1)
			OR EXISTS(SELECT 1 FROM accounts WHERE lower(btrim(email))=$1)`, email).Scan(&exists); err != nil {
			return nil, errAuthStoreUnavailable
		}
		if exists {
			return nil, errAuthExists
		}
		if _, err := tx.Exec(ctx, `INSERT INTO auth_users(id,email,name,phone,password_hash,created_at)
			VALUES($1,$2,$3,$4,$5,$6)`, u.ID, u.Email, u.Name, u.Phone, u.PasswordHash, u.CreatedAt); err != nil {
			if isUniqueViolation(err) {
				return nil, errAuthExists
			}
			return nil, errAuthStoreUnavailable
		}
		if err := tx.Commit(ctx); err != nil {
			if isUniqueViolation(err) {
				return nil, errAuthExists
			}
			return nil, errAuthStoreUnavailable
		}
		return u, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.AuthUsers == nil {
		s.AuthUsers = map[string]*AuthUser{}
	}
	for _, x := range s.AuthUsers {
		if x == nil {
			return nil, errAuthStoreUnavailable
		}
		if normalizeEmail(x.Email) == email {
			return nil, errAuthExists
		}
	}
	for _, a := range s.Accounts {
		if a == nil {
			return nil, errAuthStoreUnavailable
		}
		if normalizeEmail(a.Email) == email {
			return nil, errAuthExists
		}
	}
	s.AuthUsers[u.ID] = u
	if err := s.save(); err != nil {
		delete(s.AuthUsers, u.ID)
		return nil, errAuthStoreUnavailable
	}
	return u, nil
}

const (
	maxFailedLogins = 5
	loginLockFor    = 15 * time.Minute
)

// AuthenticateOwn checks email+password against auth_users, with
// lockout after repeated failures. A legacy tenant account whose
// password hash was set by the old signup may also sign in.
func (s *Store) AuthenticateOwn(ctx context.Context, email, password string, now time.Time) (name string, err error) {
	email = normalizeEmail(email)
	if ctx == nil || ctx.Err() != nil || email == "" {
		return "", errAuthStoreUnavailable
	}
	if s.pg != nil {
		return s.authenticateOwnPG(ctx, email, password, now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var user *AuthUser
	for _, candidate := range s.AuthUsers {
		if candidate == nil {
			return "", errAuthStoreUnavailable
		}
		if normalizeEmail(candidate.Email) != email {
			continue
		}
		if user != nil {
			return "", errAuthStoreUnavailable
		}
		user = candidate
	}
	if user != nil {
		if user.LockedUntil != nil && now.Before(*user.LockedUntil) {
			return "", errAuthLocked
		}
		before := *user
		if ok, _ := verifyPassword(user.PasswordHash, password); !ok {
			user.FailedAttempts++
			if user.FailedAttempts >= maxFailedLogins {
				until := now.Add(loginLockFor)
				user.LockedUntil = &until
				user.FailedAttempts = 0
			}
			if err := s.save(); err != nil {
				*user = before
				return "", errAuthStoreUnavailable
			}
			return "", errAuthInvalid
		}
		user.FailedAttempts = 0
		user.LockedUntil = nil
		if err := s.save(); err != nil {
			*user = before
			return "", errAuthStoreUnavailable
		}
		return user.Name, nil
	}
	account, accountErr := customerAccountByEmailJSONLocked(s, email)
	if accountErr != nil {
		return "", errAuthStoreUnavailable
	}
	if account != nil {
		if ok, _ := verifyPassword(account.PasswordHash, password); ok {
			return account.OwnerName, nil
		}
		return "", errAuthInvalid
	}
	_, _ = hashPassword(password)
	return "", errAuthInvalid
}

type authRowsQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func authUserForUpdate(ctx context.Context, q authRowsQueryer, email string) (*AuthUser, error) {
	rows, err := q.Query(ctx, `SELECT id,email,name,phone,password_hash,failed_attempts,locked_until,created_at
		FROM auth_users WHERE lower(email)=$1 ORDER BY id LIMIT 2 FOR UPDATE`, email)
	if err != nil {
		return nil, errAuthStoreUnavailable
	}
	defer rows.Close()
	if !rows.Next() {
		if rows.Err() != nil {
			return nil, errAuthStoreUnavailable
		}
		return nil, nil
	}
	user := &AuthUser{}
	if err := rows.Scan(&user.ID, &user.Email, &user.Name, &user.Phone, &user.PasswordHash, &user.FailedAttempts, &user.LockedUntil, &user.CreatedAt); err != nil {
		return nil, errAuthStoreUnavailable
	}
	if user.ID == "" || normalizeEmail(user.Email) != email || rows.Next() || rows.Err() != nil {
		return nil, errAuthStoreUnavailable
	}
	return user, nil
}

func legacyAccountForUpdate(ctx context.Context, q authRowsQueryer, email string) (string, string, error) {
	rows, err := q.Query(ctx, `SELECT id,COALESCE(owner_name,''),password_hash
		FROM accounts WHERE lower(email)=$1 ORDER BY id LIMIT 2 FOR UPDATE`, email)
	if err != nil {
		return "", "", errAuthStoreUnavailable
	}
	defer rows.Close()
	if !rows.Next() {
		if rows.Err() != nil {
			return "", "", errAuthStoreUnavailable
		}
		return "", "", nil
	}
	var id, name, hash string
	if err := rows.Scan(&id, &name, &hash); err != nil {
		return "", "", errAuthStoreUnavailable
	}
	if id == "" || rows.Next() || rows.Err() != nil {
		return "", "", errAuthStoreUnavailable
	}
	return name, hash, nil
}

func (s *Store) authenticateOwnPG(ctx context.Context, email, password string, now time.Time) (string, error) {
	tx, err := s.pg.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return "", errAuthStoreUnavailable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	user, err := authUserForUpdate(ctx, tx, email)
	if err != nil {
		return "", errAuthStoreUnavailable
	}
	if user != nil {
		if user.LockedUntil != nil && now.Before(*user.LockedUntil) {
			return "", errAuthLocked
		}
		if ok, _ := verifyPassword(user.PasswordHash, password); !ok {
			failed := user.FailedAttempts + 1
			var locked *time.Time
			if failed >= maxFailedLogins {
				until := now.Add(loginLockFor)
				locked = &until
				failed = 0
			}
			if _, err := tx.Exec(ctx, `UPDATE auth_users SET failed_attempts=$1,locked_until=$2 WHERE id=$3`, failed, locked, user.ID); err != nil {
				return "", errAuthStoreUnavailable
			}
			if err := tx.Commit(ctx); err != nil {
				return "", errAuthStoreUnavailable
			}
			return "", errAuthInvalid
		}
		if _, err := tx.Exec(ctx, `UPDATE auth_users SET failed_attempts=0,locked_until=NULL WHERE id=$1`, user.ID); err != nil {
			return "", errAuthStoreUnavailable
		}
		if err := tx.Commit(ctx); err != nil {
			return "", errAuthStoreUnavailable
		}
		return user.Name, nil
	}
	ownerName, hash, err := legacyAccountForUpdate(ctx, tx, email)
	if err != nil {
		return "", errAuthStoreUnavailable
	}
	if err := tx.Commit(ctx); err != nil {
		return "", errAuthStoreUnavailable
	}
	if hash != "" {
		if ok, _ := verifyPassword(hash, password); ok {
			return ownerName, nil
		}
		return "", errAuthInvalid
	}
	_, _ = hashPassword(password)
	return "", errAuthInvalid
}

// SetOwnPassword creates or replaces the own-login password for an
// already-authenticated identity (migration path from Rektrs ID).
func (s *Store) SetOwnPassword(ctx context.Context, email, name, password string, now time.Time) error {
	email = normalizeEmail(email)
	if !validOwnPassword(password) {
		return errWeakPassword
	}
	if ctx == nil || ctx.Err() != nil || email == "" {
		return errAuthStoreUnavailable
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	if s.pg != nil {
		tx, err := s.pg.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return errAuthStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1)::bigint)`, email); err != nil {
			return errAuthStoreUnavailable
		}
		var identityCount int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM auth_users WHERE lower(btrim(email))=$1`, email).Scan(&identityCount); err != nil {
			return errAuthStoreUnavailable
		}
		if identityCount > 1 {
			return errAuthStoreUnavailable
		}
		if identityCount == 1 {
			return errAuthExists
		}
		tag, err := tx.Exec(ctx, `INSERT INTO auth_users(id,email,name,phone,password_hash,created_at)
			SELECT $1,$2,COALESCE(NULLIF(p.display_name,''),$3),COALESCE(p.phone,''),$4,$5
			FROM (SELECT 1) seed LEFT JOIN customer_profiles p ON lower(btrim(p.email))=$2
			ON CONFLICT(email) DO NOTHING`,
			newID(), email, strings.TrimSpace(name), hash, now)
		if err != nil {
			return errAuthStoreUnavailable
		}
		if tag.RowsAffected() == 0 {
			return errAuthExists
		}
		if err := tx.Commit(ctx); err != nil {
			return errAuthStoreUnavailable
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.AuthUsers == nil {
		s.AuthUsers = map[string]*AuthUser{}
	}
	for _, u := range s.AuthUsers {
		if u == nil {
			return errAuthStoreUnavailable
		}
		if normalizeEmail(u.Email) == email {
			return errAuthExists
		}
	}
	displayName, phone := strings.TrimSpace(name), ""
	if profile, exists := s.CustomerProfiles[email]; exists {
		if profile == nil {
			return errAuthStoreUnavailable
		}
		displayName, phone = profile.DisplayName, profile.Phone
	}
	u := &AuthUser{ID: newID(), Email: email, Name: displayName, Phone: phone,
		PasswordHash: hash, CreatedAt: now, Provider: "local"}
	s.AuthUsers[u.ID] = u
	if err := s.save(); err != nil {
		delete(s.AuthUsers, u.ID)
		return errAuthStoreUnavailable
	}
	return nil
}

// DeleteAuthUser removes an own-login identity (test cleanup / admin).
func (s *Store) DeleteAuthUser(email string) {
	email = normalizeEmail(email)
	if s.pg != nil {
		_, _ = s.pg.Exec(context.Background(), `DELETE FROM auth_users WHERE email=$1`, email)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, u := range s.AuthUsers {
		if u.Email == email {
			delete(s.AuthUsers, id)
		}
	}
	_ = s.save()
}

func (a *authService) createSession(w http.ResponseWriter, email, name string, ttl time.Duration) (*session, error) {
	return a.createSessionForRequest(w, nil, email, name, ttl)
}

func (a *authService) createSessionForRequest(w http.ResponseWriter, r *http.Request, email, name string, ttl time.Duration) (*session, error) {
	if ttl <= 0 {
		ttl = a.cfg.SessionTTL
	}
	if ttl <= 0 {
		ttl = 8 * time.Hour
	}
	now := a.now().UTC()
	expires := now.Add(ttl)
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	id := base64.RawURLEncoding.EncodeToString(raw)
	sess := &session{SessionID: newID(), CreatedAt: now, LastSeenAt: now, DeviceLabel: requestDeviceLabel(r),
		Subject: "own:" + email, Email: email, Name: name,
		MasterAdmin: IsMasterAdmin(email), ExpiresAt: expires, Durable: true}
	if err := a.persistSession(id, sess, r); err != nil {
		return nil, err
	}
	setSessionCookie(w, id, expires, ttl)
	return sess, nil
}

// authMode: own | both | keycloak. Default both during transition.
func (a *authService) authMode() string {
	switch strings.ToLower(strings.TrimSpace(a.cfg.AuthMode)) {
	case "own", "keycloak":
		return strings.ToLower(strings.TrimSpace(a.cfg.AuthMode))
	default:
		return "both"
	}
}

func registerOwnAuthRoutes(mux *http.ServeMux, s *Store, auth *authService, loginRL, signupRL *rateLimiter) {
	ownEnabled := func(w http.ResponseWriter) bool {
		if auth.authMode() == "keycloak" {
			writeJSON(w, 503, map[string]string{"error": "hosted login is disabled; use Rektrs ID"})
			return false
		}
		return true
	}
	mux.HandleFunc("POST /api/v1/auth/register", rateLimited(signupRL, func(w http.ResponseWriter, r *http.Request) {
		if !ownEnabled(w) {
			return
		}
		var in struct {
			Name           string `json:"name"`
			Email          string `json:"email"`
			Phone          string `json:"phone"`
			Password       string `json:"password"`
			TurnstileToken string `json:"turnstile_token"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid request"})
			return
		}
		if !auth.checkTurnstile(w, r, in.TurnstileToken) {
			return
		}
		u, err := s.RegisterAuthUser(r.Context(), in.Name, in.Email, in.Phone, in.Password, auth.now().UTC())
		if errors.Is(err, errAuthExists) {
			s.auditAuthBestEffort(in.Email, "register", "rejected", auth.now())
			writeJSON(w, 409, map[string]string{"error": "An account with this email already exists. Please log in."})
			return
		}
		if err != nil {
			if errors.Is(err, errWeakPassword) || errors.Is(err, errInvalidIdentity) {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
			} else {
				writeJSON(w, 503, map[string]string{"error": "Could not create account. Please retry."})
			}
			return
		}
		sess, err := auth.createSessionForRequest(w, r, u.Email, u.Name, 0)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Session service unavailable. Please retry."})
			return
		}
		s.auditAuthBestEffort(u.Email, "register", "success", auth.now())
		view := auth.authSessionView(r.Context(), sess)
		view["verification_email_sent"] = auth.issueAndSend(u.Email, "verify")
		writeJSON(w, 201, view)
	}))
	mux.HandleFunc("POST /api/v1/auth/login", rateLimited(loginRL, func(w http.ResponseWriter, r *http.Request) {
		if !ownEnabled(w) {
			return
		}
		var in struct {
			Email          string `json:"email"`
			Password       string `json:"password"`
			Remember       bool   `json:"remember"`
			TurnstileToken string `json:"turnstile_token"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil ||
			in.Email == "" || in.Password == "" {
			writeJSON(w, 400, map[string]string{"error": "email and password are required"})
			return
		}
		if !auth.checkTurnstile(w, r, in.TurnstileToken) {
			return
		}
		name, err := s.AuthenticateOwn(r.Context(), in.Email, in.Password, auth.now().UTC())
		if errors.Is(err, errAuthLocked) {
			s.auditAuthBestEffort(in.Email, "lockout", "rejected", auth.now())
			writeJSON(w, 429, map[string]string{"error": "Too many wrong attempts. Please wait 15 minutes and try again."})
			return
		}
		if errors.Is(err, errAuthStoreUnavailable) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Login service unavailable. Please retry."})
			return
		}
		if err != nil {
			s.auditAuthBestEffort(in.Email, "login", "rejected", auth.now())
			writeJSON(w, 401, map[string]string{"error": "Email or password is incorrect."})
			return
		}
		ttl := time.Duration(0)
		if in.Remember {
			ttl = 30 * 24 * time.Hour
		}
		sess, err := auth.createSessionForRequest(w, r, normalizeEmail(in.Email), name, ttl)
		if err != nil {
			// Authentication succeeded, but the durable session was not created.
			// Report the storage failure consistently and never imply login success.
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Session service unavailable. Please retry."})
			return
		}
		s.auditAuthBestEffort(sess.Email, "login", "success", auth.now())
		writeJSON(w, 200, auth.authSessionView(r.Context(), sess))
	}))
	// Migration: a session that arrived via Rektrs ID can set an own
	// password, after which the hosted login works for that email.
	mux.HandleFunc("POST /api/v1/auth/set-password", rateLimited(loginRL, func(w http.ResponseWriter, r *http.Request) {
		if !ownEnabled(w) {
			return
		}
		sess, lookupErr := auth.sessionFromRequestResult(r)
		if errors.Is(lookupErr, errAuthStoreUnavailable) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Session service unavailable. Please retry."})
			return
		}
		if sess == nil {
			writeJSON(w, 401, map[string]string{"error": "login required"})
			return
		}
		var in struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid request"})
			return
		}
		if err := s.SetOwnPassword(r.Context(), sess.Email, sess.Name, in.Password, auth.now().UTC()); err != nil {
			if errors.Is(err, errWeakPassword) {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
			} else if errors.Is(err, errAuthExists) {
				writeJSON(w, 409, map[string]string{"error": "Password already set. Use password reset to change it."})
			} else {
				writeJSON(w, 503, map[string]string{"error": "Could not set password. Please retry."})
			}
			return
		}
		s.auditAuthBestEffort(sess.Email, "set_password", "success", auth.now())
		writeJSON(w, 200, map[string]any{"ok": true})
	}))
	mux.HandleFunc("GET /api/v1/auth/mode", func(w http.ResponseWriter, r *http.Request) {
		view := map[string]string{"mode": auth.authMode()}
		if auth.turnstileEnabled() {
			view["turnstile_site_key"] = auth.cfg.TurnstileSiteKey
		}
		writeJSON(w, 200, view)
	})
	registerAuthRecoveryRoutes(mux, auth, ownEnabled)
}

// StoredSession is the durable form of a login session. Only the
// SHA-256 of the cookie value is stored, never the cookie itself.
type StoredSession struct {
	Subject     string    `json:"subject,omitempty"`
	Email       string    `json:"email"`
	Name        string    `json:"name"`
	MasterAdmin bool      `json:"master_admin"`
	ExpiresAt   time.Time `json:"expires_at"`
	SessionID   string    `json:"session_id,omitempty"`
	CreatedAt   time.Time `json:"created_at,omitempty"`
	LastSeenAt  time.Time `json:"last_seen_at,omitempty"`
	DeviceLabel string    `json:"device_label,omitempty"`
}

func sessionIDHash(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func (a *authService) persistSession(id string, sess *session, requests ...*http.Request) error {
	if a.store == nil || sess == nil || strings.TrimSpace(id) == "" {
		return errAuthStoreUnavailable
	}
	now := a.now().UTC()
	// Canonicalize the account key before either backend persists it. The
	// JSON store compares normalized account identities and PostgreSQL's
	// account-scoped advisory locks use the same canonical form.
	sess.Email = normalizeEmail(sess.Email)
	if sess.SessionID == "" {
		sess.SessionID = newID()
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.LastSeenAt.IsZero() {
		sess.LastSeenAt = sess.CreatedAt
	}
	if sess.DeviceLabel == "" {
		var r *http.Request
		if len(requests) > 0 {
			r = requests[0]
		}
		sess.DeviceLabel = requestDeviceLabel(r)
	}
	sess.IDHash = sessionIDHash(id)
	stored := &StoredSession{
		Subject: sess.Subject, Email: sess.Email, Name: sess.Name,
		MasterAdmin: sess.MasterAdmin, ExpiresAt: sess.ExpiresAt,
		SessionID: sess.SessionID, CreatedAt: sess.CreatedAt,
		LastSeenAt: sess.LastSeenAt, DeviceLabel: sess.DeviceLabel,
	}
	s := a.store
	if s.pg != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tx, err := s.pg.Begin(ctx)
		if err != nil {
			return errAuthStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		// Serialize session creation with per-account bulk revocation. JSON
		// storage already serializes these operations under Store.mu.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1)::bigint)`, normalizeEmail(stored.Email)); err != nil {
			return errAuthStoreUnavailable
		}
		if _, err := tx.Exec(ctx, `INSERT INTO auth_sessions(id_hash,email,name,master_admin,expires_at,subject,session_id,created_at,last_seen_at,device_label)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
			sess.IDHash, stored.Email, stored.Name, stored.MasterAdmin, stored.ExpiresAt, stored.Subject,
			stored.SessionID, stored.CreatedAt, stored.LastSeenAt, stored.DeviceLabel); err != nil {
			return errAuthStoreUnavailable
		}
		if err := tx.Commit(ctx); err != nil {
			return errAuthStoreUnavailable
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Sessions == nil {
		s.Sessions = map[string]*StoredSession{}
	}
	key := sess.IDHash
	if _, existed := s.Sessions[key]; existed {
		// Session creation is insert-only in PostgreSQL. Keep JSON semantics
		// identical: never replace an existing cookie-hash record.
		return errAuthStoreUnavailable
	}
	s.Sessions[key] = stored
	if err := s.save(); err != nil {
		delete(s.Sessions, key)
		return errAuthStoreUnavailable
	}
	return nil
}

func (a *authService) loadStoredSession(id string) *session {
	sess, _ := a.loadStoredSessionResult(id)
	return sess
}

func (a *authService) loadStoredSessionResult(id string) (*session, error) {
	if a.store == nil || strings.TrimSpace(id) == "" {
		return nil, errAuthStoreUnavailable
	}
	s := a.store
	var stored *StoredSession
	if s.pg != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		st := &StoredSession{}
		err := s.pg.QueryRow(ctx, `SELECT email,name,master_admin,expires_at,subject,session_id,created_at,last_seen_at,device_label
			FROM auth_sessions WHERE id_hash=$1`, sessionIDHash(id)).
			Scan(&st.Email, &st.Name, &st.MasterAdmin, &st.ExpiresAt, &st.Subject,
				&st.SessionID, &st.CreatedAt, &st.LastSeenAt, &st.DeviceLabel)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errSessionNotFound
		}
		if err != nil {
			return nil, errAuthStoreUnavailable
		}
		stored = st
	} else {
		s.mu.Lock()
		current, exists := s.Sessions[sessionIDHash(id)]
		if exists && current == nil {
			s.mu.Unlock()
			return nil, errAuthStoreUnavailable
		}
		if exists {
			copy := *current
			stored = &copy
		}
		s.mu.Unlock()
		if !exists {
			return nil, errSessionNotFound
		}
	}
	// Normalize legacy records on read as well as on write. Older JSON
	// snapshots and PostgreSQL rows may contain mixed-case or padded email
	// values; callers must receive the same canonical identity from either
	// backend.
	stored.Email = normalizeEmail(stored.Email)
	if !a.now().Before(stored.ExpiresAt) {
		if err := a.deleteStoredSession(id, stored.ExpiresAt); err != nil {
			return nil, errAuthStoreUnavailable
		}
		return nil, errSessionNotFound
	}
	if stored.SessionID == "" {
		stored.SessionID = legacySessionPublicID(sessionIDHash(id))
	}
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = stored.ExpiresAt.Add(-8 * time.Hour)
	}
	if stored.LastSeenAt.IsZero() {
		stored.LastSeenAt = stored.CreatedAt
	}
	if stored.DeviceLabel == "" {
		stored.DeviceLabel = "Previously signed-in device"
	}
	now := a.now().UTC()
	if now.Sub(stored.LastSeenAt) >= sessionLastSeenInterval {
		if err := a.touchStoredSession(id, now); err != nil {
			if errors.Is(err, errManagedSessionNotFound) {
				return nil, errSessionNotFound
			}
			return nil, errAuthStoreUnavailable
		}
		stored.LastSeenAt = now
	}
	subject := stored.Subject
	if subject == "" {
		subject = "own:" + stored.Email
	}
	return &session{
		Subject: subject, Email: stored.Email, Name: stored.Name,
		MasterAdmin: stored.MasterAdmin && IsMasterAdmin(stored.Email), ExpiresAt: stored.ExpiresAt,
		SessionID: stored.SessionID, IDHash: sessionIDHash(id), CreatedAt: stored.CreatedAt,
		LastSeenAt: stored.LastSeenAt, DeviceLabel: stored.DeviceLabel, Durable: true,
	}, nil
}


// deleteStoredSessions revokes a set of browser cookie IDs as one durable
// operation. PostgreSQL uses one transaction; JSON performs one save and
// restores the complete prior map if persistence fails.
func (s *Store) deleteStoredSessions(ids []string) error {
	if s == nil {
		return errAuthStoreUnavailable
	}
	keys := make([]string, 0, len(ids))
	seen := map[string]struct{}{}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			continue
		}
		key := sessionIDHash(id)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil
	}
	if s.pg != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tx, err := s.pg.Begin(ctx)
		if err != nil {
			return errAuthStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()

		// Logout can present host-only/domain cookies for multiple accounts.
		// Acquire all affected account locks in sorted order, matching the
			// per-account lock used by login and password/revocation operations.
		rows, err := tx.Query(ctx, `SELECT DISTINCT lower(btrim(email)) FROM auth_sessions WHERE id_hash = ANY($1::text[]) ORDER BY lower(btrim(email))`, keys)
		if err != nil {
			return errAuthStoreUnavailable
		}
		emails := make([]string, 0, len(keys))
		for rows.Next() {
			var email string
			if err := rows.Scan(&email); err != nil {
				rows.Close()
				return errAuthStoreUnavailable
			}
			emails = append(emails, normalizeEmail(email))
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return errAuthStoreUnavailable
		}
		rows.Close()
		for _, email := range emails {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1)::bigint)`, email); err != nil {
				return errAuthStoreUnavailable
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM auth_sessions WHERE id_hash = ANY($1::text[])`, keys); err != nil {
			return errAuthStoreUnavailable
		}
		if err := tx.Commit(ctx); err != nil {
			return errAuthStoreUnavailable
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := make(map[string]*StoredSession, len(keys))
	for _, key := range keys {
		if value, ok := s.Sessions[key]; ok {
			if value == nil {
				return errAuthStoreUnavailable
			}
			previous[key] = value
		}
	}
	for _, key := range keys {
		delete(s.Sessions, key)
	}
	if err := s.save(); err != nil {
		for key, value := range previous {
			s.Sessions[key] = value
		}
		return errAuthStoreUnavailable
	}
	return nil
}

func (a *authService) deleteStoredSession(id string, expectedExpiry ...time.Time) error {
	if a.store == nil || strings.TrimSpace(id) == "" {
		return errAuthStoreUnavailable
	}
	s := a.store
	key := sessionIDHash(id)
	if s.pg != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tx, err := s.pg.Begin(ctx)
		if err != nil {
			return errAuthStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		var email string
		var expiresAt time.Time
		// Read the account key without taking a row lock. All session
		// mutations acquire the account advisory lock before locking/deleting
		// session rows; taking FOR UPDATE here first would invert that order
		// against password change/bulk revoke and can deadlock.
		err = tx.QueryRow(ctx, `SELECT email,expires_at FROM auth_sessions WHERE id_hash=$1`, key).Scan(&email, &expiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return errAuthStoreUnavailable
		}
		if len(expectedExpiry) > 0 && !expiresAt.Equal(expectedExpiry[0]) {
			return nil
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1)::bigint)`, normalizeEmail(email)); err != nil {
			return errAuthStoreUnavailable
		}
		// Acquire the account lock before the DELETE row lock, then match the
		// observed expiry snapshot. A concurrent refresh or revocation that
		// wins the account lock first cannot be undone by this stale cleanup.
		if len(expectedExpiry) > 0 {
			if _, err := tx.Exec(ctx, `DELETE FROM auth_sessions WHERE id_hash=$1 AND expires_at=$2`, key, expectedExpiry[0]); err != nil {
				return errAuthStoreUnavailable
			}
		} else {
			if _, err := tx.Exec(ctx, `DELETE FROM auth_sessions WHERE id_hash=$1`, key); err != nil {
				return errAuthStoreUnavailable
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return errAuthStoreUnavailable
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.Sessions[key]
	if existed && previous == nil {
		return errAuthStoreUnavailable
	}
	if !existed {
		return nil
	}
	if len(expectedExpiry) > 0 && !previous.ExpiresAt.Equal(expectedExpiry[0]) {
		return nil
	}
	delete(s.Sessions, key)
	if err := s.save(); err != nil {
		s.Sessions[key] = previous
		return errAuthStoreUnavailable
	}
	return nil
}
