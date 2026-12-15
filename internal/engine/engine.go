package engine

import (
	"context"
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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	PackagePricePaisa = 1200000 // Growth plan Rs 12,000/mo (kept for compatibility)
	TrialDays         = 3
	MasterAdminEmail  = "asadchoudhary@rektrs.com"
	DefaultPlanID     = "growth"
)

// Plan is one published pricing tier (owner order 2026-12-14; amounts are
// owner-adjustable — this list is the single source the API, invoice and
// website all read from).
type Plan struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	MonthlyPaisa int64    `json:"monthly_paisa"`
	Branches     int      `json:"branches"`
	Users        string   `json:"users"`
	Products     []string `json:"products"`
	Features     []string `json:"features"`
	Popular      bool     `json:"popular,omitempty"`
	TrialDays    int      `json:"trial_days"`
}

var Plans = []Plan{
	{ID: "starter", Name: "Starter", MonthlyPaisa: 600000, Branches: 1, Users: "unlimited",
		Products:  []string{"POS", "Pay"},
		Features:  []string{"1 branch", "Zill Bill POS + Pay", "Unlimited users", "Basic reports", "3-day free trial"},
		TrialDays: TrialDays},
	{ID: "growth", Name: "Growth", MonthlyPaisa: 1200000, Branches: 1, Users: "unlimited",
		Products: []string{"POS", "Connect", "Pay", "Kitchen", "Insights"},
		Features: []string{"1 branch", "All five products: POS, Connect, Pay, Kitchen, Insights", "Unlimited users", "Sales, stock and live-order insights", "3-day free trial"},
		Popular:  true, TrialDays: TrialDays},
	{ID: "pro", Name: "Pro", MonthlyPaisa: 2400000, Branches: 3, Users: "unlimited",
		Products:  []string{"POS", "Connect", "Pay", "Kitchen", "Insights"},
		Features:  []string{"Up to 3 branches", "All five products", "Unlimited users", "Advanced Insights", "Priority support", "3-day free trial"},
		TrialDays: TrialDays},
}

// PlanByID resolves a plan id; empty means the default (Growth) so older
// clients keep working. Unknown ids are an error, never a silent fallback.
func PlanByID(id string) (Plan, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == "" {
		id = DefaultPlanID
	}
	for _, p := range Plans {
		if p.ID == id {
			return p, nil
		}
	}
	return Plan{}, errors.New("unknown plan: choose starter, growth or pro")
}

// Account is the persisted record. PasswordHash must survive restarts, so it
// is written to the store file (0600) — but it must NEVER reach an API
// response. Handlers serialize Account.Public(), never Account itself.
type Account struct {
	ID           string    `json:"id"`
	Email        string    `json:"email"`
	OwnerName    string    `json:"owner_name,omitempty"`
	Restaurant   string    `json:"restaurant_name"`
	Slug         string    `json:"slug"`
	PasswordHash string    `json:"password_hash"`
	CreatedAt    time.Time `json:"created_at"`
}

// AccountView is the only account shape allowed in API responses.
type AccountView struct {
	ID         string    `json:"id"`
	Email      string    `json:"email"`
	OwnerName  string    `json:"owner_name,omitempty"`
	Restaurant string    `json:"restaurant_name"`
	Slug       string    `json:"slug"`
	CreatedAt  time.Time `json:"created_at"`
}

func (a *Account) Public() AccountView {
	return AccountView{ID: a.ID, Email: a.Email, OwnerName: a.OwnerName, Restaurant: a.Restaurant, Slug: a.Slug, CreatedAt: a.CreatedAt}
}

// MenuItem is one onboarding menu entry captured at signup.
type MenuItem struct {
	Name       string `json:"name"`
	PricePaisa int64  `json:"price_paisa,omitempty"`
}

// Onboarding carries the wizard details saved with the tenant at signup.
// StaffPIN is write-only input: it is hashed before storage and never
// returned by any API.
type Onboarding struct {
	OwnerName   string     `json:"owner_name,omitempty"`
	BranchName  string     `json:"branch_name,omitempty"`
	TablesCount int        `json:"tables_count,omitempty"`
	MenuItems   []MenuItem `json:"menu_items,omitempty"`
	StaffPIN    string     `json:"staff_pin,omitempty"`
}

var staffPINRe = regexp.MustCompile(`^\d{4,6}$`)

// validate normalizes onboarding input in place.
func (o *Onboarding) validate() error {
	o.OwnerName = strings.TrimSpace(o.OwnerName)
	o.BranchName = strings.TrimSpace(o.BranchName)
	if len(o.OwnerName) > 200 || len(o.BranchName) > 200 {
		return errors.New("owner/branch name too long")
	}
	if o.TablesCount < 0 || o.TablesCount > 500 {
		return errors.New("tables_count must be between 0 and 500")
	}
	if len(o.MenuItems) > 200 {
		return errors.New("too many menu items (max 200)")
	}
	items := o.MenuItems[:0]
	for _, it := range o.MenuItems {
		it.Name = strings.TrimSpace(it.Name)
		if it.Name == "" {
			continue
		}
		if len(it.Name) > 120 || it.PricePaisa < 0 || it.PricePaisa > 100000000 {
			return errors.New("invalid menu item")
		}
		items = append(items, it)
	}
	o.MenuItems = items
	o.StaffPIN = strings.TrimSpace(o.StaffPIN)
	if o.StaffPIN != "" && !staffPINRe.MatchString(o.StaffPIN) {
		return errors.New("staff PIN must be 4 to 6 digits")
	}
	return nil
}

type Subscription struct {
	ID               string    `json:"id"`
	AccountID        string    `json:"account_id"`
	Status           string    `json:"status"` // trial | active | expired | suspended
	PlanID           string    `json:"plan_id"`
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
	Kind        string     `json:"kind"`   // initial | renewal
	PeriodStart time.Time  `json:"period_start"`
	PeriodEnd   time.Time  `json:"period_end"`
	CreatedAt   time.Time  `json:"created_at"`
	PaidAt      *time.Time `json:"paid_at,omitempty"`
}

// Tenant is the persisted record. StaffPINHash must never reach an API
// response — handlers serialize Tenant.Public(), never Tenant itself.
type Tenant struct {
	ID           string     `json:"id"`
	AccountID    string     `json:"account_id"`
	Slug         string     `json:"slug"`
	Status       string     `json:"status"` // provisioned | suspended
	Branch       string     `json:"branch_name"`
	TablesCount  int        `json:"tables_count,omitempty"`
	MenuItems    []MenuItem `json:"menu_items,omitempty"`
	StaffPINHash string     `json:"staff_pin_hash,omitempty"`
}

// TenantView is the only tenant shape allowed in API responses.
type TenantView struct {
	ID          string     `json:"id"`
	AccountID   string     `json:"account_id"`
	Slug        string     `json:"slug"`
	Status      string     `json:"status"`
	Branch      string     `json:"branch_name"`
	TablesCount int        `json:"tables_count,omitempty"`
	MenuItems   []MenuItem `json:"menu_items,omitempty"`
	StaffPINSet bool       `json:"staff_pin_set"`
}

func (t *Tenant) Public() TenantView {
	return TenantView{ID: t.ID, AccountID: t.AccountID, Slug: t.Slug, Status: t.Status,
		Branch: t.Branch, TablesCount: t.TablesCount, MenuItems: t.MenuItems,
		StaffPINSet: t.StaffPINHash != ""}
}

// Reminder tracks a durable delivery attempt separately from billing state.
type Reminder struct {
	ID            string     `json:"id"`
	AccountID     string     `json:"account_id"`
	InvoiceID     string     `json:"invoice_id,omitempty"`
	Kind          string     `json:"kind"`
	DedupeKey     string     `json:"dedupe_key"`
	Status        string     `json:"status"` // queued | sending | sent | failed | uncertain | suppressed
	CreatedAt     time.Time  `json:"created_at"`
	AttemptCount  int        `json:"attempt_count"`
	LastAttemptAt *time.Time `json:"last_attempt_at,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	SentAt        *time.Time `json:"sent_at,omitempty"`
	LastOutcome   string     `json:"last_outcome,omitempty"`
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
	mu               sync.Mutex
	path             string
	pg               pgPool                        // non-nil => Postgres-backed (postgres.go); nil => JSON/dev store
	Accounts         map[string]*Account           `json:"accounts"`
	Subs             map[string]*Subscription      `json:"subscriptions"`
	Invoices         map[string]*Invoice           `json:"invoices"`
	Tenants          map[string]*Tenant            `json:"tenants"`
	DemoRequests     map[string]*DemoRequest       `json:"demo_requests"`
	Reminders        map[string]*Reminder          `json:"reminders"`
	AuthUsers        map[string]*AuthUser          `json:"auth_users,omitempty"`
	Sessions         map[string]*StoredSession     `json:"sessions,omitempty"`
	AuthTokens       map[string]*AuthToken         `json:"auth_tokens,omitempty"`
	AuthAudit        []AuthAuditEvent              `json:"auth_audit,omitempty"`
	PlanChanges      map[string]*PlanChangeRequest `json:"plan_changes,omitempty"`
	CustomerProfiles map[string]*CustomerProfile   `json:"customer_profiles,omitempty"`
}

func NewStore(path string) (*Store, error) {
	s := &Store{path: path, Accounts: map[string]*Account{}, Subs: map[string]*Subscription{}, Invoices: map[string]*Invoice{}, Tenants: map[string]*Tenant{}, DemoRequests: map[string]*DemoRequest{}, Reminders: map[string]*Reminder{}, AuthUsers: map[string]*AuthUser{}, Sessions: map[string]*StoredSession{}, CustomerProfiles: map[string]*CustomerProfile{}}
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
			if s.Reminders == nil {
				s.Reminders = map[string]*Reminder{}
			}
			if s.AuthUsers == nil {
				s.AuthUsers = map[string]*AuthUser{}
			}
			if s.Sessions == nil {
				s.Sessions = map[string]*StoredSession{}
			}
			if s.CustomerProfiles == nil {
				s.CustomerProfiles = map[string]*CustomerProfile{}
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
	return s.SignupOnboarding(email, password, restaurant, sendqon, Onboarding{}, now)
}

// SignupOnboarding is Signup plus the wizard details (owner, branch,
// tables, first menu items, staff PIN) saved with the tenant. The staff
// PIN is stored only as a salted PBKDF2 hash.
func (s *Store) SignupOnboarding(email, password, restaurant string, sendqon bool, ob Onboarding, now time.Time) (*Account, *Subscription, *Tenant, *Invoice, error) {
	return s.SignupPlan(email, password, restaurant, DefaultPlanID, sendqon, ob, now)
}

// SignupPlan is SignupOnboarding with an explicit pricing plan; the chosen
// plan's price (+ optional Sendqon add-on) is what the first invoice and
// every renewal carry.
func (s *Store) SignupPlan(email, password, restaurant, planID string, sendqon bool, ob Onboarding, now time.Time) (*Account, *Subscription, *Tenant, *Invoice, error) {
	plan, err := PlanByID(planID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if !strings.Contains(email, "@") || len(password) < 8 || strings.TrimSpace(restaurant) == "" {
		return nil, nil, nil, nil, errors.New("email, password (min 8) and restaurant name required")
	}
	if err := ob.validate(); err != nil {
		return nil, nil, nil, nil, err
	}
	if s.pg != nil {
		return s.signupPG(email, password, restaurant, plan, sendqon, ob, now)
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
		taken := IsReservedSlug(slug)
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
	pinHash := ""
	if ob.StaffPIN != "" {
		if pinHash, err = hashPassword(ob.StaffPIN); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	branch := ob.BranchName
	if branch == "" {
		branch = "Main Branch"
	}
	acc := &Account{ID: newID(), Email: email, OwnerName: ob.OwnerName, Restaurant: restaurant, Slug: slug, PasswordHash: pwHash, CreatedAt: now}
	// Sendqon is an integration only (owner correction 2026-12-14): its
	// pricing lives on Sendqon's own website and is never part of a
	// Zill Bill invoice. The opt-in flag is recorded, the amount is not.
	monthly := plan.MonthlyPaisa
	sub := &Subscription{ID: newID(), AccountID: acc.ID, Status: "trial", PlanID: plan.ID, SendqonAddon: sendqon, MonthlyPaisa: monthly, TrialEndsAt: now.AddDate(0, 0, TrialDays), CurrentPeriodEnd: now.AddDate(0, 0, TrialDays)}
	ten := &Tenant{ID: newID(), AccountID: acc.ID, Slug: slug, Status: "provisioned", Branch: branch, TablesCount: ob.TablesCount, MenuItems: ob.MenuItems, StaffPINHash: pinHash}
	inv := &Invoice{ID: newID(), AccountID: acc.ID, AmountPaisa: monthly, Status: "unpaid", Kind: "initial", PeriodStart: now, PeriodEnd: sub.TrialEndsAt, CreatedAt: now}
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

// MarkInvoicePaid verifies payment (super admin), activates the
// subscription, extends the period by one month from the later of now /
// current period end (paying early never loses days), and unsuspends the
// tenant. Idempotent: paying an already-paid invoice changes nothing.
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
			base := now
			if sub.Status != "expired" && sub.CurrentPeriodEnd.After(now) {
				base = sub.CurrentPeriodEnd
			}
			sub.Status = "active"
			sub.CurrentPeriodEnd = base.AddDate(0, 1, 0)
		}
	}
	for _, ten := range s.Tenants {
		if ten.AccountID == inv.AccountID {
			ten.Status = "provisioned"
		}
	}
	return inv, s.save()
}

// BillingResult counts what one billing run changed.
type BillingResult struct {
	Expired          int `json:"expired"`
	RenewalInvoices  int `json:"renewal_invoices"`
	RemindersQueued  int `json:"reminders_queued"`
	TenantsSuspended int `json:"tenants_suspended"`
	// Failed counts database work units whose commit could not be confirmed.
	// Other accounts may already have committed successfully.
	Failed int `json:"failed,omitempty"`
}

// RunBilling is the idempotent billing cycle, safe to run on a ticker or
// from the admin endpoint as often as needed:
//   - trial/active subscriptions past their period end expire, their tenant
//     is suspended (blocked until payment), and one renewal invoice is
//     generated per expired period (dedupe: account + period end);
//   - a reminder is queued for each new renewal invoice, plus one
//     pre-expiry reminder inside the last 24h of a trial/period
//     (dedupe: account + period end + kind). Reminders stay queued until
//     the email sender exists.
func (s *Store) RunBilling(now time.Time) BillingResult {
	if s.pg != nil {
		return s.runBillingPG(now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var res BillingResult
	if s.Reminders == nil {
		s.Reminders = map[string]*Reminder{}
	}
	queueReminder := func(accountID, invoiceID, kind string, periodEnd time.Time) {
		key := fmt.Sprintf("%s|%s|%s", accountID, kind, periodEnd.UTC().Format(time.RFC3339))
		for _, r := range s.Reminders {
			if r.DedupeKey == key {
				return
			}
		}
		r := &Reminder{ID: newID(), AccountID: accountID, InvoiceID: invoiceID, Kind: kind, DedupeKey: key, Status: "queued", CreatedAt: now}
		s.Reminders[r.ID] = r
		res.RemindersQueued++
	}
	changed := false
	for _, sub := range s.Subs {
		if sub.Status != "trial" && sub.Status != "active" {
			continue
		}
		if now.Before(sub.CurrentPeriodEnd) {
			// Pre-expiry reminder inside the last 24 hours.
			if sub.CurrentPeriodEnd.Sub(now) <= 24*time.Hour {
				kind := "period_ending"
				if sub.Status == "trial" {
					kind = "trial_ending"
				}
				before := res.RemindersQueued
				queueReminder(sub.AccountID, "", kind, sub.CurrentPeriodEnd)
				changed = changed || res.RemindersQueued > before
			}
			continue
		}
		// Period over: expire + suspend + renewal invoice (once per period).
		sub.Status = "expired"
		res.Expired++
		changed = true
		for _, ten := range s.Tenants {
			if ten.AccountID == sub.AccountID && ten.Status != "suspended" {
				ten.Status = "suspended"
				res.TenantsSuspended++
			}
		}
		exists := false
		for _, inv := range s.Invoices {
			if inv.AccountID == sub.AccountID && inv.Kind == "renewal" && inv.PeriodEnd.Equal(sub.CurrentPeriodEnd) {
				exists = true
			}
		}
		if !exists {
			inv := &Invoice{ID: newID(), AccountID: sub.AccountID, AmountPaisa: sub.MonthlyPaisa,
				Status: "unpaid", Kind: "renewal", PeriodStart: sub.CurrentPeriodEnd,
				PeriodEnd: sub.CurrentPeriodEnd, CreatedAt: now}
			s.Invoices[inv.ID] = inv
			res.RenewalInvoices++
			queueReminder(sub.AccountID, inv.ID, "renewal_invoice", sub.CurrentPeriodEnd)
		}
	}
	if changed {
		_ = s.save()
	}
	return res
}

// ExpireTrials is kept for compatibility; it now runs the full billing
// cycle and returns how many subscriptions expired.
func (s *Store) ExpireTrials(now time.Time) int {
	return s.RunBilling(now).Expired
}

// TenantAccess reports whether a tenant slug may use the product right now:
// provisioned tenant + trial/active subscription inside its period.
func (s *Store) TenantAccess(ctx context.Context, slug string, now time.Time) (allowed bool, tenantStatus, subStatus string, err error) {
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" || IsReservedSlug(slug) {
		return false, "", "", ErrTenantNotFound
	}
	if err := ctx.Err(); err != nil {
		return false, "", "", err
	}
	if s.pg != nil {
		return s.tenantAccessPG(ctx, slug, now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, "", "", err
	}
	var tenant *Tenant
	for _, ten := range s.Tenants {
		if ten == nil {
			return false, "", "", ErrTenantStoreUnavailable
		}
		if ten.Slug == slug {
			if tenant != nil {
				return false, "", "", ErrTenantStoreUnavailable
			}
			tenant = ten
		}
	}
	if tenant == nil {
		return false, "", "", ErrTenantNotFound
	}
	var latest *Subscription
	for _, sub := range s.Subs {
		if sub == nil {
			return false, "", "", ErrTenantStoreUnavailable
		}
		if sub.AccountID != tenant.AccountID {
			continue
		}
		if latest == nil || sub.CurrentPeriodEnd.After(latest.CurrentPeriodEnd) ||
			(sub.CurrentPeriodEnd.Equal(latest.CurrentPeriodEnd) && sub.ID > latest.ID) {
			latest = sub
		}
	}
	tenantStatus = tenant.Status
	if latest == nil {
		return false, tenantStatus, "", nil
	}
	subStatus = latest.Status
	allowed = tenant.Status == "provisioned" &&
		(subStatus == "trial" || subStatus == "active") && now.Before(latest.CurrentPeriodEnd)
	return allowed, tenantStatus, subStatus, nil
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
// DemoRequestList returns demo leads newest-first (master admin only at the
// HTTP layer). limit <= 0 means the default page of 100.
func (s *Store) DemoRequestList(limit int) []*DemoRequest {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if s.pg != nil {
		return s.demoRequestListPG(limit)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*DemoRequest, 0, len(s.DemoRequests))
	for _, v := range s.DemoRequests {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
