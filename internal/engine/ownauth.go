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
}

var (
	errAuthExists   = errors.New("account already exists")
	errAuthInvalid  = errors.New("invalid credentials")
	errAuthLocked   = errors.New("account temporarily locked")
	errWeakPassword = errors.New("password must be at least 10 characters with upper, lower and a number")
)

func validOwnPassword(pw string) bool {
	if len(pw) < 10 {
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
func (s *Store) RegisterAuthUser(name, email, phone, password string, now time.Time) (*AuthUser, error) {
	email = normalizeEmail(email)
	name = strings.TrimSpace(name)
	if name == "" || !validEmail(email) {
		return nil, errors.New("name and a valid email are required")
	}
	if !validOwnPassword(password) {
		return nil, errWeakPassword
	}
	hash, err := hashPassword(password)
	if err != nil {
		return nil, err
	}
	u := &AuthUser{ID: newID(), Email: email, Name: name, Phone: strings.TrimSpace(phone),
		PasswordHash: hash, CreatedAt: now}
	if s.pg != nil {
		ctx := context.Background()
		var exists bool
		if err := s.pg.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM auth_users WHERE email=$1)
			OR EXISTS(SELECT 1 FROM accounts WHERE email=$1)`, email).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, errAuthExists
		}
		if _, err := s.pg.Exec(ctx, `INSERT INTO auth_users(id,email,name,phone,password_hash,created_at)
			VALUES($1,$2,$3,$4,$5,$6)`, u.ID, u.Email, u.Name, u.Phone, u.PasswordHash, u.CreatedAt); err != nil {
			if isUniqueViolation(err) {
				return nil, errAuthExists
			}
			return nil, err
		}
		return u, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.AuthUsers == nil {
		s.AuthUsers = map[string]*AuthUser{}
	}
	for _, x := range s.AuthUsers {
		if x.Email == email {
			return nil, errAuthExists
		}
	}
	for _, a := range s.Accounts {
		if a.Email == email {
			return nil, errAuthExists
		}
	}
	s.AuthUsers[u.ID] = u
	if err := s.save(); err != nil {
		delete(s.AuthUsers, u.ID)
		return nil, err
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
func (s *Store) AuthenticateOwn(email, password string, now time.Time) (name string, err error) {
	email = normalizeEmail(email)
	if s.pg != nil {
		return s.authenticateOwnPG(email, password, now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range s.AuthUsers {
		if u.Email != email {
			continue
		}
		if u.LockedUntil != nil && now.Before(*u.LockedUntil) {
			return "", errAuthLocked
		}
		if ok, _ := verifyPassword(u.PasswordHash, password); !ok {
			u.FailedAttempts++
			if u.FailedAttempts >= maxFailedLogins {
				until := now.Add(loginLockFor)
				u.LockedUntil = &until
				u.FailedAttempts = 0
			}
			_ = s.save()
			return "", errAuthInvalid
		}
		u.FailedAttempts = 0
		u.LockedUntil = nil
		_ = s.save()
		return u.Name, nil
	}
	for _, a := range s.Accounts {
		if a.Email == email {
			if ok, _ := verifyPassword(a.PasswordHash, password); ok {
				return a.OwnerName, nil
			}
			return "", errAuthInvalid
		}
	}
	// Spend comparable time so unknown emails are not obvious.
	_, _ = hashPassword(password)
	return "", errAuthInvalid
}

func (s *Store) authenticateOwnPG(email, password string, now time.Time) (string, error) {
	ctx := context.Background()
	u := &AuthUser{}
	err := s.pg.QueryRow(ctx, `SELECT id,email,name,phone,password_hash,failed_attempts,locked_until,created_at
		FROM auth_users WHERE email=$1`, email).
		Scan(&u.ID, &u.Email, &u.Name, &u.Phone, &u.PasswordHash, &u.FailedAttempts, &u.LockedUntil, &u.CreatedAt)
	if err == nil {
		if u.LockedUntil != nil && now.Before(*u.LockedUntil) {
			return "", errAuthLocked
		}
		if ok, _ := verifyPassword(u.PasswordHash, password); !ok {
			failed := u.FailedAttempts + 1
			var locked *time.Time
			if failed >= maxFailedLogins {
				until := now.Add(loginLockFor)
				locked = &until
				failed = 0
			}
			_, _ = s.pg.Exec(ctx, `UPDATE auth_users SET failed_attempts=$1, locked_until=$2 WHERE id=$3`,
				failed, locked, u.ID)
			return "", errAuthInvalid
		}
		_, _ = s.pg.Exec(ctx, `UPDATE auth_users SET failed_attempts=0, locked_until=NULL WHERE id=$1`, u.ID)
		return u.Name, nil
	}
	// Legacy tenant-account password fallback.
	var ownerName, hash string
	err = s.pg.QueryRow(ctx, `SELECT COALESCE(owner_name,''),password_hash FROM accounts WHERE email=$1`, email).
		Scan(&ownerName, &hash)
	if err == nil {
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
func (s *Store) SetOwnPassword(email, name, password string, now time.Time) error {
	email = normalizeEmail(email)
	if !validOwnPassword(password) {
		return errWeakPassword
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	if s.pg != nil {
		_, err := s.pg.Exec(context.Background(), `INSERT INTO auth_users(id,email,name,phone,password_hash,created_at)
			VALUES($1,$2,$3,'',$4,$5)
			ON CONFLICT(email) DO UPDATE SET password_hash=EXCLUDED.password_hash,
			failed_attempts=0, locked_until=NULL`,
			newID(), email, strings.TrimSpace(name), hash, now)
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.AuthUsers == nil {
		s.AuthUsers = map[string]*AuthUser{}
	}
	for _, u := range s.AuthUsers {
		if u.Email == email {
			u.PasswordHash = hash
			u.FailedAttempts = 0
			u.LockedUntil = nil
			return s.save()
		}
	}
	u := &AuthUser{ID: newID(), Email: email, Name: strings.TrimSpace(name),
		PasswordHash: hash, CreatedAt: now}
	s.AuthUsers[u.ID] = u
	return s.save()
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
	if ttl <= 0 {
		ttl = a.cfg.SessionTTL
	}
	if ttl <= 0 {
		ttl = 8 * time.Hour
	}
	expires := a.now().Add(ttl)
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	id := base64.RawURLEncoding.EncodeToString(raw)
	sess := &session{Subject: "own:" + email, Email: email, Name: name,
		MasterAdmin: IsMasterAdmin(email), ExpiresAt: expires, Durable: true}
	a.mu.Lock()
	a.sessions[id] = sess
	a.mu.Unlock()
	a.persistSession(id, sess)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: id, Path: "/", Domain: "." + TenantDomain,
		Expires: expires, MaxAge: int(ttl.Seconds()),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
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
			Name     string `json:"name"`
			Email    string `json:"email"`
			Phone    string `json:"phone"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid request"})
			return
		}
		u, err := s.RegisterAuthUser(in.Name, in.Email, in.Phone, in.Password, time.Now().UTC())
		if errors.Is(err, errAuthExists) {
			writeJSON(w, 409, map[string]string{"error": "An account with this email already exists. Please log in."})
			return
		}
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		sess, err := auth.createSession(w, u.Email, u.Name, 0)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not create session"})
			return
		}
		writeJSON(w, 201, sessionView(sess))
	}))
	mux.HandleFunc("POST /api/v1/auth/login", rateLimited(loginRL, func(w http.ResponseWriter, r *http.Request) {
		if !ownEnabled(w) {
			return
		}
		var in struct {
			Email    string `json:"email"`
			Password string `json:"password"`
			Remember bool   `json:"remember"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil ||
			in.Email == "" || in.Password == "" {
			writeJSON(w, 400, map[string]string{"error": "email and password are required"})
			return
		}
		name, err := s.AuthenticateOwn(in.Email, in.Password, time.Now().UTC())
		if errors.Is(err, errAuthLocked) {
			writeJSON(w, 429, map[string]string{"error": "Too many wrong attempts. Please wait 15 minutes and try again."})
			return
		}
		if err != nil {
			writeJSON(w, 401, map[string]string{"error": "Email or password is incorrect."})
			return
		}
		ttl := time.Duration(0)
		if in.Remember {
			ttl = 30 * 24 * time.Hour
		}
		sess, err := auth.createSession(w, normalizeEmail(in.Email), name, ttl)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not create session"})
			return
		}
		writeJSON(w, 200, sessionView(sess))
	}))
	// Migration: a session that arrived via Rektrs ID can set an own
	// password, after which the hosted login works for that email.
	mux.HandleFunc("POST /api/v1/auth/set-password", func(w http.ResponseWriter, r *http.Request) {
		sess := auth.sessionFromRequest(r)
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
		if err := s.SetOwnPassword(sess.Email, sess.Name, in.Password, time.Now().UTC()); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/v1/auth/mode", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"mode": auth.authMode()})
	})
}

// StoredSession is the durable form of a login session. Only the
// SHA-256 of the cookie value is stored, never the cookie itself.
type StoredSession struct {
	Email       string    `json:"email"`
	Name        string    `json:"name"`
	MasterAdmin bool      `json:"master_admin"`
	ExpiresAt   time.Time `json:"expires_at"`
}

func sessionIDHash(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func (a *authService) persistSession(id string, sess *session) {
	if a.store == nil {
		return
	}
	stored := &StoredSession{Email: sess.Email, Name: sess.Name,
		MasterAdmin: sess.MasterAdmin, ExpiresAt: sess.ExpiresAt}
	s := a.store
	if s.pg != nil {
		_, _ = s.pg.Exec(context.Background(), `INSERT INTO auth_sessions(id_hash,email,name,master_admin,expires_at)
			VALUES($1,$2,$3,$4,$5) ON CONFLICT(id_hash) DO UPDATE SET expires_at=EXCLUDED.expires_at`,
			sessionIDHash(id), stored.Email, stored.Name, stored.MasterAdmin, stored.ExpiresAt)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Sessions == nil {
		s.Sessions = map[string]*StoredSession{}
	}
	s.Sessions[sessionIDHash(id)] = stored
	_ = s.save()
}

func (a *authService) loadStoredSession(id string) *session {
	if a.store == nil {
		return nil
	}
	s := a.store
	var stored *StoredSession
	if s.pg != nil {
		st := &StoredSession{}
		err := s.pg.QueryRow(context.Background(), `SELECT email,name,master_admin,expires_at
			FROM auth_sessions WHERE id_hash=$1`, sessionIDHash(id)).
			Scan(&st.Email, &st.Name, &st.MasterAdmin, &st.ExpiresAt)
		if err != nil {
			return nil
		}
		stored = st
	} else {
		s.mu.Lock()
		stored = s.Sessions[sessionIDHash(id)]
		s.mu.Unlock()
	}
	if stored == nil || a.now().After(stored.ExpiresAt) {
		if stored != nil {
			a.deleteStoredSession(id)
		}
		return nil
	}
	return &session{Subject: "own:" + stored.Email, Email: stored.Email, Name: stored.Name,
		MasterAdmin: stored.MasterAdmin, ExpiresAt: stored.ExpiresAt, Durable: true}
}

func (a *authService) deleteStoredSession(id string) {
	if a.store == nil {
		return
	}
	s := a.store
	if s.pg != nil {
		_, _ = s.pg.Exec(context.Background(), `DELETE FROM auth_sessions WHERE id_hash=$1`, sessionIDHash(id))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.Sessions, sessionIDHash(id))
	_ = s.save()
}
