package engine

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	PackagePricePaisa   = 1200000 // Rs 12,000/mo single branch, unlimited users
	SendqonAddonPaisa   = 300000  // Rs 3,000/mo
	TrialDays           = 3
	MasterAdminEmail    = "asadchoudhary@rektrs.com"
)

type Account struct {
	ID           string    `json:"id"`
	Email        string    `json:"email"`
	Restaurant   string    `json:"restaurant_name"`
	Slug         string    `json:"slug"`
	PasswordHash string    `json:"-"`
	CreatedAt    time.Time `json:"created_at"`
}

type Subscription struct {
	ID             string    `json:"id"`
	AccountID      string    `json:"account_id"`
	Status         string    `json:"status"` // trial | active | expired | suspended
	SendqonAddon   bool      `json:"sendqon_addon"`
	MonthlyPaisa   int64     `json:"monthly_paisa"`
	TrialEndsAt    time.Time `json:"trial_ends_at"`
	CurrentPeriodEnd time.Time `json:"current_period_end"`
}

type Invoice struct {
	ID          string    `json:"id"`
	AccountID   string    `json:"account_id"`
	AmountPaisa int64     `json:"amount_paisa"`
	Status      string    `json:"status"` // unpaid | paid | void
	CreatedAt   time.Time `json:"created_at"`
	PaidAt      *time.Time `json:"paid_at,omitempty"`
}

type Tenant struct {
	ID        string `json:"id"`
	AccountID string `json:"account_id"`
	Slug      string `json:"slug"`
	Status    string `json:"status"` // provisioned | suspended
	Branch    string `json:"branch_name"`
}

type Store struct {
	mu       sync.Mutex
	path     string
	Accounts map[string]*Account      `json:"accounts"`
	Subs     map[string]*Subscription `json:"subscriptions"`
	Invoices map[string]*Invoice      `json:"invoices"`
	Tenants  map[string]*Tenant       `json:"tenants"`
}

func NewStore(path string) (*Store, error) {
	s := &Store{path: path, Accounts: map[string]*Account{}, Subs: map[string]*Subscription{}, Invoices: map[string]*Invoice{}, Tenants: map[string]*Tenant{}}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(b, s); err != nil {
				return nil, err
			}
			if s.Accounts == nil { s.Accounts = map[string]*Account{} }
			if s.Subs == nil { s.Subs = map[string]*Subscription{} }
			if s.Invoices == nil { s.Invoices = map[string]*Invoice{} }
			if s.Tenants == nil { s.Tenants = map[string]*Tenant{} }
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

func hashPassword(pw string) string {
	h := sha256.Sum256([]byte("zillbill:" + pw))
	return hex.EncodeToString(h[:])
}

// Signup creates account + 3-day trial subscription + provisioned tenant +
// first invoice (launch before payment verification, Operqon pattern).
func (s *Store) Signup(email, password, restaurant string, sendqon bool, now time.Time) (*Account, *Subscription, *Tenant, *Invoice, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if !strings.Contains(email, "@") || len(password) < 8 || strings.TrimSpace(restaurant) == "" {
		return nil, nil, nil, nil, errors.New("email, password (min 8) and restaurant name required")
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
	acc := &Account{ID: newID(), Email: email, Restaurant: restaurant, Slug: slug, PasswordHash: hashPassword(password), CreatedAt: now}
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
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.Accounts {
		if a.Email == strings.ToLower(strings.TrimSpace(email)) && a.PasswordHash == hashPassword(password) {
			return a, nil
		}
	}
	return nil, errors.New("invalid credentials")
}

func IsMasterAdmin(email string) bool {
	return strings.ToLower(strings.TrimSpace(email)) == MasterAdminEmail
}

// MarkInvoicePaid verifies payment (super admin) and activates subscription.
func (s *Store) MarkInvoicePaid(invoiceID string, now time.Time) (*Invoice, error) {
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
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.Accounts { accounts = append(accounts, v) }
	for _, v := range s.Subs { subs = append(subs, v) }
	for _, v := range s.Tenants { tenants = append(tenants, v) }
	for _, v := range s.Invoices { invoices = append(invoices, v) }
	return
}
