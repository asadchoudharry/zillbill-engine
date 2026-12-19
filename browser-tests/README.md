# Zill Bill browser acceptance readiness

## GitHub Actions configuration

Configure these names only in repository settings; never place values in commits, issue comments, chat, or workflow logs.

### Repository variable
- `ZILLBILL_E2E_ENABLED`
- `ZILLBILL_E2E_DISPOSABLE_ACCOUNT` (must be `true` when enabled; operator confirms isolated backend and dedicated disposable account)

Required value to enable application integration tests: `true`.

### Repository Actions secrets
- `ZILLBILL_E2E_BASE_URL`
- `ZILLBILL_E2E_EMAIL`
- `ZILLBILL_E2E_PASSWORD`
- Optional only when the disposable tenant enforces Turnstile on password login: `ZILLBILL_E2E_TURNSTILE_TOKEN`

Pre-seed the dedicated test account in the disposable tenant with password login enabled. If the tenant enforces Turnstile on the login API, configure the optional `ZILLBILL_E2E_TURNSTILE_TOKEN` secret with a disposable-environment test token; otherwise leave it unset. Do not weaken or bypass production Turnstile configuration.

Use a dedicated disposable HTTPS Zill Bill tenant host in the form `e2e-<isolated-test-tenant>.zillbill.com` and a dedicated test account. The engine sets the session cookie on `.zillbill.com`; therefore an unrelated domain cannot validate the production cookie-domain behaviour. The workflow accepts only HTTPS hosts beginning `e2e-` under `.zillbill.com`, and rejects the apex and ordinary production hosts. Route that dedicated hostname to an isolated disposable backend/database; do not point it at production data. Do not use production credentials or a live customer account.

## Skip-to-run conditions

- If `ZILLBILL_E2E_ENABLED` is not exactly `true`, all four application tests are skipped intentionally. The credential-free Chromium cookie mechanics test still runs.
- If the variable is `true`, all three secrets and disposable-account confirmation must be present or the workflow fails during preflight before launching Chromium against the app.
- The base URL must be HTTPS and its hostname must begin `e2e-` and end in `.zillbill.com` (for example, a dedicated `e2e-...` tenant). This is required because the engine's auth cookie is scoped to `.zillbill.com`; unrelated host domains cannot exercise the real cookie scope. The hostname must route to an isolated disposable backend, not production. Use the origin URL only (no embedded credentials, nonstandard port, path, query or fragment).
- After configuration, push a change under `.github/workflows/zillbill-browser-auth.yml` or `browser-tests/**`, or manually dispatch the workflow. No secret values are required in chat.

## Application acceptance assertions

1. Login returns HTTP 200 and sets a session cookie scoped to the configured host or its parent domain.
2. Chromium retains a valid parent-domain cookie and a distinct stale host-only cookie with the same name. The stale host-only cookie is created with Playwright's `url` option only (no separate `path`), which is required by the Playwright cookie API.
3. Both values appear in the outgoing Cookie request header.
4. `/api/v1/auth/me` remains HTTP 200 when both cookie values are present, proving the stale cookie does not shadow the valid session.
5. Logout returns HTTP 200, invalidates host-only and parent-domain cookie scopes, and subsequent `/api/v1/auth/me` returns HTTP 401.
6. Current managed-session revocation returns HTTP 200, invalidates both cookie scopes, and subsequent `/api/v1/auth/me` returns HTTP 401.
7. B06: two fresh independent browser contexts; individual revocation invalidates only the selected context. The current context remains authenticated.
8. B07: three fresh independent browser contexts; bulk revocation removes exactly the two other sessions, leaving the current one authenticated.

Before either operation, the list must contain exactly the sessions created by the test; unexpected sessions fail the test before revocation. Use a dedicated account with no concurrent users or workflows. Each new context is closed and any remaining authenticated test session logged out. B06/B07 use strict HTTPS and a minimal browser document with real same-origin API calls, not a mocked backend.

## Evidence retention

- Playwright tracing is enabled for synthetic cookie mechanics only; disabled at the application-test file scope to avoid recording credentials or session identifiers. Application tests require valid HTTPS certificates.
- HTML report and `test-results/` (including trace ZIPs) are uploaded as a GitHub Actions artifact even when tests fail.
- Artifact retention: 14 days.
- A skipped application test is NOT RUN, never PASS.


## Fail-closed zero-skip enforcement

- The Playwright application tests skip only when `ZILLBILL_E2E_ENABLED` is not exactly `true`.
- When enabled, missing base URL/email/password, missing disposable-account confirmation or a URL outside the isolated HTTPS `e2e-*.zillbill.com` namespace fails in both workflow preflight and Playwright `beforeAll`; missing config cannot turn enabled tests into skipped tests.
- `npm run test:ci` validates the JSON result after Playwright exits:
  - Disabled mode: exactly 5 tests discovered, 1 passed mechanics test, 4 intentional app skips.
  - Enabled mode: exactly 5 tests discovered, all 5 passed, zero skipped.
- A failed assertion, unexpected skip, missing/duplicate scenario title, or test-count drift fails the workflow. The artifact upload still runs through `if: always()`.
- No secrets or test values are emitted by the assertion script.
