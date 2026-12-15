package engine

// Single-flow onboarding (owner correction 2026-12-14): identity lives in
// Keycloak only. After registration/login the BFF session carries the
// verified email; onboarding then creates account + subscription + tenant
// + first invoice linked to that identity. There is no website password
// signup any more — POST /api/v1/signup is gone (410).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Workspace is everything the dashboard shows for one identity.
type Workspace struct {
	Account      *Account
	Subscription *Subscription
	Tenant       *Tenant
	Invoice      *Invoice // latest
}

// ErrWorkspaceStoreUnavailable means the account/workspace lookup could not
// establish a trustworthy snapshot. It is distinct from an identity that has
// not completed onboarding (which returns nil, nil).
var ErrWorkspaceStoreUnavailable = errors.New("workspace store unavailable")

// WorkspaceByEmail resolves the latest workspace for a verified identity.
// A missing account is a normal not-onboarded result; storage/record errors
// are returned explicitly and must not be presented as an empty dashboard.
func (s *Store) WorkspaceByEmail(ctx context.Context, email string) (*Workspace, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, ErrWorkspaceStoreUnavailable
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return nil, nil
	}
	if s.pg != nil {
		return s.workspaceByEmailPG(ctx, email)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ErrWorkspaceStoreUnavailable
	}

	var account *Account
	for _, candidate := range s.Accounts {
		if ctx.Err() != nil || candidate == nil {
			return nil, ErrWorkspaceStoreUnavailable
		}
		if candidate.Email != email {
			continue
		}
		if account != nil {
			return nil, ErrWorkspaceStoreUnavailable
		}
		copy := *candidate
		account = &copy
	}
	if account == nil {
		return nil, nil
	}

	if account.ID == "" {
		return nil, ErrWorkspaceStoreUnavailable
	}
	ws := &Workspace{Account: account}
	subscriptionMatches := 0
	for _, candidate := range s.Subs {
		if ctx.Err() != nil || candidate == nil {
			return nil, ErrWorkspaceStoreUnavailable
		}
		if candidate.AccountID != account.ID {
			continue
		}
		subscriptionMatches++
		if subscriptionMatches > 1 || candidate.ID == "" {
			return nil, ErrWorkspaceStoreUnavailable
		}
		copy := *candidate
		ws.Subscription = &copy
	}
	if subscriptionMatches != 1 || ws.Subscription == nil {
		return nil, ErrWorkspaceStoreUnavailable
	}

	tenantMatches := 0
	for _, candidate := range s.Tenants {
		if ctx.Err() != nil || candidate == nil {
			return nil, ErrWorkspaceStoreUnavailable
		}
		if candidate.AccountID != account.ID {
			continue
		}
		tenantMatches++
		if tenantMatches > 1 || candidate.ID == "" || candidate.Slug == "" {
			return nil, ErrWorkspaceStoreUnavailable
		}
		copy := *candidate
		if candidate.MenuItems != nil {
			copy.MenuItems = append([]MenuItem{}, candidate.MenuItems...)
		}
		ws.Tenant = &copy
	}
	if tenantMatches != 1 || ws.Tenant == nil {
		return nil, ErrWorkspaceStoreUnavailable
	}
	for _, candidate := range s.Invoices {
		if ctx.Err() != nil || candidate == nil {
			return nil, ErrWorkspaceStoreUnavailable
		}
		if candidate.AccountID == account.ID &&
			(ws.Invoice == nil || candidate.CreatedAt.After(ws.Invoice.CreatedAt)) {
			copy := *candidate
			ws.Invoice = &copy
		}
	}
	if ctx.Err() != nil {
		return nil, ErrWorkspaceStoreUnavailable
	}
	return ws, nil
}

func (s *Store) workspaceByEmailPG(ctx context.Context, email string) (*Workspace, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, ErrWorkspaceStoreUnavailable
	}
	tx, err := s.pg.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, ErrWorkspaceStoreUnavailable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	account := &Account{}
	err = tx.QueryRow(ctx,
		`SELECT id,email,COALESCE(owner_name,''),restaurant_name,slug,created_at
		 FROM accounts WHERE email=$1`, email).
		Scan(&account.ID, &account.Email, &account.OwnerName, &account.Restaurant, &account.Slug, &account.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, ErrWorkspaceStoreUnavailable
	}
	ws := &Workspace{Account: account}

	subRows, err := tx.Query(ctx,
		`SELECT id,account_id,status,COALESCE(plan_id,'growth'),sendqon_addon,monthly_paisa,trial_ends_at,current_period_end
		 FROM subscriptions WHERE account_id=$1 ORDER BY created_at DESC,id DESC LIMIT 2`, account.ID)
	if err != nil {
		return nil, ErrWorkspaceStoreUnavailable
	}
	if !subRows.Next() {
		_ = subRows.Err()
		subRows.Close()
		return nil, ErrWorkspaceStoreUnavailable
	}
	sub := &Subscription{}
	if err := subRows.Scan(&sub.ID, &sub.AccountID, &sub.Status, &sub.PlanID, &sub.SendqonAddon, &sub.MonthlyPaisa, &sub.TrialEndsAt, &sub.CurrentPeriodEnd); err != nil {
		subRows.Close()
		return nil, ErrWorkspaceStoreUnavailable
	}
	if sub.ID == "" || sub.AccountID != account.ID || subRows.Next() {
		subRows.Close()
		return nil, ErrWorkspaceStoreUnavailable
	}
	if err := subRows.Err(); err != nil {
		subRows.Close()
		return nil, ErrWorkspaceStoreUnavailable
	}
	subRows.Close()
	ws.Subscription = sub

	tenantRows, err := tx.Query(ctx,
		`SELECT id,account_id,slug,status,branch_name,tables_count,menu_items,staff_pin_hash
		 FROM tenants WHERE account_id=$1 ORDER BY created_at DESC,id DESC LIMIT 2`, account.ID)
	if err != nil {
		return nil, ErrWorkspaceStoreUnavailable
	}
	if !tenantRows.Next() {
		_ = tenantRows.Err()
		tenantRows.Close()
		return nil, ErrWorkspaceStoreUnavailable
	}
	tenant := &Tenant{}
	var menuJSON []byte
	if err := tenantRows.Scan(&tenant.ID, &tenant.AccountID, &tenant.Slug, &tenant.Status, &tenant.Branch, &tenant.TablesCount, &menuJSON, &tenant.StaffPINHash); err != nil {
		tenantRows.Close()
		return nil, ErrWorkspaceStoreUnavailable
	}
	if tenant.ID == "" || tenant.AccountID != account.ID || tenant.Slug == "" || tenantRows.Next() {
		tenantRows.Close()
		return nil, ErrWorkspaceStoreUnavailable
	}
	if err := tenantRows.Err(); err != nil {
		tenantRows.Close()
		return nil, ErrWorkspaceStoreUnavailable
	}
	tenantRows.Close()
	if err := json.Unmarshal(menuJSON, &tenant.MenuItems); err != nil {
		return nil, ErrWorkspaceStoreUnavailable
	}
	ws.Tenant = tenant

	invoice := &Invoice{}
	err = tx.QueryRow(ctx,
		`SELECT id,account_id,amount_paisa,status,kind,COALESCE(period_start,created_at),COALESCE(period_end,created_at),created_at,paid_at
		 FROM invoices WHERE account_id=$1 ORDER BY created_at DESC,id DESC LIMIT 1`, account.ID).
		Scan(&invoice.ID, &invoice.AccountID, &invoice.AmountPaisa, &invoice.Status, &invoice.Kind, &invoice.PeriodStart, &invoice.PeriodEnd, &invoice.CreatedAt, &invoice.PaidAt)
	if err == nil {
		ws.Invoice = invoice
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrWorkspaceStoreUnavailable
	}

	if ctx.Err() != nil {
		return nil, ErrWorkspaceStoreUnavailable
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, ErrWorkspaceStoreUnavailable
	}
	return ws, nil
}

// Onboard creates the workspace for a verified identity. Idempotent per
// email: a second call returns the existing workspace (existed=true)
// instead of creating a duplicate tenant.
func (s *Store) Onboard(ctx context.Context, email, name, restaurant, planID string, sendqon bool, ob Onboarding, now time.Time) (ws *Workspace, existed bool, err error) {
	existing, lookupErr := s.WorkspaceByEmail(ctx, email)
	if lookupErr != nil {
		return nil, false, lookupErr
	}
	if existing != nil {
		return existing, true, nil
	}
	if ob.OwnerName == "" {
		ob.OwnerName = name
	}
	// The account row needs a password hash column value, but identity is
	// Keycloak's: store a hash of random bytes nobody knows, so engine
	// password login can never be used for this account.
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, false, err
	}
	acc, sub, ten, inv, err := s.SignupPlan(email, hex.EncodeToString(raw), restaurant, planID, sendqon, ob, now)
	if err != nil {
		// Lost a race with a parallel onboarding for the same email.
		existing, lookupErr := s.WorkspaceByEmail(ctx, email)
		if lookupErr != nil {
			return nil, false, lookupErr
		}
		if existing != nil {
			return existing, true, nil
		}
		return nil, false, err
	}
	return &Workspace{Account: acc, Subscription: sub, Tenant: ten, Invoice: inv}, false, nil
}

// Surfaces are the role entry points on the tenant subdomain.
type Surface struct {
	ID      string `json:"id"`
	Role    string `json:"role"`
	Product string `json:"product"`
	Path    string `json:"path"`
	// SystemPath is the route of the existing restaurant management
	// system served on the tenant host itself (Caddy reverse-proxies
	// the production POS frontend/API under <slug>.zillbill.com).
	// Owner ruling 2026-12-14: the restaurant system and repo stay
	// the ones already built, and the customer always stays on the
	// zillbill.com domain — never a redirect to pos.rektrs.com.
	SystemPath  string `json:"system_path"`
	Description string `json:"description"`
}

// URL is the customer-facing role link: always on the tenant's own
// zillbill.com subdomain. The existing POS system is served behind
// that address by host routing; its own domain never reaches the
// customer.
func (sf Surface) URL(slug string) string {
	return "https://" + slug + "." + TenantDomain + sf.Path
}

var Surfaces = []Surface{
	{ID: "pos", Role: "Cashier", Product: "Zill Bill POS", Path: "/pos", SystemPath: "/pos/", Description: "Counter till — take orders and settle bills."},
	{ID: "kitchen", Role: "Chef / Kitchen", Product: "Zill Bill Kitchen", Path: "/kitchen", SystemPath: "/kds/", Description: "Kitchen display — tickets oldest first."},
	{ID: "waiter", Role: "Waiter / Service", Product: "Zill Bill Connect", Path: "/waiter", SystemPath: "/kds/", Description: "Table ordering from the floor."},
	{ID: "pay", Role: "Payments", Product: "Zill Bill Pay", Path: "/pay", SystemPath: "/pos/", Description: "Checkout, split billing and settlement."},
	{ID: "owner", Role: "Owner / Manager", Product: "Zill Bill Insights", Path: "/owner", SystemPath: "/admin/", Description: "Sales, stock and live orders at a glance."},
}

func surfaceByPath(path string) *Surface {
	for i := range Surfaces {
		if Surfaces[i].Path == path {
			return &Surfaces[i]
		}
	}
	return nil
}

func dashboardView(sess *session, ws *Workspace, now time.Time) (map[string]any, error) {
	view := map[string]any{
		"authenticated": true,
		"user":          map[string]any{"email": sess.Email, "name": sess.Name, "master_admin": sess.MasterAdmin},
		"onboarded":     false,
	}
	if ws == nil {
		return view, nil
	}
	if ws.Account == nil || ws.Account.ID == "" ||
		ws.Subscription == nil || ws.Subscription.ID == "" || ws.Subscription.AccountID != ws.Account.ID ||
		ws.Tenant == nil || ws.Tenant.ID == "" || ws.Tenant.AccountID != ws.Account.ID || ws.Tenant.Slug == "" ||
		(ws.Invoice != nil && ws.Invoice.AccountID != ws.Account.ID) {
		return nil, ErrWorkspaceStoreUnavailable
	}
	view["onboarded"] = true
	plan, _ := PlanByID(ws.Subscription.PlanID)
	trialDaysLeft := 0
	if ws.Subscription.Status == "trial" {
		trialDaysLeft = int(ws.Subscription.TrialEndsAt.Sub(now).Hours() / 24)
		if ws.Subscription.TrialEndsAt.After(now) && trialDaysLeft < 1 {
			trialDaysLeft = 1
		}
		if trialDaysLeft < 0 {
			trialDaysLeft = 0
		}
	}
	surfaces := make([]map[string]any, 0, len(Surfaces))
	for _, sf := range Surfaces {
		surfaces = append(surfaces, map[string]any{
			"id": sf.ID, "role": sf.Role, "product": sf.Product, "description": sf.Description,
			"url": sf.URL(ws.Tenant.Slug),
		})
	}
	view["account"] = ws.Account.Public()
	view["tenant"] = ws.Tenant.Public()
	view["subscription"] = ws.Subscription
	view["invoice"] = ws.Invoice
	view["plan"] = plan
	view["trial_days_left"] = trialDaysLeft
	view["tenant_url"] = "https://" + ws.Tenant.Slug + "." + TenantDomain
	view["surfaces"] = surfaces
	return view, nil
}

var errNoSession = errors.New("login required")

// registerOnboardingRoutes wires the session-gated onboarding/dashboard
// endpoints and the tenant launcher pages.
func registerOnboardingRoutes(mux *http.ServeMux, s *Store, auth *authService) {
	mux.HandleFunc("POST /api/v1/onboarding", func(w http.ResponseWriter, r *http.Request) {
		sess, lookupErr := auth.sessionFromRequestResult(r)
		if errors.Is(lookupErr, errAuthStoreUnavailable) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Session service unavailable. Please retry."})
			return
		}
		if sess == nil {
			writeJSON(w, 401, map[string]string{"error": "login required — register or log in first"})
			return
		}
		var in struct {
			Restaurant string     `json:"restaurant_name"`
			Plan       string     `json:"plan"`
			PlanID     string     `json:"plan_id"`
			Sendqon    bool       `json:"sendqon_addon"`
			Onboarding Onboarding `json:"onboarding"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		planID := in.Plan
		if planID == "" {
			planID = in.PlanID
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		ws, existed, err := s.Onboard(ctx, sess.Email, sess.Name, in.Restaurant, planID, in.Sendqon, in.Onboarding, time.Now().UTC())
		if errors.Is(err, ErrWorkspaceStoreUnavailable) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "workspace lookup unavailable; retry the request"})
			return
		}
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		code := 201
		if existed {
			code = 200
		}
		view, viewErr := dashboardView(sess, ws, time.Now().UTC())
		if viewErr != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "onboarding workspace unavailable; refresh before retrying"})
			return
		}
		view["existed"] = existed
		writeJSON(w, code, view)
	})
	mux.HandleFunc("GET /api/v1/dashboard", func(w http.ResponseWriter, r *http.Request) {
		sess, lookupErr := auth.sessionFromRequestResult(r)
		if errors.Is(lookupErr, errAuthStoreUnavailable) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Session service unavailable. Please retry."})
			return
		}
		if sess == nil {
			writeJSON(w, 401, map[string]any{"authenticated": false})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		ws, err := s.WorkspaceByEmail(ctx, sess.Email)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "dashboard workspace unavailable; retry the request"})
			return
		}
		view, viewErr := dashboardView(sess, ws, time.Now().UTC())
		if viewErr != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "dashboard workspace unavailable; retry the request"})
			return
		}
		writeJSON(w, 200, view)
	})
	// Tenant launcher + surface entry pages on <slug>.zillbill.com.
	for _, sf := range Surfaces {
		sf := sf
		mux.HandleFunc("GET "+sf.Path, func(w http.ResponseWriter, r *http.Request) {
			serveTenantPage(w, r, s, auth, &sf)
		})
	}
	// Staff PIN entry on the tenant host: correct PIN sets a tenant-scoped
	// staff cookie so role links open their surface directly.
	mux.HandleFunc("POST /api/v1/tenant/pin", func(w http.ResponseWriter, r *http.Request) {
		slug := TenantSlugFromHost(r.Host)
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		ten, err := s.TenantBySlug(ctx, slug)
		if errors.Is(err, ErrTenantNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "tenant not found"})
			return
		}
		if err != nil || ten == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "tenant lookup unavailable; retry the request"})
			return
		}
		var in struct {
			PIN string `json:"pin"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil || in.PIN == "" {
			writeJSON(w, 400, map[string]string{"error": "enter your staff PIN"})
			return
		}
		if ten.StaffPINHash == "" {
			writeJSON(w, 403, map[string]string{"error": "staff PIN is not set for this restaurant — sign in with your Zill Bill account"})
			return
		}
		if ok, _ := verifyPassword(ten.StaffPINHash, in.PIN); !ok {
			writeJSON(w, 401, map[string]string{"error": "wrong PIN"})
			return
		}
		if err := auth.createStaffSession(w, slug); err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not start staff session"})
			return
		}
		writeJSON(w, 200, map[string]any{"authenticated": true, "slug": slug})
	})
}

// tenantSurfaceAccess: POS surface sirf tenant owner/master admin ke
// Zill Bill session ya is tenant ke staff PIN session par khulti hai.
// Lookup failures are returned to the gate so storage faults cannot be
// mistaken for an ordinary unauthenticated request.
func tenantSurfaceAccess(ctx context.Context, s *Store, auth *authService, slug string, r *http.Request) (bool, error) {
	if ctx == nil || ctx.Err() != nil {
		return false, ErrTenantStoreUnavailable
	}
	if auth == nil {
		return false, nil
	}
	if auth.staffSlug(r) == slug {
		return true, nil
	}
	sess, lookupErr := auth.sessionFromRequestResult(r)
	if errors.Is(lookupErr, errAuthStoreUnavailable) {
		return false, errAuthStoreUnavailable
	}
	if sess == nil {
		return false, nil
	}
	if sess.MasterAdmin {
		return true, nil
	}
	ten, err := s.TenantBySlug(ctx, slug)
	if err != nil {
		return false, err
	}
	ws, err := s.workspaceByTenant(ctx, ten)
	if err != nil {
		return false, err
	}
	return ws.Account != nil && strings.EqualFold(ws.Account.Email, sess.Email), nil
}

// serveTenantPage renders the launcher (surface=nil) or one surface entry
// page. Tenant and account lookup failures are distinct from a genuinely
// unknown tenant and fail closed with a generic 503.
func serveTenantPage(w http.ResponseWriter, r *http.Request, s *Store, auth *authService, surface *Surface) {
	slug := TenantSlugFromHost(r.Host)
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	ten, err := s.TenantBySlug(ctx, slug)
	if errors.Is(err, ErrTenantNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "tenant not found"})
		return
	}
	if err != nil || ten == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "tenant lookup unavailable; retry the request"})
		return
	}
	if surface != nil {
		// Same-host redirect to the existing restaurant system's
		// surface route, served on this tenant address by Caddy.
		// The customer never leaves zillbill.com.
		http.Redirect(w, r, surface.SystemPath, http.StatusFound)
		return
	}

	ws, err := s.workspaceByTenant(ctx, ten)
	if err != nil || ws == nil || ws.Account == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "tenant workspace unavailable; retry the request"})
		return
	}
	restaurant := slug
	if ws.Account.Restaurant != "" {
		restaurant = ws.Account.Restaurant
	}
	// Who may open a surface: the tenant owner session (cookie is scoped
	// to .zillbill.com so it arrives on the tenant host too), the master
	// admin, or a staff PIN session for this tenant.
	access := false
	who := ""
	if auth != nil {
		sess, lookupErr := auth.sessionFromRequestResult(r)
		if errors.Is(lookupErr, errAuthStoreUnavailable) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Session service unavailable. Please retry."})
			return
		}
		if sess != nil && (sess.MasterAdmin || strings.EqualFold(ws.Account.Email, sess.Email)) {
			access = true
			who = sess.Email
		}
		if !access && auth.staffSlug(r) == slug {
			access = true
			who = "staff"
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(launcherHTML(restaurant, ten, surface, access, who)))
}

// workspaceByTenant resolves the account behind a tenant. A missing account
// is an integrity/storage failure because a tenant must belong to an account.
func (s *Store) workspaceByTenant(ctx context.Context, ten *Tenant) (*Workspace, error) {
	if ctx == nil || ctx.Err() != nil || ten == nil || ten.AccountID == "" {
		return nil, ErrTenantStoreUnavailable
	}
	if s.pg != nil {
		acc := &Account{}
		err := s.pg.QueryRow(ctx,
			`SELECT id,email,COALESCE(owner_name,''),restaurant_name,slug,created_at FROM accounts WHERE id=$1`, ten.AccountID).
			Scan(&acc.ID, &acc.Email, &acc.OwnerName, &acc.Restaurant, &acc.Slug, &acc.CreatedAt)
		if err != nil || ctx.Err() != nil {
			return nil, ErrTenantStoreUnavailable
		}
		return &Workspace{Account: acc, Tenant: ten}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ErrTenantStoreUnavailable
	}
	acc, ok := s.Accounts[ten.AccountID]
	if !ok || acc == nil {
		return nil, ErrTenantStoreUnavailable
	}
	cp := *acc
	if ctx.Err() != nil {
		return nil, ErrTenantStoreUnavailable
	}
	return &Workspace{Account: &cp, Tenant: ten}, nil
}

func launcherHTML(restaurant string, ten *Tenant, surface *Surface, access bool, who string) string {
	name := html.EscapeString(restaurant)
	branch := html.EscapeString(ten.Branch)
	head := `<!doctype html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>` + name + ` — Zill Bill</title>
<style>
*{box-sizing:border-box;margin:0}body{font-family:Manrope,system-ui,-apple-system,sans-serif;background:linear-gradient(160deg,#F7F8F3,#EEF6D8);color:#101820;min-height:100vh;padding:32px 20px 56px}
.wrap{max-width:1080px;margin:0 auto}.brand{font-weight:800;font-size:22px;letter-spacing:-.02em}
.brand span{color:#7aa50f}h1{font-size:clamp(30px,4.5vw,46px);letter-spacing:-.03em;line-height:1.08;margin:28px 0 10px}
.lede{color:#64748B;font-size:17px;max-width:56ch}.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(240px,1fr));gap:18px;margin-top:36px}
.card{background:rgba(255,255,255,.85);border:1px solid #E3E7DC;border-radius:24px;padding:26px;box-shadow:0 18px 44px rgba(16,24,32,.08)}
.card h2{font-size:20px;letter-spacing:-.01em}.role{font-size:12px;font-weight:800;letter-spacing:.12em;text-transform:uppercase;color:#7aa50f}
.card p{color:#64748B;margin:10px 0 18px;font-size:15px;line-height:1.55}
.btn{display:inline-flex;align-items:center;min-height:44px;padding:10px 20px;border-radius:999px;background:#C8F546;color:#101820;font-weight:700;text-decoration:none}
.btn.ghost{background:#fff;border:1px solid #E3E7DC;margin-left:8px;cursor:pointer;font:inherit;font-weight:700}
.note{margin-top:28px;color:#64748B;font-size:14px}.foot{margin-top:44px;color:#64748B;font-size:14px}
:focus-visible{outline:3px solid #101820;outline-offset:2px}
</style></head><body><div class="wrap">
<p class="brand">Zill<span>Bill</span></p>`
	if !access {
		// Hosted Zill Bill login + staff PIN, tenant address par hi.
		// Rektrs/Keycloak login yahan kabhi nahi ayega.
		return head + `
<h1>` + name + `</h1>
<p class="lede">` + branch + ` · ` + html.EscapeString(ten.Slug) + `.` + TenantDomain + ` — sign in with your Zill Bill account, or enter the staff PIN set during setup.</p>
<div class="grid">
<article class="card"><p class="role">Owner</p><h2>Zill Bill account</h2>
<p>Use the same email and password as your Zill Bill dashboard.</p>
<a class="btn" href="https://` + TenantDomain + `/login">Log in</a></article>
<article class="card"><p class="role">Staff</p><h2>Staff PIN</h2>
<p>Cashier, kitchen and waiter team members enter the restaurant staff PIN.</p>
<form id="pinform"><input id="pin" inputmode="numeric" autocomplete="off" maxlength="6" placeholder="Staff PIN" style="min-height:44px;padding:10px 14px;border:1px solid #E3E7DC;border-radius:999px;font:inherit;margin-right:8px">
<button class="btn" type="submit">Open</button></form>
<p class="note" id="pinerr" role="alert"></p></article>
</div>
<p class="foot">Every Order. One System.</p>
</div><script>
document.getElementById("pinform").addEventListener("submit",async function(e){e.preventDefault();
var pin=document.getElementById("pin").value.trim();
var r=await fetch("/api/v1/tenant/pin",{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify({pin:pin})});
if(r.ok){var q=new URLSearchParams(location.search);location.href=q.get("returnTo")||"/pos/";}
else{var d=await r.json().catch(function(){return{}});document.getElementById("pinerr").textContent=d.error||"Wrong PIN";}});
</script></body></html>`
	}
	cards := ""
	for _, sf := range Surfaces {
		cards += `<article class="card"><p class="role">` + html.EscapeString(sf.Role) + `</p><h2>` +
			html.EscapeString(sf.Product) + `</h2><p>` + html.EscapeString(sf.Description) + `</p>` +
			`<a class="btn" href="` + sf.URL(ten.Slug) + `">Open</a>` +
			`<button class="btn ghost" type="button" data-copy="` + sf.URL(ten.Slug) + `">Copy link</button></article>`
	}
	return head + `
<h1>` + name + `</h1>
<p class="lede">` + branch + ` — choose your surface. Each role has its own link; share it with the team member who needs it. Staff use the PIN set during setup where prompted.</p>
<div class="grid">` + cards + `</div>
<p class="note">Owner? Manage your plan, trial and invoice from the <a href="https://app.` + TenantDomain + `/dashboard">Zill Bill dashboard</a>.</p>
<p class="foot">Every Order. One System.</p>
</div><script>document.querySelectorAll("[data-copy]").forEach(function(b){b.addEventListener("click",function(){navigator.clipboard&&navigator.clipboard.writeText(b.dataset.copy);b.textContent="Copied";setTimeout(function(){b.textContent="Copy link"},1600)})})</script>
</body></html>`
}
