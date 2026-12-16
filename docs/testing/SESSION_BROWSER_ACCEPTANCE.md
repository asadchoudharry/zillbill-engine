# Durable Session Browser Acceptance Plan

Status: PREPARATION ONLY — NOT EXECUTED — NOT PRODUCTION ACCEPTANCE

This plan is deliberately separate from Go unit tests, PostgreSQL integration tests and httptest. A passing source-level suite does not establish browser cookie behavior or real login/logout acceptance.

## Owner-provided disposable HTTPS environment

Before execution, the owner must provide a disposable, isolated HTTPS deployment with:
- A test-only tenant and synthetic test identities; no production customer records.
- The intended public app hostname and the actual authentication/API hostname(s).
- TLS certificates valid for every hostname used by the browser.
- The configured cookie domain and intended host-only/domain cookie policy.
- A disposable PostgreSQL database initialized with the exact candidate migration/schema.
- A test account with a known password and a second synthetic account for cross-account cookie tests.
- A way to reset the test database and revoke all test sessions after execution.
- Browser automation access (Playwright) to the deployed app, with no production credentials or secret values copied into logs.

Secrets must be injected by the owner through the CI secret store. Reports must identify secret variable names only, never values.

## Exact candidate identity

Record before running:
- Repository: asadchoudharry/zillbill-engine
- Branch: chatgpt/auth-session-durability-20261215
- Source commit SHA: required
- Deployment image/build identifier: required
- Database migration/schema version: required
- App and API hostnames: required
- Cookie Domain/Path/Secure/HttpOnly/SameSite policy: required
- Browser and Playwright versions: required

If any item is absent, mark the affected scenario NOT RUN.

## Browser acceptance scenarios

1. **Fresh login** — submit valid synthetic credentials; verify successful authenticated landing, one effective session, cookie flags, expected domain scope, and no duplicate active session.
2. **Invalid login** — submit an invalid password; verify generic rejection, no authenticated UI, no new session, and no leaked identity details.
3. **Session persistence** — reload and open a second tab; verify session lookup and authenticated state remain consistent.
4. **Logout** — logout from one tab; verify both host-only and domain cookie scopes are invalidated as designed, server-side rows are removed, and refresh/navigation cannot restore the session.
5. **Duplicate cookie scopes** — seed host-only and domain cookies for the same name; verify deterministic lookup, logout removes both scopes, and no stale cookie re-authenticates.
6. **Individual revocation** — revoke a second synthetic device session; verify the target session is rejected while the current session remains valid.
7. **Bulk revocation** — revoke all other sessions; verify only the current session remains valid.
8. **Password change** — change password in the current session; verify the current session remains, other sessions fail, old password fails and new password succeeds in a new browser context.
9. **Storage failure** — in an isolated test-only failure-injection deployment, force durable-store failure; verify HTTP 503 and no premature cookie clearing or partial UI success.
10. **Cross-subdomain behavior** — repeat login/logout from every intended hostname and verify host-only versus parent-domain cookie behavior.
11. **Expiry** — expire a synthetic session; verify server rejects it, cleanup does not delete a concurrently refreshed session, and browser state is not left falsely authenticated.
12. **Concurrency** — run concurrent login/logout, individual/bulk revoke and multi-cookie logout from separate browser contexts; verify no resurrection, stale authorization or deadlock.

## Evidence required per scenario

Record PASS/FAIL/NOT RUN, exact source SHA, deployed build identifier, browser version, scenario identifier, sanitized HTTP status/result, cookie attributes with cookie values redacted, relevant synthetic database row counts, screenshots or Playwright traces with credentials and cookie values redacted, and timestamps.

A scenario is PASS only when executed against the identified deployed exact-HEAD build. Unit tests, mock requests, handler tests and PostgreSQL integration tests are supporting evidence, not substitutes.

## Release gate

- Any FAIL blocks acceptance.
- Any NOT RUN leaves the browser acceptance gate incomplete.
- Do not mark production READY until all required scenarios pass on the exact deployed candidate and Muse completes its independent release gate.
- This document does not authorize production deployment or customer-data testing.


## Execution preflight contract (preparation only)

The following are proposed environment-variable NAMES for the owner/CI operator to configure. They are not evidence that values exist, and no values are included in this repository. The owner may map existing secret names to these names in the CI environment; never commit secret values.

Required non-secret identifiers/configuration:
- `ZILLBILL_E2E_APP_URL` — owner-provided deployed application origin.
- `ZILLBILL_E2E_AUTH_URL` — owner-provided authentication/API origin.
- `ZILLBILL_E2E_SOURCE_SHA` — exact source commit deployed.
- `ZILLBILL_E2E_BUILD_ID` — immutable deployed build/image identifier.
- `ZILLBILL_E2E_SCHEMA_VERSION` — deployed database migration/schema identifier.
- `ZILLBILL_E2E_COOKIE_DOMAIN` — expected cookie domain policy identifier/value, if a Domain attribute is configured.
- `ZILLBILL_E2E_COOKIE_POLICY` — documented expected Path/Secure/HttpOnly/SameSite and host-only/domain policy.
- `ZILLBILL_E2E_BROWSER` — browser family/version identifier.
- `ZILLBILL_E2E_PLAYWRIGHT_VERSION` — Playwright version identifier.

Owner-managed secret inputs (names only; values must be injected through CI secret storage):
- `ZILLBILL_E2E_PRIMARY_EMAIL`
- `ZILLBILL_E2E_PRIMARY_PASSWORD`
- `ZILLBILL_E2E_SECONDARY_EMAIL`
- `ZILLBILL_E2E_SECONDARY_PASSWORD`
- `ZILLBILL_E2E_DATABASE_URL` — only if the evidence collector needs direct read-only access to the disposable test database; never use a production database URL.

Preflight must fail closed and mark all scenarios NOT RUN unless both origins are valid HTTPS origins, the deployed source SHA exactly matches the candidate SHA, build and schema identifiers are present, owner-approved cookie policy is supplied, both synthetic accounts are confirmed, and the disposable database reset/cleanup process is available. This document intentionally does not define application route paths, selectors, tenant IDs, endpoints or credentials; those must be discovered/confirmed from the actual owner-provided deployment and application build rather than guessed.

Before running any scenario:
1. Verify DNS/TLS for each owner-supplied hostname and confirm the certificate hostname matches.
2. Verify the app and auth/API origins belong to the same approved disposable environment.
3. Verify deployed source SHA and build identifier against the intended candidate.
4. Verify the schema/migration version and reset procedure.
5. Verify the two accounts are synthetic and isolated; test credentials are injected only as CI secrets.
6. Verify cookie policy and record expected host-only/domain behavior without recording cookie values.
7. Verify Playwright/browser versions and screenshot/trace redaction.
8. Run scenarios 1–12 from this plan; record per-scenario status, exact build SHA, sanitized result, and redacted evidence.
9. Reset the disposable database and revoke all test sessions after execution; confirm cleanup.

A missing variable, invalid HTTPS origin, SHA/build mismatch, schema mismatch, missing test identity, or unavailable cleanup is a preflight blocker, not a scenario failure and not a browser PASS. Keep browser acceptance NOT RUN until a real deployed browser session has executed each scenario.
