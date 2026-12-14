package engine

// Tenant subdomain routing (ZB-4): every provisioned tenant owns
// <slug>.zillbill.com. Caddy terminates TLS with on-demand certificates
// gated by /internal/tls-ask (loopback only) so certificates are only
// issued for real tenants, never for arbitrary hostnames.

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
)

// TenantDomain is the parent domain tenant subdomains live under.
const TenantDomain = "zillbill.com"

// ReservedSlugs can never be tenant slugs: platform hosts and names that
// would collide with infrastructure or future services.
var ReservedSlugs = map[string]bool{
	"app": true, "api": true, "www": true, "login": true, "admin": true,
	"auth": true, "account": true, "accounts": true, "billing": true,
	"support": true, "help": true, "docs": true, "blog": true,
	"mail": true, "smtp": true, "imap": true, "pop": true, "ftp": true,
	"cdn": true, "static": true, "assets": true, "status": true,
	"demo": true, "test": true, "staging": true, "stage": true,
	"dev": true, "internal": true, "zillbill": true,
	// "rektrs" is deliberately NOT reserved: owner order 2026-12-14
	// provisions the demo tenant at rektrs.zillbill.com.
	"pos": true, "kds": true, "kitchen": true, "pay": true,
	"connect": true, "insights": true, "platform": true, "portal": true,
	"console": true, "dashboard": true, "onboarding": true, "signup": true,
}

func IsReservedSlug(slug string) bool { return ReservedSlugs[slug] }

// TenantSlugFromHost extracts the tenant slug from a Host header value.
// It returns "" for the apex, platform hosts (app/api/www/...), deeper
// subdomains and foreign domains.
func TenantSlugFromHost(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if name, _, err := net.SplitHostPort(h); err == nil {
		h = name
	}
	suffix := "." + TenantDomain
	if !strings.HasSuffix(h, suffix) {
		return ""
	}
	label := strings.TrimSuffix(h, suffix)
	if label == "" || strings.Contains(label, ".") || IsReservedSlug(label) {
		return ""
	}
	return label
}

// TenantBySlug returns the tenant for a slug, or nil when none exists.
func (s *Store) TenantBySlug(slug string) *Tenant {
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" || IsReservedSlug(slug) {
		return nil
	}
	if s.pg != nil {
		return s.tenantBySlugPG(slug)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.Tenants {
		if t.Slug == slug {
			cp := *t
			return &cp
		}
	}
	return nil
}

func (s *Store) tenantBySlugPG(slug string) *Tenant {
	t := &Tenant{}
	var menuJSON []byte
	err := s.pg.QueryRow(context.Background(),
		`SELECT id,account_id,slug,status,branch_name,tables_count,menu_items,staff_pin_hash FROM tenants WHERE slug=$1`, slug).
		Scan(&t.ID, &t.AccountID, &t.Slug, &t.Status, &t.Branch, &t.TablesCount, &menuJSON, &t.StaffPINHash)
	if err != nil {
		return nil
	}
	_ = json.Unmarshal(menuJSON, &t.MenuItems)
	return t
}

var ErrReservedSlug = errors.New("reserved slug")

// tenantPublicView is the only tenant shape exposed publicly: no account
// id, no email, nothing an unauthenticated visitor should not see.
func tenantPublicView(t *Tenant) map[string]any {
	return map[string]any{
		"slug":        t.Slug,
		"status":      t.Status,
		"branch_name": t.Branch,
		"url":         "https://" + t.Slug + "." + TenantDomain,
	}
}

func isLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
