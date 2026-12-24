# Zill Bill browser acceptance readiness

## GitHub Actions configuration

Configure these names only in repository settings; never place values in commits, issue comments, chat, or workflow logs.

### Repository variable
- `ZILLBILL_E2E_ENABLED`
- `ZILLBILL_E2E_DISPOSABLE_ACCOUNT` (must be `true` when enabled; operator confirms isolated backend and dedicated disposable account)

Required value to enable application integration tests: `true`.

### Additional repository variables for real UI coverage
- `ZILLBILL_E2E_UI_EMAIL_SELECTOR`
- `ZILLBILL_E2E_UI_PASSWORD_SELECTOR`
- `ZILLBILL_E2E_UI_SUBMIT_SELECTOR`
- `ZILLBILL_E2E_UI_AUTHENTICATED_SELECTOR`
- `ZILLBILL_E2E_UI_IDENTITY_SELECTOR`
- `ZILLBILL_E2E_UI_ERROR_SELECTOR`

These selector values must be supplied by the owner from the actual deployed UI. The test intentionally does not guess selectors or fabricate an application DOM.

### Repository Actions secrets
- `ZILLBILL_E2E_BASE_URL` (isolated app UI origin, e.g. owner-provisioned `e2e-app` host)
- `ZILLBILL_E2E_API_URL` (isolated API origin, e.g. owner-provisioned `e2e-api` host; browser requests use credentialed CORS)
- `ZILLBILL_E2E_EMAIL`
- `ZILLBILL_E2E_PASSWORD`
- Optional only when the disposable tenant enforces Turnstile on password login: `ZILLBILL_E2E_TURNSTILE_TOKEN`

Pre-seed the dedicated test account in the disposable tenant with password login enabled. If the tenant enforces Turnstile on the login API, configure the optional `ZILLBILL_E2E_TURNSTILE_TOKEN` secret with a disposable-environment test token; otherwise leave it unset. Do not weaken or bypass production Turnstile configuration.

Use a dedicated disposable HTTPS Zill Bill tenant host in the form `e2e-<isolated-test-tenant>.zillbill.com` and a dedicated test account. The engine sets the session cookie on `.zillbill.com`; therefore an unrelated domain cannot validate the production cookie-domain behaviour. The workflow accepts only HTTPS hosts beginning `e2e-` under `.zillbill.com`, and rejects the apex and ordinary production hosts. Route that dedicated hostname to an isolated disposable backend/database; do not point it at production data. Do not use production credentials or a live customer account.

## Skip-to-run conditions

- If `ZILLBILL_E2E_ENABLED` is not exactly `true`, all thirteen application tests are skipped intentionally. All four credential-free Chromium mechanics fixtures and eight mocked auth-contract fixtures still run.
- If the variable is `true`, all three secrets and disposable-account confirmation must be present or the workflow fails during preflight before launching Chromium against the app.
- The base URL must be HTTPS and its hostname must begin `e2e-` and end in `.zillbill.com` (for example, a dedicated `e2e-...` tenant). This is required because the engine's auth cookie is scoped to `.zillbill.com`; unrelated host domains cannot exercise the real cookie scope. The hostname must route to an isolated disposable backend, not production. Use the origin URL only (no embedded credentials, nonstandard port, path, query or fragment).
- After configuration, Muse must manually dispatch the authenticated workflow on the selected exact candidate. Source pushes do not automatically launch credentialed tests; the isolated fixture workflow runs the credential-free checks. No secret values are required in chat.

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

## Browser contract extension (source preparation)

B01, B02 and B03 now have owner-gated application API scenarios using the same assertions as the intercepted browser fixtures. They validate one effective session, the returned disposable non-admin identity and future-expiring domain cookie, generic invalid-credential rejection with no extra session, and session identity continuity after reload and a second tab. Cleanup checks the backend logout response, cleared cookies and unauthenticated state. They use a minimal same-origin document, not UI landing/selector assertions. B02 uses a single wrong-password attempt on the dedicated disposable account; confirm the account's lockout budget and reset state before dispatch. Each case requires an otherwise session-free account and verified cleanup.

The separate `mock-auth-contract.spec.mjs` suite covers B01–B03, B08–B12 with a deterministic in-memory HTTP model on reserved `.test` origins. All requests are intercepted; unknown requests abort. These scenarios check the browser/API assertion plumbing, not engine storage or application UI. B01 also verifies that a stale host-only cookie is removed on login. B08 models wrong-current and weak-new-password rejection, explicit old/new password behavior and preservation of a second synthetic identity's credentials and session; B09 models credential-store and session-issuance HTTP 503, failed individual/current/bulk revocation and password-change writes with independent exact-mutation retries, and stale-first cookie lookup plus lookup/deletion HTTP 503 with two valid same-name cookies (including different identities). The fixture checks exact error bodies, absence of Set-Cookie on failures, unchanged cookie/session/credential snapshots, recovery, replay rejection and independent-session preservation; B10 models sibling origin identity, cookie clearing and logout; B11 models server-side expiry while Chromium still retains a stale cookie, failed expired-row cleanup (503, no Set-Cookie or state mutation), expired-first duplicate-cookie rejection without fallback, recovery to the valid domain token only after cleanup, old-token rejection after reload, a deterministic stale-expiry snapshot racing a same-token in-memory refresh (the stale request is rejected without deleting the refreshed row or clearing cookies, and subsequent lookups succeed), and independent fresh-session preservation; B12 models parallel independent session lifecycle, cross-account list/revocation isolation, idempotent logout and stale-cookie rejection. The model is not a backend implementation or a failure-injection endpoint.

The isolated workflow separately retains a four-mechanics summary and an eight-mocked-contract summary, each with exact candidate identity and distinct scope. No credentials, live targets, deployment commands or acceptance claims are included. B08–B12 still require owner-approved actual environment controls and independent deployed evidence; the B10 opt-in guard remains fail closed.

## Evidence retention

- Playwright tracing is enabled for synthetic cookie mechanics only; disabled at the application-test file scope to avoid recording credentials or session identifiers. Application tests require valid HTTPS certificates.
- HTML report and `test-results/` (including trace ZIPs) are uploaded as a GitHub Actions artifact even when tests fail.
- Artifact retention: 14 days.
- A skipped application test is NOT RUN, never PASS.


## Fail-closed zero-skip enforcement

- The Playwright application tests skip only when `ZILLBILL_E2E_ENABLED` is not exactly `true`.
- When enabled, missing base URL/email/password, missing disposable-account confirmation or a URL outside the isolated HTTPS `e2e-*.zillbill.com` namespace fails in both workflow preflight and Playwright `beforeAll`; missing config cannot turn enabled tests into skipped tests.
- `npm run test:ci` validates the JSON result after Playwright exits:
  - Disabled mode: exactly 25 tests discovered, 12 passed credential-free fixtures (4 mechanics and 8 mock contracts), 13 intentional app skips.
  - Enabled mode: exactly 25 tests discovered, all 25 passed, zero skipped (not full B01–B12 acceptance).
- A failed assertion, unexpected skip, missing/duplicate scenario title, or test-count drift fails the workflow. The artifact upload still runs through `if: always()`.
- No secrets or test values are emitted by the assertion script.

## B10–B12 hermetic supporting fixtures

These checks always run; all requests are fulfilled or aborted by Playwright on reserved synthetic origins, without network access or application secrets.

- B10 fixture: host-only isolation, sibling-domain scope, unrelated-origin exclusion, cookie attributes and domain-cookie clearing.
- B11 fixture: browser wall-clock cookie expiry and independent fresh-context retention. It does not establish backend expiry/cleanup behavior.
- B12 fixture: simultaneous synthetic clearing responses across two tabs and independent-context retention after reload. It does not establish backend concurrency or transactional behavior.

These are browser-mechanics regressions, not deployed application acceptance. B10 requires both owner-confirmed HTTPS origins on the same isolated backend and verified cookie policy. B11 requires an isolated server expiry/refresh control; B12 requires the exact disposable build and verified synthetic session cleanup. The real scenarios remain NOT RUN until their separately required evidence is obtained. Existing B10 workflow configuration names are reserved for that later acceptance. Keep `ZILLBILL_E2E_B10_ENABLED` unset/false: preflight and the result assertion deliberately reject `true` until the real isolated acceptance runner is implemented. No real B10 request is made by the fixtures.

## Owner-gated deployed evidence handoff (B10–B12)

The offline validator in `validate-deployed-evidence.mjs` and blank template in `../docs/testing/B10_B12_EVIDENCE_TEMPLATE.json` prepare a separate Muse review record. Copy the template into a private local evidence directory (never commit a filled record). Supply the candidate SHA independently, then validate the sanitized record:

```sh
npm run validate:deployed-evidence -- /path/to/private/record.json EXPECTED_FULL_COMMIT_SHA
```

The validator reads only local JSON, checks exact candidate/deployment identity, owner/environment attestations, expected cookie policy, distinct B10 origin aliases, B11/B12 outcome checks, UTC times, cleanup, and separate redacted evidence SHA-256 digests. It does not contact hosts, run a test, read credentials or attest that an artifact exists. A structurally complete PASS claim package is only ready for independent Muse review. Exit 2 means incomplete/NOT RUN, 1 means invalid or recorded FAIL, 0 means review-ready claims; none of these is release approval. Keep raw URLs, credentials, cookies, headers, account IDs and raw traces out of the record. All real B01–B12 outcomes still require independent deployed evidence.

### Independent local artifact-integrity check

After structural validation, Muse may verify the privately retained, already-redacted files against the record, without contacting a deployment:

```sh
npm run verify:deployed-evidence-artifacts -- /path/to/private/record.json EXPECTED_FULL_COMMIT_SHA /path/to/private/artifacts
```

Use a private stable directory with no concurrent writers. File names are fixed: `owner-approval.redacted` and `B10-browser.redacted`, `B10-backend.redacted`, `B10-cleanup.redacted` (equivalently for B11 and B12). Supply only the declared, separately redacted evidence; do not use raw traces, credentials, cookies or production data. The verifier checks SHA-256 of each declared file and owner approval, rejects missing, changed, empty, oversized or linked files, and does not enumerate unrelated files. The record limit is 64 KiB and artifact limit is 16 MiB per file. It does not establish authenticity, whether the files were correctly redacted, or whether execution occurred. Exit 0 means structural and byte-integrity checks pass for review-ready claims; 1 means invalid, integrity failure or recorded FAIL; 2 means incomplete/NOT RUN. An integrity PASS is never a deployed acceptance PASS.

### Full B01–B12 private review scope

Use the blank version-2 template at `../docs/testing/SESSION_BROWSER_EVIDENCE_TEMPLATE.json` for the entire acceptance evidence package. It adds B01–B09 outcome checks and explicit confirmations for the second synthetic account, password-change scope and isolated storage-failure control. The version-1 B10–B12 template remains valid for subset review only.

Run both commands with the independently supplied candidate SHA and `--require-full` for the full gate:

```sh
npm run validate:deployed-evidence -- /path/to/private/record.json EXPECTED_FULL_COMMIT_SHA --require-full
npm run verify:deployed-evidence-artifacts -- /path/to/private/record.json EXPECTED_FULL_COMMIT_SHA /path/to/private/artifacts --require-full
```

The full mode requires exactly B01 through B12 and rejects a version-1 subset. Fixed evidence filenames follow the same convention for every scenario, e.g. `B01-browser.redacted`. The structural result marks `fullScopeClaimsReady`; the byte-integrity result marks `fullReviewHandoffReady`. A true value means only that all twelve recorded PASS claims meet the applicable offline checks; it is not independent acceptance. The existing exit code convention is unchanged. Do not run any deployed scenario or fill the template until Muse confirms the isolated exact build, scope, approvals and cleanup.

Both offline CLI commands require a nonempty, regular UTF-8 JSON file, independently bounded to 64 KiB. They reject linked files, malformed bytes and invalid JSON without echoing the local filename or evidence content. Use a stable private directory and ordinary unlinked files. Neither command performs live tests.

The [Muse independent review record](../docs/testing/SESSION_BROWSER_MUSE_REVIEW_CHECKLIST.md) is the final private handoff checklist. It distinguishes successful source CI and offline validation from independently verified deployed scenario outcomes; its blank state is NOT READY.

Both offline CLI JSON outputs include `recordSha256`, computed from the exact bounded record bytes parsed in that invocation. Retain the results privately and require an exact digest match between the two outputs and the reviewed manifest. If the record changes, rerun both checks and review the new snapshot. A digest match establishes byte identity only, not authenticity, execution or acceptance.

The offline evidence-document consistency workflow checks committed blank manifests, runbook and review checklist together. It runs on relevant document changes without running browser scenarios or contacting any deployed target. The same consistency tests are included in `npm run test:guards`. REPORT-only changes do not trigger this workflow.

Offline manifest parsing rejects repeated JSON member names, including equivalent escaped spellings, before accepting any structured claim. A rejected manifest must be corrected by its owner and independently reviewed as a new snapshot; no acceptance result is inferred.
