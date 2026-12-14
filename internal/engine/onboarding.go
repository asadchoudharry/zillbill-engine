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
)

// Workspace is everything the dashboard shows for one identity.
type Workspace struct {
	Account      *Account
	Subscription *Subscription
	Tenant       *Tenant
	Invoice      *Invoice // latest
}

// WorkspaceByEmail returns the workspace linked to an identity email, or
// nil when onboarding has not happened yet.
func (s *Store) WorkspaceByEmail(email string) *Workspace {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return nil
	}
	if s.pg != nil {
		return s.workspaceByEmailPG(email)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var acc *Account
	for _, a := range s.Accounts {
		if a.Email == email {
			cp := *a
			acc = &cp
		}
	}
	if acc == nil {
		return nil
	}
	ws := &Workspace{Account: acc}
	for _, sub := range s.Subs {
		if sub.AccountID == acc.ID {
			cp := *sub
			ws.Subscription = &cp
		}
	}
	for _, t := range s.Tenants {
		if t.AccountID == acc.ID {
			cp := *t
			ws.Tenant = &cp
		}
	}
	for _, inv := range s.Invoices {
		if inv.AccountID == acc.ID && (ws.Invoice == nil || inv.CreatedAt.After(ws.Invoice.CreatedAt)) {
			cp := *inv
			ws.Invoice = &cp
		}
	}
	return ws
}

func (s *Store) workspaceByEmailPG(email string) *Workspace {
	ctx := context.Background()
	acc := &Account{}
	err := s.pg.QueryRow(ctx,
		`SELECT id,email,COALESCE(owner_name,''),restaurant_name,slug,created_at FROM accounts WHERE email=$1`, email).
		Scan(&acc.ID, &acc.Email, &acc.OwnerName, &acc.Restaurant, &acc.Slug, &acc.CreatedAt)
	if err != nil {
		return nil
	}
	ws := &Workspace{Account: acc}
	sub := &Subscription{}
	if err := s.pg.QueryRow(ctx,
		`SELECT id,account_id,status,COALESCE(plan_id,'growth'),sendqon_addon,monthly_paisa,trial_ends_at,current_period_end
		 FROM subscriptions WHERE account_id=$1 ORDER BY created_at DESC LIMIT 1`, acc.ID).
		Scan(&sub.ID, &sub.AccountID, &sub.Status, &sub.PlanID, &sub.SendqonAddon, &sub.MonthlyPaisa, &sub.TrialEndsAt, &sub.CurrentPeriodEnd); err == nil {
		ws.Subscription = sub
	}
	ten := &Tenant{}
	if err := s.pg.QueryRow(ctx,
		`SELECT id,account_id,slug,status,branch_name,tables_count FROM tenants WHERE account_id=$1 ORDER BY created_at DESC LIMIT 1`, acc.ID).
		Scan(&ten.ID, &ten.AccountID, &ten.Slug, &ten.Status, &ten.Branch, &ten.TablesCount); err == nil {
		ws.Tenant = ten
	}
	inv := &Invoice{}
	if err := s.pg.QueryRow(ctx,
		`SELECT id,account_id,amount_paisa,status,kind,COALESCE(period_start,created_at),COALESCE(period_end,created_at),created_at,paid_at
		 FROM invoices WHERE account_id=$1 ORDER BY created_at DESC LIMIT 1`, acc.ID).
		Scan(&inv.ID, &inv.AccountID, &inv.AmountPaisa, &inv.Status, &inv.Kind, &inv.PeriodStart, &inv.PeriodEnd, &inv.CreatedAt, &inv.PaidAt); err == nil {
		ws.Invoice = inv
	}
	return ws
}

// Onboard creates the workspace for a verified identity. Idempotent per
// email: a second call returns the existing workspace (existed=true)
// instead of creating a duplicate tenant.
func (s *Store) Onboard(email, name, restaurant, planID string, sendqon bool, ob Onboarding, now time.Time) (ws *Workspace, existed bool, err error) {
	if existing := s.WorkspaceByEmail(email); existing != nil && existing.Tenant != nil {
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
		if existing := s.WorkspaceByEmail(email); existing != nil && existing.Tenant != nil {
			return existing, true, nil
		}
		return nil, false, err
	}
	return &Workspace{Account: acc, Subscription: sub, Tenant: ten, Invoice: inv}, false, nil
}

// Surfaces are the role entry points on the tenant subdomain.
type Surface struct {
	ID          string `json:"id"`
	Role        string `json:"role"`
	Product     string `json:"product"`
	Path        string `json:"path"`
	Description string `json:"description"`
}

var Surfaces = []Surface{
	{ID: "pos", Role: "Cashier", Product: "Zill Bill POS", Path: "/pos", Description: "Counter till — take orders and settle bills."},
	{ID: "kitchen", Role: "Chef / Kitchen", Product: "Zill Bill Kitchen", Path: "/kitchen", Description: "Kitchen display — tickets oldest first."},
	{ID: "waiter", Role: "Waiter / Service", Product: "Zill Bill Connect", Path: "/waiter", Description: "Table ordering from the floor."},
	{ID: "pay", Role: "Payments", Product: "Zill Bill Pay", Path: "/pay", Description: "Checkout, split billing and settlement."},
	{ID: "owner", Role: "Owner / Manager", Product: "Zill Bill Insights", Path: "/owner", Description: "Sales, stock and live orders at a glance."},
}

func surfaceByPath(path string) *Surface {
	for i := range Surfaces {
		if Surfaces[i].Path == path {
			return &Surfaces[i]
		}
	}
	return nil
}

func dashboardView(sess *session, ws *Workspace, now time.Time) map[string]any {
	view := map[string]any{
		"authenticated": true,
		"user":          map[string]any{"email": sess.Email, "name": sess.Name, "master_admin": sess.MasterAdmin},
		"onboarded":     ws != nil && ws.Tenant != nil,
	}
	if ws == nil || ws.Tenant == nil {
		return view
	}
	plan, _ := PlanByID(ws.Subscription.PlanID)
	trialDaysLeft := 0
	if ws.Subscription.Status == "trial" {
		trialDaysLeft = int(time.Until(ws.Subscription.TrialEndsAt).Hours() / 24)
		if time.Until(ws.Subscription.TrialEndsAt) > 0 && trialDaysLeft < 1 {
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
			"url": "https://" + ws.Tenant.Slug + "." + TenantDomain + sf.Path,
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
	return view
}

var errNoSession = errors.New("login required")

// registerOnboardingRoutes wires the session-gated onboarding/dashboard
// endpoints and the tenant launcher pages.
func registerOnboardingRoutes(mux *http.ServeMux, s *Store, auth *authService) {
	mux.HandleFunc("POST /api/v1/onboarding", func(w http.ResponseWriter, r *http.Request) {
		sess := auth.sessionFromRequest(r)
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
		ws, existed, err := s.Onboard(sess.Email, sess.Name, in.Restaurant, planID, in.Sendqon, in.Onboarding, time.Now().UTC())
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		code := 201
		if existed {
			code = 200
		}
		view := dashboardView(sess, ws, time.Now().UTC())
		view["existed"] = existed
		writeJSON(w, code, view)
	})
	mux.HandleFunc("GET /api/v1/dashboard", func(w http.ResponseWriter, r *http.Request) {
		sess := auth.sessionFromRequest(r)
		if sess == nil {
			writeJSON(w, 401, map[string]any{"authenticated": false})
			return
		}
		writeJSON(w, 200, dashboardView(sess, s.WorkspaceByEmail(sess.Email), time.Now().UTC()))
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
		ten := s.TenantBySlug(slug)
		if slug == "" || ten == nil {
			writeJSON(w, 404, map[string]string{"error": "tenant not found"})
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

// serveTenantPage renders the launcher (surface=nil) or one surface entry
// page. Honest scope: this is the tenant's entry/launcher — the live
// POS/KDS application wiring lands behind these same links; the page
// never claims a surface is running when it is only the entry point.
func serveTenantPage(w http.ResponseWriter, r *http.Request, s *Store, auth *authService, surface *Surface) {
	slug := TenantSlugFromHost(r.Host)
	ten := s.TenantBySlug(slug)
	if slug == "" || ten == nil {
		writeJSON(w, 404, map[string]string{"error": "tenant not found"})
		return
	}
	restaurant := slug
	if ws := s.workspaceByTenant(ten); ws != nil && ws.Account != nil && ws.Account.Restaurant != "" {
		restaurant = ws.Account.Restaurant
	}
	// Who may open a surface: the tenant owner session (cookie is scoped
	// to .zillbill.com so it arrives on the tenant host too), the master
	// admin, or a staff PIN session for this tenant.
	access := false
	who := ""
	if auth != nil {
		if sess := auth.sessionFromRequest(r); sess != nil {
			if ws := s.workspaceByTenant(ten); sess.MasterAdmin || (ws != nil && ws.Account != nil && strings.EqualFold(ws.Account.Email, sess.Email)) {
				access = true
				who = sess.Email
			}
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

// workspaceByTenant finds the account behind a tenant (for display name).
func (s *Store) workspaceByTenant(ten *Tenant) *Workspace {
	if s.pg != nil {
		acc := &Account{}
		err := s.pg.QueryRow(context.Background(),
			`SELECT id,email,COALESCE(owner_name,''),restaurant_name,slug,created_at FROM accounts WHERE id=$1`, ten.AccountID).
			Scan(&acc.ID, &acc.Email, &acc.OwnerName, &acc.Restaurant, &acc.Slug, &acc.CreatedAt)
		if err != nil {
			return nil
		}
		return &Workspace{Account: acc, Tenant: ten}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if acc, ok := s.Accounts[ten.AccountID]; ok {
		cp := *acc
		return &Workspace{Account: &cp, Tenant: ten}
	}
	return nil
}

func launcherHTML(restaurant string, ten *Tenant, surface *Surface, access bool, who string) string {
	name := html.EscapeString(restaurant)
	branch := html.EscapeString(ten.Branch)
	base := "https://" + ten.Slug + "." + TenantDomain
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
	if surface != nil {
		if access {
			return head + surfaceWorkspaceHTML(restaurant, ten, surface, who)
		}
		loginURL := "https://app." + TenantDomain + "/?login=1&return=" + base + surface.Path
		return head + `
<h1>` + html.EscapeString(surface.Product) + `</h1>
<p class="lede"><strong>` + name + `</strong> · ` + branch + ` — ` + html.EscapeString(surface.Role) + ` surface. Enter the staff PIN set during setup, or sign in with the owner account. You will stay on this surface.</p>
<div class="grid"><article class="card"><p class="role">` + html.EscapeString(surface.Role) + `</p>
<h2>Staff PIN</h2>
<form id="pinForm"><label for="pin">PIN</label>
<input id="pin" name="pin" inputmode="numeric" autocomplete="off" maxlength="6" style="display:block;width:100%;min-height:48px;margin:10px 0 14px;padding:10px 14px;border:1px solid #CBD5C0;border-radius:14px;font:inherit;font-size:20px;letter-spacing:.3em">
<button class="btn" type="submit">Open ` + html.EscapeString(surface.Product) + `</button>
<p id="pinError" role="alert" style="color:#B42318;margin-top:12px" hidden></p></form>
<p style="margin-top:18px"><a class="text-link" href="` + loginURL + `">Owner sign-in</a> · <a class="text-link" href="` + base + `/">All surfaces</a></p></article></div>
<p class="foot">Every Order. One System.</p>
</div><script>
document.getElementById("pinForm").addEventListener("submit",function(e){e.preventDefault();
var pin=document.getElementById("pin").value.trim();
fetch("/api/v1/tenant/pin",{method:"POST",credentials:"same-origin",headers:{"Content-Type":"application/json"},body:JSON.stringify({pin:pin})})
.then(function(r){return r.json().catch(function(){return{}}).then(function(d){
if(r.ok&&d.authenticated){window.location.reload();return;}
var el=document.getElementById("pinError");el.textContent=d.error||"Wrong PIN — try again.";el.hidden=false;});})
.catch(function(){var el=document.getElementById("pinError");el.textContent="Network error — try again.";el.hidden=false;});});
</script></body></html>`
	}
	cards := ""
	for _, sf := range Surfaces {
		cards += `<article class="card"><p class="role">` + html.EscapeString(sf.Role) + `</p><h2>` +
			html.EscapeString(sf.Product) + `</h2><p>` + html.EscapeString(sf.Description) + `</p>` +
			`<a class="btn" href="` + base + sf.Path + `">Open</a>` +
			`<button class="btn ghost" type="button" data-copy="` + base + sf.Path + `">Copy link</button></article>`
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
