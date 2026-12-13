# Zillbill Engine (ZB-1)

Restaurant-only SaaS control plane for zillbill.com. No ERPNext/Frappe.
Signup, package (Rs 12,000/mo single branch unlimited users, Sendqon add-on
Rs 3,000/mo), 3-day trial, invoice/billing, tenant provisioning, super admin
(asadchoudhary@rektrs.com). Own data store; deploys as separate service.
Launch only on owner go-ahead.

## Identity (ZB-2)

Keycloak realm `zillbill` on the existing identity service
(issuer `https://login.rektrs.com/realms/zillbill` until ZB-4 domain work),
theme `theme/zillbill/` in this repo, confidential client `zillbill-engine`
with an audience mapper for `zillbill-engine`. Engine admin endpoints
validate Keycloak JWTs (RS256/JWKS, issuer + audience + expiry, master-admin
email claim) when `ZILLBILL_OIDC_ISSUER` is set; the `X-Admin-Email` header
check is loopback/dev only and must stay off once public. Owed before
launch: zillbill SMTP sender + verify-email on, real redirect URIs (ZB-4).

## Store (Postgres hardening)

Production persistence is Postgres via `ZILLBILL_DATABASE_URL`
(tables: accounts, subscriptions, invoices, tenants; idempotent
migrations on startup). On the VPS it runs as its own small container
`zillbill-postgres` (postgres:16-alpine, loopback 127.0.0.1:55433, own
volume `zillbill-pgdata`, app role `zillbill_app` non-superuser owning only
the `zillbill_engine` database) — fully isolated from the restaurant POS
Postgres cluster. The JSON file store (`ZILLBILL_STORE`) remains only as a
dev/test fallback when no DSN is set; with a DSN configured the engine
fails fast if Postgres is unreachable instead of splitting data.
Integration test: `ZILLBILL_TEST_DATABASE_URL=<throwaway db> go test ./...`
(truncates tables — never point it at production).

## Backend completion (ZB-5, 2026-12-14)

- Onboarding saved at signup: owner name, branch name, tables count, first
  menu items, staff PIN (salted PBKDF2 hash only, never returned).
- Billing cycle (`RunBilling`, hourly ticker + `POST /api/v1/admin/billing/run`):
  trial/period expiry suspends the tenant, generates one renewal invoice per
  expired period, queues reminders (`reminders` table; dispatch waits for the
  SMTP sender). Mark-paid reactivates, unsuspends, extends one month from the
  later of now / period end. All steps idempotent.
- `GET /api/v1/tenant/{slug}/access` — tenant gate for subdomain routing.
- `GET /api/v1/admin/demo-requests` — master-admin lead list.
- Per-IP rate limits on signup/demo (10/hour) and login (30/10min).
- DB backup: local daily dump plus additive R2/restic leg
  (`zillbill-r2-backup.timer`, tags zillbill/daily) in the same restic repo.
