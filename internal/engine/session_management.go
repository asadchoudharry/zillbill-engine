package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const sessionLastSeenInterval = 5 * time.Minute

type CustomerProfile struct {
	Email         string    `json:"email"`
	DisplayName   string    `json:"display_name"`
	Phone         string    `json:"phone"`
	EmailVerified bool      `json:"email_verified"`
	HasPassword   bool      `json:"has_password"`
	Provider      string    `json:"provider"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type ManagedCustomerSession struct {
	ID         string    `json:"id"`
	Device     string    `json:"device"`
	Current    bool      `json:"current"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type CustomerSecurityEvent struct {
	Action    string    `json:"action"`
	Outcome   string    `json:"outcome"`
	CreatedAt time.Time `json:"created_at"`
}

var (
	errProfileInvalid            = errors.New("enter a valid name and phone number")
	errPasswordNotSet            = errors.New("a Zill Bill password has not been set for this account")
	errCurrentPassword           = errors.New("current password is incorrect")
	errManagedSessionNotFound    = errors.New("active session not found")
	errCurrentSessionUnavailable = errors.New("current session identity unavailable")
	phoneProfilePattern          = regexp.MustCompile(`^\+?[0-9().\s-]{7,25}$`)
)

func validateCustomerProfile(name, phone string) (string, string, error) {
	name = strings.TrimSpace(name)
	phone = strings.TrimSpace(phone)
	if name == "" || utf8.RuneCountInString(name) > 160 || strings.ContainsAny(name, "\r\n\x00") {
		return "", "", errProfileInvalid
	}
	if phone != "" {
		if !phoneProfilePattern.MatchString(phone) {
			return "", "", errProfileInvalid
		}
		digits := 0
		for _, r := range phone {
			if r >= '0' && r <= '9' {
				digits++
			}
		}
		if digits < 7 || digits > 15 {
			return "", "", errProfileInvalid
		}
	}
	return name, phone, nil
}

// Store only a short browser/device label; never retain the raw User-Agent or client IP.
func requestDeviceLabel(r *http.Request) string {
	if r == nil || r.UserAgent() == "" {
		return "Unknown device"
	}
	ua := r.UserAgent()
	browser := "Browser"
	switch {
	case strings.Contains(ua, "Edg/"):
		browser = "Edge"
	case strings.Contains(ua, "Firefox/"):
		browser = "Firefox"
	case strings.Contains(ua, "Chrome/"):
		browser = "Chrome"
	case strings.Contains(ua, "Safari/"):
		browser = "Safari"
	}
	platform := "Unknown OS"
	switch {
	case strings.Contains(ua, "iPhone"):
		platform = "iPhone"
	case strings.Contains(ua, "iPad"):
		platform = "iPad"
	case strings.Contains(ua, "Android"):
		platform = "Android"
	case strings.Contains(ua, "Windows"):
		platform = "Windows"
	case strings.Contains(ua, "Mac OS X"):
		platform = "macOS"
	case strings.Contains(ua, "Linux"):
		platform = "Linux"
	}
	return browser + " on " + platform
}

func legacySessionPublicID(idHash string) string {
	if len(idHash) > 24 {
		return idHash[:24]
	}
	return idHash
}

func (a *authService) touchStoredSession(id string, now time.Time) error {
	if a.store == nil || strings.TrimSpace(id) == "" {
		return errAuthStoreUnavailable
	}
	key := sessionIDHash(id)
	if a.store.pg != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tag, err := a.store.pg.Exec(ctx,
			`UPDATE auth_sessions SET last_seen_at=GREATEST(last_seen_at,$2) WHERE id_hash=$1`, key, now.UTC())
		if err != nil {
			return errAuthStoreUnavailable
		}
		if tag.RowsAffected() == 0 {
			return errManagedSessionNotFound
		}
		return nil
	}
	s := a.store
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, exists := s.Sessions[key]
	if !exists {
		return errManagedSessionNotFound
	}
	if stored == nil {
		return errAuthStoreUnavailable
	}
	old := stored.LastSeenAt
	updated := now.UTC()
	if !updated.After(old) {
		return nil
	}
	stored.LastSeenAt = updated
	if err := s.save(); err != nil {
		stored.LastSeenAt = old
		return errAuthStoreUnavailable
	}
	return nil
}

func (s *Store) readCustomerProfile(ctx context.Context, email, fallbackName string, now time.Time) (CustomerProfile, error) {
	email = normalizeEmail(email)
	p := CustomerProfile{Email: email, DisplayName: fallbackName, UpdatedAt: now.UTC()}
	if ctx == nil || ctx.Err() != nil {
		return p, errCustomerStoreUnavailable
	}
	if s.pg != nil {
		tx, err := s.pg.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return p, errCustomerStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		account, err := customerAccountByEmailQuery(ctx, tx, email)
		if err != nil {
			return p, err
		}
		if _, _, err := authIdentityQuery(ctx, tx, email); err != nil {
			return p, err
		}
		accountID := ""
		if account != nil {
			accountID = account.ID
		}
		err = tx.QueryRow(ctx, `SELECT COALESCE(NULLIF(p.display_name,''),NULLIF(u.name,''),NULLIF(a.owner_name,''),$2),
			COALESCE(NULLIF(p.phone,''),u.phone,''),
			COALESCE(p.updated_at,u.created_at,a.created_at,$3)
			FROM (SELECT $1::text AS email) e
			LEFT JOIN customer_profiles p ON p.email=e.email
			LEFT JOIN auth_users u ON lower(u.email)=e.email
			LEFT JOIN accounts a ON a.id=$4`, email, fallbackName, now.UTC(), accountID).
			Scan(&p.DisplayName, &p.Phone, &p.UpdatedAt)
		if err != nil || ctx.Err() != nil {
			return p, errCustomerStoreUnavailable
		}
		if err := tx.Commit(ctx); err != nil {
			return p, errCustomerStoreUnavailable
		}
		return p, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	account, err := customerAccountByEmailJSONLocked(s, email)
	if err != nil {
		return p, err
	}
	if saved, exists := s.CustomerProfiles[email]; exists {
		if saved == nil {
			return p, errCustomerStoreUnavailable
		}
		p.DisplayName, p.Phone, p.UpdatedAt = saved.DisplayName, saved.Phone, saved.UpdatedAt
		return p, nil
	}
	var matchedUser *AuthUser
	for _, u := range s.AuthUsers {
		if u == nil {
			return p, errCustomerStoreUnavailable
		}
		if normalizeEmail(u.Email) != email {
			continue
		}
		if matchedUser != nil {
			return p, errCustomerStoreUnavailable
		}
		copy := *u
		matchedUser = &copy
	}
	if matchedUser != nil {
		p.DisplayName, p.Phone, p.UpdatedAt = matchedUser.Name, matchedUser.Phone, matchedUser.CreatedAt
	}
	if account != nil {
		if account.OwnerName != "" {
			p.DisplayName = account.OwnerName
		}
		if p.UpdatedAt.IsZero() {
			p.UpdatedAt = account.CreatedAt
		}
	}
	return p, nil
}

func (s *Store) updateCustomerProfile(ctx context.Context, email, name, phone string, now time.Time) (CustomerProfile, error) {
	email = normalizeEmail(email)
	name, phone, err := validateCustomerProfile(name, phone)
	if err != nil {
		return CustomerProfile{}, err
	}
	if s.pg != nil {
		tx, err := s.pg.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			return CustomerProfile{}, errCustomerStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := customerAccountByEmailQuery(ctx, tx, email); err != nil {
			return CustomerProfile{}, errCustomerStoreUnavailable
		}
		if _, _, err := authIdentityQuery(ctx, tx, email); err != nil {
			return CustomerProfile{}, errCustomerStoreUnavailable
		}
		_, err = tx.Exec(ctx, `INSERT INTO customer_profiles(email,display_name,phone,updated_at)
			VALUES($1,$2,$3,$4) ON CONFLICT(email) DO UPDATE SET
			display_name=EXCLUDED.display_name,phone=EXCLUDED.phone,updated_at=EXCLUDED.updated_at`,
			email, name, phone, now.UTC())
		if err != nil {
			return CustomerProfile{}, errCustomerStoreUnavailable
		}
		if _, err = tx.Exec(ctx, `UPDATE auth_users SET name=$2,phone=$3 WHERE lower(email)=$1`, email, name, phone); err != nil {
			return CustomerProfile{}, errCustomerStoreUnavailable
		}
		if _, err = tx.Exec(ctx, `UPDATE accounts SET owner_name=$2 WHERE lower(email)=$1`, email, name); err != nil {
			return CustomerProfile{}, errCustomerStoreUnavailable
		}
		if _, err = tx.Exec(ctx, `UPDATE auth_sessions SET name=$2 WHERE lower(email)=$1`, email, name); err != nil {
			return CustomerProfile{}, errCustomerStoreUnavailable
		}
		if err = tx.Commit(ctx); err != nil {
			return CustomerProfile{}, errCustomerStoreUnavailable
		}
		return CustomerProfile{Email: email, DisplayName: name, Phone: phone, UpdatedAt: now.UTC()}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := customerAccountByEmailJSONLocked(s, email); err != nil {
		return CustomerProfile{}, err
	}
	if old, exists := s.CustomerProfiles[email]; exists && old == nil {
		return CustomerProfile{}, errCustomerStoreUnavailable
	}
	matchedUsers := 0
	for _, user := range s.AuthUsers {
		if user == nil {
			return CustomerProfile{}, errCustomerStoreUnavailable
		}
		if normalizeEmail(user.Email) == email {
			matchedUsers++
			if matchedUsers > 1 {
				return CustomerProfile{}, errCustomerStoreUnavailable
			}
		}
	}
	for _, stored := range s.Sessions {
		if stored == nil {
			return CustomerProfile{}, errCustomerStoreUnavailable
		}
	}
	if s.CustomerProfiles == nil {
		s.CustomerProfiles = map[string]*CustomerProfile{}
	}
	oldProfile, hadProfile := s.CustomerProfiles[email]
	type userSnapshot struct {
		id     string
		target *AuthUser
		value  AuthUser
	}
	users := []userSnapshot{}
	for id, u := range s.AuthUsers {
		if normalizeEmail(u.Email) == email {
			users = append(users, userSnapshot{id: id, target: u, value: *u})
			u.Name, u.Phone = name, phone
		}
	}
	type accountSnapshot struct {
		id   string
		name string
	}
	accounts := []accountSnapshot{}
	for id, a := range s.Accounts {
		if strings.EqualFold(a.Email, email) {
			accounts = append(accounts, accountSnapshot{id, a.OwnerName})
			a.OwnerName = name
		}
	}
	type sessionSnapshot struct {
		key    string
		target *StoredSession
		value  StoredSession
	}
	sessions := []sessionSnapshot{}
	for key, v := range s.Sessions {
		if normalizeEmail(v.Email) == email {
			sessions = append(sessions, sessionSnapshot{key: key, target: v, value: *v})
			v.Name = name
		}
	}
	s.CustomerProfiles[email] = &CustomerProfile{Email: email, DisplayName: name, Phone: phone, UpdatedAt: now.UTC()}
	if err := s.save(); err != nil {
		if hadProfile {
			s.CustomerProfiles[email] = oldProfile
		} else {
			delete(s.CustomerProfiles, email)
		}
		for _, v := range users {
			*v.target = v.value
			s.AuthUsers[v.id] = v.target
		}
		for _, v := range accounts {
			s.Accounts[v.id].OwnerName = v.name
		}
		for _, v := range sessions {
			*v.target = v.value
			s.Sessions[v.key] = v.target
		}
		return CustomerProfile{}, errCustomerStoreUnavailable
	}
	return *s.CustomerProfiles[email], nil
}

func (s *Store) listManagedSessions(ctx context.Context, email, currentHash string, now time.Time) ([]ManagedCustomerSession, error) {
	email = normalizeEmail(email)
	out := []ManagedCustomerSession{}
	if s == nil || ctx == nil || ctx.Err() != nil {
		return nil, errAuthStoreUnavailable
	}
	if s.pg != nil {
		if ctx == nil {
			return nil, errAuthStoreUnavailable
		}
		rows, err := s.pg.Query(ctx, `SELECT session_id,device_label,created_at,last_seen_at,expires_at,id_hash
			FROM auth_sessions WHERE lower(btrim(email))=$1 AND expires_at>$2
			ORDER BY last_seen_at DESC,created_at DESC,id_hash DESC`, email, now.UTC())
		if err != nil {
			return nil, errAuthStoreUnavailable
		}
		defer rows.Close()
		for rows.Next() {
			var item ManagedCustomerSession
			var idHash string
			if err := rows.Scan(&item.ID, &item.Device, &item.CreatedAt, &item.LastSeenAt, &item.ExpiresAt, &idHash); err != nil {
				return nil, errAuthStoreUnavailable
			}
			item.Current = idHash == currentHash
			out = append(out, item)
		}
		if err := rows.Err(); err != nil {
			return nil, errAuthStoreUnavailable
		}
		return out, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, stored := range s.Sessions {
		if stored == nil {
			return nil, errAuthStoreUnavailable
		}
		if normalizeEmail(stored.Email) != email || !now.Before(stored.ExpiresAt) {
			continue
		}
		id := stored.SessionID
		if id == "" {
			id = legacySessionPublicID(key)
		}
		created, last := stored.CreatedAt, stored.LastSeenAt
		if created.IsZero() {
			created = stored.ExpiresAt.Add(-8 * time.Hour)
		}
		if last.IsZero() {
			last = created
		}
		device := stored.DeviceLabel
		if device == "" {
			device = "Previously signed-in device"
		}
		out = append(out, ManagedCustomerSession{ID: id, Device: device, Current: key == currentHash, CreatedAt: created, LastSeenAt: last, ExpiresAt: stored.ExpiresAt})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastSeenAt.Equal(out[j].LastSeenAt) {
			return out[i].ID > out[j].ID
		}
		return out[i].LastSeenAt.After(out[j].LastSeenAt)
	})
	return out, nil
}

func (s *Store) revokeManagedSession(ctx context.Context, email, id string) (bool, error) {
	email = normalizeEmail(email)
	if s == nil || ctx == nil || ctx.Err() != nil || strings.TrimSpace(id) == "" {
		return false, errAuthStoreUnavailable
	}
	if s.pg != nil {
		tx, err := s.pg.Begin(ctx)
		if err != nil {
			return false, errAuthStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1)::bigint)`, email); err != nil {
			return false, errAuthStoreUnavailable
		}
		var hash string
		err = tx.QueryRow(ctx, `DELETE FROM auth_sessions WHERE lower(btrim(email))=$1 AND session_id=$2 RETURNING id_hash`, email, id).Scan(&hash)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, errManagedSessionNotFound
		}
		if err != nil || hash == "" {
			return false, errAuthStoreUnavailable
		}
		if err := tx.Commit(ctx); err != nil {
			return false, errAuthStoreUnavailable
		}
		return true, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, stored := range s.Sessions {
		if stored == nil {
			return false, errAuthStoreUnavailable
		}
		if normalizeEmail(stored.Email) != email {
			continue
		}
		publicID := stored.SessionID
		if publicID == "" {
			publicID = legacySessionPublicID(key)
		}
		if publicID == id {
			previous := stored
			delete(s.Sessions, key)
			if err := s.save(); err != nil {
				s.Sessions[key] = previous
				return false, errAuthStoreUnavailable
			}
			return true, nil
		}
	}
	return false, errManagedSessionNotFound
}

func (s *Store) revokeOtherManagedSessions(ctx context.Context, email, currentHash string) (int64, error) {
	email = normalizeEmail(email)
	if currentHash == "" {
		return 0, errCurrentSessionUnavailable
	}
	if s == nil || ctx == nil || ctx.Err() != nil {
		return 0, errAuthStoreUnavailable
	}
	if s.pg != nil {
		if ctx == nil {
			return 0, errAuthStoreUnavailable
		}
		tx, err := s.pg.Begin(ctx)
		if err != nil {
			return 0, errAuthStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		// Match persistSession's account-scoped lock so a concurrent login
		// cannot race the bulk-revoke DELETE and escape its serialization order.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1)::bigint)`, email); err != nil {
			return 0, errAuthStoreUnavailable
		}
		var exists int
		err = tx.QueryRow(ctx, `SELECT 1 FROM auth_sessions WHERE lower(btrim(email))=$1 AND id_hash=$2 FOR UPDATE`, email, currentHash).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, errCurrentSessionUnavailable
		}
		if err != nil {
			return 0, errAuthStoreUnavailable
		}
		tag, err := tx.Exec(ctx, `DELETE FROM auth_sessions WHERE lower(btrim(email))=$1 AND id_hash<>$2`, email, currentHash)
		if err != nil {
			return 0, errAuthStoreUnavailable
		}
		if err = tx.Commit(ctx); err != nil {
			return 0, errAuthStoreUnavailable
		}
		return tag.RowsAffected(), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, exists := s.Sessions[currentHash]
	if !exists {
		return 0, errCurrentSessionUnavailable
	}
	if current == nil {
		return 0, errAuthStoreUnavailable
	}
	if normalizeEmail(current.Email) != email {
		return 0, errCurrentSessionUnavailable
	}
	// Validate the complete JSON snapshot before mutating any record. A nil
	// entry means the backing store is corrupt; do not partially revoke other
	// sessions and then return an error.
	for _, stored := range s.Sessions {
		if stored == nil {
			return 0, errAuthStoreUnavailable
		}
	}
	removed := map[string]*StoredSession{}
	for key, stored := range s.Sessions {
		if normalizeEmail(stored.Email) == email && key != currentHash {
			removed[key] = stored
			delete(s.Sessions, key)
		}
	}
	if err := s.save(); err != nil {
		for k, v := range removed {
			s.Sessions[k] = v
		}
		return 0, errAuthStoreUnavailable
	}
	return int64(len(removed)), nil
}

func (s *Store) changeCustomerPassword(ctx context.Context, email, currentPassword, newPassword, currentHash string, now time.Time) (int64, error) {
	email = normalizeEmail(email)
	if s == nil || ctx == nil || ctx.Err() != nil {
		return 0, errAuthStoreUnavailable
	}
	if currentHash == "" {
		return 0, errCurrentSessionUnavailable
	}
	if !validOwnPassword(newPassword) {
		return 0, errWeakPassword
	}
	newHash, err := hashPassword(newPassword)
	if err != nil {
		return 0, err
	}
	if s.pg != nil {
		tx, err := s.pg.Begin(ctx)
		if err != nil {
			return 0, errAuthStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1)::bigint)`, email); err != nil {
			return 0, errAuthStoreUnavailable
		}
		var currentSession int
		err = tx.QueryRow(ctx, `SELECT 1 FROM auth_sessions WHERE lower(btrim(email))=$1 AND id_hash=$2 FOR UPDATE`, email, currentHash).Scan(&currentSession)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, errCurrentSessionUnavailable
		}
		if err != nil {
			return 0, errAuthStoreUnavailable
		}
		var identityCount int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM auth_users WHERE lower(btrim(email))=$1`, email).Scan(&identityCount); err != nil {
			return 0, errAuthStoreUnavailable
		}
		if identityCount == 0 {
			return 0, errPasswordNotSet
		}
		// JSON storage rejects ambiguous normalized identities. Apply the same
		// fail-closed rule to legacy PostgreSQL rows whose raw UNIQUE email
		// values differ only by case or surrounding whitespace.
		if identityCount != 1 {
			return 0, errAuthStoreUnavailable
		}
		var existing string
		err = tx.QueryRow(ctx, `SELECT password_hash FROM auth_users WHERE lower(btrim(email))=$1 FOR UPDATE`, email).Scan(&existing)
		if err != nil {
			return 0, errAuthStoreUnavailable
		}
		if existing == "" {
			return 0, errPasswordNotSet
		}
		if ok, _ := verifyPassword(existing, currentPassword); !ok {
			return 0, errCurrentPassword
		}
		if _, err = tx.Exec(ctx, `UPDATE auth_users SET password_hash=$2,failed_attempts=0,locked_until=NULL WHERE lower(btrim(email))=$1`, email, newHash); err != nil {
			return 0, errAuthStoreUnavailable
		}
		tag, err := tx.Exec(ctx, `DELETE FROM auth_sessions WHERE lower(btrim(email))=$1 AND id_hash<>$2`, email, currentHash)
		if err != nil {
			return 0, errAuthStoreUnavailable
		}
		if err = tx.Commit(ctx); err != nil {
			return 0, errAuthStoreUnavailable
		}
		return tag.RowsAffected(), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, exists := s.Sessions[currentHash]
	if !exists {
		return 0, errCurrentSessionUnavailable
	}
	if current == nil {
		return 0, errAuthStoreUnavailable
	}
	if normalizeEmail(current.Email) != email {
		return 0, errCurrentSessionUnavailable
	}
	var user *AuthUser
	for _, u := range s.AuthUsers {
		if u == nil {
			return 0, errAuthStoreUnavailable
		}
		if normalizeEmail(u.Email) == email {
			if user != nil {
				return 0, errAuthStoreUnavailable
			}
			user = u
		}
	}
	if user == nil || user.PasswordHash == "" {
		return 0, errPasswordNotSet
	}
	if ok, _ := verifyPassword(user.PasswordHash, currentPassword); !ok {
		return 0, errCurrentPassword
	}
	// Validate every session before mutating either the identity or the map.
	// Map iteration order is unspecified: discovering a corrupt record after
	// deleting another session must never leave a partial password transition.
	for _, v := range s.Sessions {
		if v == nil {
			return 0, errAuthStoreUnavailable
		}
	}
	old := *user
	removed := map[string]*StoredSession{}
	user.PasswordHash = newHash
	user.FailedAttempts = 0
	user.LockedUntil = nil
	for key, v := range s.Sessions {
		if normalizeEmail(v.Email) == email && key != currentHash {
			removed[key] = v
			delete(s.Sessions, key)
		}
	}
	if err := s.save(); err != nil {
		*user = old
		for k, v := range removed {
			s.Sessions[k] = v
		}
		return 0, errAuthStoreUnavailable
	}
	return int64(len(removed)), nil
}

var securityEventActions = []string{"login", "logout", "reset", "reset_request", "verify", "verify_email", "set_password", "password_change", "profile_update", "session_revoked", "sessions_revoked", "lockout"}

func (s *Store) listCustomerSecurityEvents(ctx context.Context, email string, limit int) ([]CustomerSecurityEvent, error) {
	email = normalizeEmail(email)
	out := []CustomerSecurityEvent{}
	if s.pg != nil {
		rows, err := s.pg.Query(ctx, `SELECT action,outcome,created_at FROM auth_audit
			WHERE email=$1 AND action=ANY($2::text[])
			ORDER BY created_at DESC,id DESC LIMIT $3`, email, securityEventActions, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var event CustomerSecurityEvent
			if err := rows.Scan(&event.Action, &event.Outcome, &event.CreatedAt); err != nil {
				return nil, err
			}
			out = append(out, event)
		}
		return out, rows.Err()
	}
	s.mu.Lock()
	events := append([]AuthAuditEvent(nil), s.AuthAudit...)
	s.mu.Unlock()
	allowed := map[string]bool{}
	for _, action := range securityEventActions {
		allowed[action] = true
	}
	for _, event := range events {
		if event.Email == email && allowed[event.Action] {
			out = append(out, CustomerSecurityEvent{Action: event.Action, Outcome: event.Outcome, CreatedAt: event.CreatedAt})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func accountManagementError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errProfileInvalid), errors.Is(err, errWeakPassword):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case errors.Is(err, errCurrentPassword):
		writeJSON(w, 401, map[string]string{"error": err.Error()})
	case errors.Is(err, errPasswordNotSet):
		writeJSON(w, 409, map[string]string{"error": "Set a Zill Bill password first."})
	case errors.Is(err, errManagedSessionNotFound):
		writeJSON(w, 404, map[string]string{"error": "Active session not found."})
	default:
		writeJSON(w, 503, map[string]string{"error": "Account management service unavailable. Please retry."})
	}
}

func registerCustomerAccountRoutes(mux *http.ServeMux, s *Store, auth *authService) {
	require := func(next func(http.ResponseWriter, *http.Request, *session)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			sess, lookupErr := auth.sessionFromRequestResult(r)
			if errors.Is(lookupErr, errAuthStoreUnavailable) {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Session service unavailable. Please retry."})
				return
			}
			if sess == nil {
				writeJSON(w, 401, map[string]string{"error": "Login required"})
				return
			}
			next(w, r, sess)
		}
	}
	profileRL := newRateLimiter(10, time.Hour)
	passwordRL := newRateLimiter(5, time.Hour)
	sessionRL := newRateLimiter(10, time.Hour)
	mux.HandleFunc("GET /api/v1/customer/profile", require(func(w http.ResponseWriter, r *http.Request, sess *session) {
		p, err := s.readCustomerProfile(r.Context(), sess.Email, sess.Name, auth.now())
		if err != nil {
			accountManagementError(w, err)
			return
		}
		has, verified, err := s.authIdentity(r.Context(), sess.Email)
		if err != nil {
			accountManagementError(w, err)
			return
		}
		p.HasPassword = has
		p.EmailVerified = verified || !strings.HasPrefix(sess.Subject, "own:")
		if strings.HasPrefix(sess.Subject, "own:") {
			p.Provider = "zillbill"
		} else {
			p.Provider = "rektrs_id"
		}
		writeJSON(w, 200, map[string]any{"profile": p})
	}))
	mux.HandleFunc("PUT /api/v1/customer/profile", require(func(w http.ResponseWriter, r *http.Request, sess *session) {
		if !profileRL.allow(sess.Email) {
			writeJSON(w, 429, map[string]string{"error": "Too many profile changes. Please try again later."})
			return
		}
		var in struct {
			Name  string `json:"display_name"`
			Phone string `json:"phone"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&in) != nil {
			writeJSON(w, 400, map[string]string{"error": "Invalid profile request."})
			return
		}
		p, err := s.updateCustomerProfile(r.Context(), sess.Email, in.Name, in.Phone, auth.now())
		if err != nil {
			accountManagementError(w, err)
			return
		}
		sess.Name = p.DisplayName
		s.auditAuthBestEffort(sess.Email, "profile_update", "success", auth.now())
		has, verified, err := s.authIdentity(r.Context(), sess.Email)
		if err != nil {
			accountManagementError(w, err)
			return
		}
		p.HasPassword = has
		p.EmailVerified = verified || !strings.HasPrefix(sess.Subject, "own:")
		if strings.HasPrefix(sess.Subject, "own:") {
			p.Provider = "zillbill"
		} else {
			p.Provider = "rektrs_id"
		}
		writeJSON(w, 200, map[string]any{"profile": p})
	}))
	mux.HandleFunc("GET /api/v1/customer/sessions", require(func(w http.ResponseWriter, r *http.Request, sess *session) {
		items, err := s.listManagedSessions(r.Context(), sess.Email, sess.IDHash, auth.now())
		if err != nil {
			accountManagementError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"sessions": items})
	}))
	mux.HandleFunc("DELETE /api/v1/customer/sessions", require(func(w http.ResponseWriter, r *http.Request, sess *session) {
		if !sessionRL.allow(sess.Email) {
			writeJSON(w, 429, map[string]string{"error": "Too many session changes. Please try again later."})
			return
		}
		count, err := s.revokeOtherManagedSessions(r.Context(), sess.Email, sess.IDHash)
		if err != nil {
			accountManagementError(w, err)
			return
		}
		s.auditAuthBestEffort(sess.Email, "sessions_revoked", strconv.FormatInt(count, 10), auth.now())
		writeJSON(w, 200, map[string]any{"revoked": count, "current_session_preserved": true})
	}))
	mux.HandleFunc("DELETE /api/v1/customer/sessions/{id}", require(func(w http.ResponseWriter, r *http.Request, sess *session) {
		if !sessionRL.allow(sess.Email) {
			writeJSON(w, 429, map[string]string{"error": "Too many session changes. Please try again later."})
			return
		}
		id := r.PathValue("id")
		current := id == sess.SessionID
		_, err := s.revokeManagedSession(r.Context(), sess.Email, id)
		if err != nil {
			accountManagementError(w, err)
			return
		}
		s.auditAuthBestEffort(sess.Email, "session_revoked", "success", auth.now())
		if current {
			clearSessionCookies(w)
		}
		writeJSON(w, 200, map[string]any{"revoked": true, "current_session_revoked": current})
	}))
	mux.HandleFunc("POST /api/v1/customer/password/change", require(func(w http.ResponseWriter, r *http.Request, sess *session) {
		if !passwordRL.allow(sess.Email) {
			writeJSON(w, 429, map[string]string{"error": "Too many password changes. Please try again later."})
			return
		}
		var in struct {
			CurrentPassword string `json:"current_password"`
			NewPassword     string `json:"new_password"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in) != nil {
			writeJSON(w, 400, map[string]string{"error": "Invalid password request."})
			return
		}
		count, err := s.changeCustomerPassword(r.Context(), sess.Email, in.CurrentPassword, in.NewPassword, sess.IDHash, auth.now())
		if err != nil {
			if errors.Is(err, errCurrentPassword) {
				s.auditAuthBestEffort(sess.Email, "password_change", "rejected", auth.now())
			}
			accountManagementError(w, err)
			return
		}
		s.auditAuthBestEffort(sess.Email, "password_change", "success", auth.now())
		writeJSON(w, 200, map[string]any{"ok": true, "other_sessions_revoked": count})
	}))
	mux.HandleFunc("GET /api/v1/customer/security-events", require(func(w http.ResponseWriter, r *http.Request, sess *session) {
		limit := 25
		if raw := r.URL.Query().Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > 50 {
				writeJSON(w, 400, map[string]string{"error": "Invalid limit"})
				return
			}
			limit = n
		}
		items, err := s.listCustomerSecurityEvents(r.Context(), sess.Email, limit)
		if err != nil {
			accountManagementError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"events": items})
	}))
}
