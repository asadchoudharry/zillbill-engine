package engine

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	PackagePricePaisa = 1200000 // Rs 12,000/mo single branch, unlimited users
	SendqonAddonPaisa = 300000  // Rs 3,000/mo
	TrialDays         = 3
	MasterAdminEmail  = "asadchoudhary@rektrs.com"
)

// Account is the persisted record. PasswordHash must survive restarts, so it
// is written to the store file (0600) — but it must NEVER reach an API
// response. Handlers serialize Account.Public(), never Account itself.
type Account struct {
	ID           string    `json:"id"`
	Email        string    `json:"email"`
	Restaurant   string    `json:"restaurant_name"`
	Slug         string    `json:"slug"`
	PasswordHash string    `json:"password_hash"`
	CreatedAt    time.Time `json:"created_at"`
}

// AccountView is the only account shape allowed in API responses.
type AccountView struct {
	ID         string    `json:"id"`
	Email      string    `json:"email"`
	Restaurant string    `json:"restaurant_name"`
	Slug       string    `json:"slug"`
	CreatedAt  time.Time `json:"created_at"`
}

func (a *Account) Public() AccountView {
	return AccountView{ID: a.ID, Email: a.Email, Restaurant: a.Restaurant, Slug: a.Slug, CreatedAt: a.CreatedAt}
}

type Subscription struct {
	ID               string    `json:"id"`
	AccountID        string    `json:"account_id"`
	Status           string    `json:"status"` // trial | active | expired | suspended
	SendqonAddon     bool      `json:"sendqon_addon"`
	MonthlyPaisa     int64     `json:"monthly_paisa"`
	TrialEndsAt      time.Time `json:"trial_ends_at"`
	CurrentPeriodEnd time.Time `json:"current_period_end"`
}

type Invoice struct {
	ID          string     `json:"id"`
	AccountID   string     `json:"account_id"`
	AmountPaisa int64      `json:"amount_paisa"`
	Status      string     `json:"status"` // unpaid | paid | void
	CreatedAt   time.Time  `json:"created_at"`
	PaidAt      *time.Time `json:"paid_at,omitempty"`
}

type Tenant struct {
	ID        string `json:"id"`
	AccountID string `json:"account_id"`
	Slug      string `json:"slug"`
	Status    string `json:"status"` // provisioned | suspended
	Branch    string `json:"branch_name"`
}

// DemoRequest is a Book-a-Demo lead from the public landing form.
type DemoRequest struct {
	ID             string    `json:"id"`
	FullName       string    `json:"full_name"`
	BusinessEmail  string    `json:"business_email"`
	Phone          string    `json:"phone"`
	RestaurantName string    `json:"restaurant_name"`
	BusinessType   string    `json:"business_type"`
	Locations      int       `json:"locations"`
	Country        string    `json:"country"`
	Message        string    `json:"message,omitempty"`
	Status         string    `json:"status"` // new | contacted | closed
	CreatedAt      time.Time `json:"created_at"`
}

type Store struct {
	mu           sync.Mutex
	path         string
	pg           pgPool                   // non-nil => Postgres-backed (postgres.go); nil => JSON/dev store
	Accounts     map[string]*Account      `json:"accounts"`
	Subs         map[string]*Subscription `json:"subscriptions"`
	Invoices     map[string]*Invoice      `json:"invoices"`
	Tenants      map[string]*Tenant       `json:"tenants"`
	DemoRequests map[string]*DemoRequest  `json:"demo_requests"`
}

func NewStore(path string) (*Store, error) {
	s := &Store{path: path, Accounts: map[string]*Account{}, Subs: map[string]*Subscription{}, Invoices: map[string]*Invoice{}, Tenants: map[string]*Tenant{}, DemoRequests: map[string]*DemoRequest{}}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(b, s); err != nil {
				return nil, err
			}
			if s.Accounts == nil {
				s.Accounts = map[string]*Account{}
			}
			if s.Subs == nil {
				s.Subs = map[string]*Subscription{}
			}
			if s.Invoices == nil {
				s.Invoices = map[string]*Invoice{}
			}
			if s.Tenants == nil {
				s.Tenants = map[string]*Tenant{}
			}
			if s.DemoRequests == nil {
				s.DemoRequests = map[string]*DemoRequest{}
			}
		}
	}
	return s, nil
}

func (s *Store) save() error {
	if s.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func Slugify(name string) string {
	s := slugRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-")
	return strings.Trim(s, "-")
}

// Password hashing: PBKDF2-HMAC-SHA256 (Go stdlib crypto/pbkdf2), per-password
// random salt, OWASP-recommended iteration count. Stored format:
// pbkdf2-sha256$<iterations>$<salt hex>$<key hex>
const pbkdf2Iterations = 600000

func hashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Iterations, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iterations, hex.EncodeToString(salt), hex.EncodeToString(key)), nil
}

// verifyPassword reports whether pw matches the stored hash, and whether the
// stored hash is a legacy unsalted sha256 that should be upgraded on login.
func verifyPassword(stored, pw string) (ok bool, legacy bool) {
	if strings.HasPrefix(stored, "pbkdf2-sha256$") {
		parts := strings.Split(stored, "$")
		if len(parts) != 4 {
			return false, false
		}
		iter, err := strconv.Atoi(parts[1])
		if err != nil || iter <= 0 {
			return false, false
		}
		salt, err1 := hex.DecodeString(parts[2])
		want, err2 := hex.DecodeString(parts[3])
		if err1 != nil || err2 != nil || len(want) == 0 {
			return false, false
		}
		key, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
		if err != nil {
			return false, false
		}
		return subtle.ConstantTimeCompare(key, want) == 1, false
	}
	// Legacy format from ZB-1 first cut: hex(sha256("zillbill:" + pw)).
	// It never persisted to disk, but accept + upgrade if ever encountered.
	h := sha256.Sum256([]byte("zillbill:" + pw))
	legacyHash := hex.EncodeToString(h[:])
	return subtle.ConstantTimeCompare([]byte(legacyHash), []byte(stored)) == 1, true
}

// Signup creates account + 3-day trial subscription + provisioned tenant +
// first invoice (launch before payment verification, Operqon pattern).
func (s *Store) Signup(email, password, restaurant string, sendqon bool, now time.Time) (*Account, *Subscription, *Tenant, *Invoice, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if !strings.Contains(email, "@") || len(password) < 8 || strings.TrimSpace(restaurant) == "" {
		return nil, nil, nil, nil, errors.New("email, password (min 8) and restaurant name required")
	}
	if s.pg != nil {
		return s.signupPG(email, password, restaurant, sendqon, now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.Accounts {
		if a.Email == email {
			return nil, nil, nil, nil, errors.New("account already exists")
		}
	}
	slug := Slugify(restaurant)
	if slug == "" {
		return nil, nil, nil, nil, errors.New("invalid restaurant name")
	}
	base := slug
	for i := 2; ; i++ {
		taken := false
		for _, t := range s.Tenants {
			if t.Slug == slug {
				taken = true
			}
		}
		if !taken {
			break
		}
		slug = fmt.Sprintf("%s-%d", base, i)
	}
	pwHash, err := hashPassword(password)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	acc := &Account{ID: newID(), Email: email, Restaurant: restaurant, Slug: slug, PasswordHash: pwHash, CreatedAt: now}
	monthly := int64(PackagePricePaisa)
	if sendqon {
		monthly += SendqonAddonPaisa
	}
	sub := &Subscription{ID: newID(), AccountID: acc.ID, Status: "trial", SendqonAddon: sendqon, MonthlyPaisa: monthly, TrialEndsAt: now.AddDate(0, 0, TrialDays), CurrentPeriodEnd: now.AddDate(0, 0, TrialDays)}
	ten := &Tenant{ID: newID(), AccountID: acc.ID, Slug: slug, Status: "provisioned", Branch: "Main Branch"}
	inv := &Invoice{ID: newID(), AccountID: acc.ID, AmountPaisa: monthly, Status: "unpaid", CreatedAt: now}
	s.Accounts[acc.ID] = acc
	s.Subs[sub.ID] = sub
	s.Tenants[ten.ID] = ten
	s.Invoices[inv.ID] = inv
	if err := s.save(); err != nil {
		return nil, nil, nil, nil, err
	}
	return acc, sub, ten, inv, nil
}

func (s *Store) Authenticate(email, password string) (*Account, error) {
	if s.pg != nil {
		return s.authenticatePG(email, password)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.Accounts {
		if a.Email != strings.ToLower(strings.TrimSpace(email)) {
			continue
		}
		ok, legacy := verifyPassword(a.PasswordHash, password)
		if !ok {
			return nil, errors.New("invalid credentials")
		}
		if legacy {
			// Transparently upgrade weak legacy hash and persist it.
			if upgraded, err := hashPassword(password); err == nil {
				a.PasswordHash = upgraded
				_ = s.save()
			}
		}
		return a, nil
	}
	return nil, errors.New("invalid credentials")
}

func IsMasterAdmin(email string) bool {
	return strings.ToLower(strings.TrimSpace(email)) == MasterAdminEmail
}

// MarkInvoicePaid verifies payment (super admin) and activates subscription.
func (s *Store) MarkInvoicePaid(invoiceID string, now time.Time) (*Invoice, error) {
	if s.pg != nil {
		return s.markInvoicePaidPG(invoiceID, now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.Invoices[invoiceID]
	if !ok {
		return nil, errors.New("invoice not found")
	}
	if inv.Status == "paid" {
		return inv, nil // idempotent
	}
	inv.Status = "paid"
	inv.PaidAt = &now
	for _, sub := range s.Subs {
		if sub.AccountID == inv.AccountID {
			sub.Status = "active"
			sub.CurrentPeriodEnd = now.AddDate(0, 1, 0)
		}
	}
	return inv, s.save()
}

func (s *Store) ExpireTrials(now time.Time) int {
	if s.pg != nil {
		return s.expireTrialsPG(now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, sub := range s.Subs {
		if sub.Status == "trial" && now.After(sub.TrialEndsAt) {
			sub.Status = "expired"
			n++
		}
	}
	if n > 0 {
		_ = s.save()
	}
	return n
}

func (s *Store) AdminList() (accounts []*Account, subs []*Subscription, tenants []*Tenant, invoices []*Invoice) {
	if s.pg != nil {
		return s.adminListPG()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.Accounts {
		accounts = append(accounts, v)
	}
	for _, v := range s.Subs {
		subs = append(subs, v)
	}
	for _, v := range s.Tenants {
		tenants = append(tenants, v)
	}
	for _, v := range s.Invoices {
		invoices = append(invoices, v)
	}
	return
}

// ErrInvalidDemoRequest marks caller-input problems (HTTP 400), as opposed
// to store failures (HTTP 500).
var ErrInvalidDemoRequest = errors.New("invalid demo request")

func validEmail(email string) bool {
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return false
	}
	_, domain, ok := strings.Cut(email, "@")
	return ok && strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".")
}

// CreateDemoRequest validates and stores a Book-a-Demo lead. full_name,
// business_email, phone and restaurant_name are required, the email must
// be well-formed and locations must be >= 1.
func (s *Store) CreateDemoRequest(in DemoRequest, now time.Time) (*DemoRequest, error) {
	in.FullName = strings.TrimSpace(in.FullName)
	in.BusinessEmail = strings.ToLower(strings.TrimSpace(in.BusinessEmail))
	in.Phone = strings.TrimSpace(in.Phone)
	in.RestaurantName = strings.TrimSpace(in.RestaurantName)
	in.BusinessType = strings.TrimSpace(in.BusinessType)
	in.Country = strings.TrimSpace(in.Country)
	in.Message = strings.TrimSpace(in.Message)
	switch {
	case in.FullName == "":
		return nil, fmt.Errorf("%w: full_name required", ErrInvalidDemoRequest)
	case in.BusinessEmail == "" || !validEmail(in.BusinessEmail):
		return nil, fmt.Errorf("%w: valid business_email required", ErrInvalidDemoRequest)
	case in.Phone == "":
		return nil, fmt.Errorf("%w: phone required", ErrInvalidDemoRequest)
	case in.RestaurantName == "":
		return nil, fmt.Errorf("%w: restaurant_name required", ErrInvalidDemoRequest)
	case in.Locations < 1:
		return nil, fmt.Errorf("%w: locations must be at least 1", ErrInvalidDemoRequest)
	case len(in.FullName) > 200 || len(in.BusinessEmail) > 254 || len(in.Phone) > 32 ||
		len(in.RestaurantName) > 200 || len(in.BusinessType) > 100 || len(in.Country) > 100 ||
		len(in.Message) > 2000 || in.Locations > 10000:
		return nil, fmt.Errorf("%w: field too long", ErrInvalidDemoRequest)
	}
	in.ID = newID()
	in.Status = "new"
	in.CreatedAt = now
	if s.pg != nil {
		return s.createDemoRequestPG(&in)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.DemoRequests == nil {
		s.DemoRequests = map[string]*DemoRequest{}
	}
	stored := in
	s.DemoRequests[stored.ID] = &stored
	if err := s.save(); err != nil {
		delete(s.DemoRequests, stored.ID)
		return nil, err
	}
	return &stored, nil
}

// DemoRequestCount is the total number of stored demo leads (admin overview).
func (s *Store) DemoRequestCount() int {
	if s.pg != nil {
		return s.demoRequestCountPG()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.DemoRequests)
}
