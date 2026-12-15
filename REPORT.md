# Zill Bill delivery report — 2026-12-15

## Context-aware workspace snapshot and fail-closed dashboard/onboarding reads

Repository: asadchoudharry/zillbill-engine
Branch: chatgpt/tenant-lookup-errors
Preserved parent: 6b6a04d8ec27829148adc19afbefd6f67f56eba2
Implementation: 5121db8fd0bd9ca4231755a8b66b6b91f687052b
Onboard call-site migration: e8a6cc4b2ab708a71035e14e664e1f963cc455fd
Workspace JSON/PostgreSQL regression coverage: 94aad03b19b8d4137cdd895afa500d87b3f02ca4
Additional duplicate-account and malformed-menu coverage: f2bbea846cc2f19ac58044009348bb32ee999428
Final report update: pending.

### Delivered

- Replaced nil-only `WorkspaceByEmail(email)` with `WorkspaceByEmail(ctx, email) (*Workspace, error)` and context-aware `workspaceByEmailPG(ctx, email)`.
- Added `ErrWorkspaceNotFound` for a genuinely absent account and `ErrWorkspaceUnavailable` for storage, query, scan, malformed-data, duplicate-account and required-relation failures. Request cancellation/deadline is propagated.
- PostgreSQL workspace retrieval now runs in one read-only `REPEATABLE READ` transaction, reading account, required subscription, required tenant and optional latest invoice from one snapshot. Query, scan, JSON decode and commit failures are not converted into an empty workspace.
- JSON-store retrieval holds the store lock for the whole snapshot, detects nil/duplicate/incomplete records, selects the latest subscription by period end then ID, the canonical tenant by slug then ID, and latest invoice by created time then ID. Returned account/subscription/tenant/menu/invoice/paid-at values are copied; the account password hash is omitted.
- `GET /api/v1/dashboard` preserves the existing successful JSON contract and returns the existing `onboarded:false` response only for `ErrWorkspaceNotFound`. Required read/integrity failures now return generic HTTP 503 rather than a misleading successful empty dashboard.
- `POST /api/v1/onboarding` uses the request context and does not treat an existing but incomplete workspace or a read failure as a new identity. A race is considered an idempotent success only when a complete workspace can be read.
- Updated every in-repository `Onboard` and `WorkspaceByEmail` call site to the context-aware signatures.

### Regression coverage authored

- JSON: missing account vs incomplete account, deterministic subscription/tenant/invoice selection, copy isolation, password-hash omission, duplicate identity records, cancellation and idempotent onboarding.
- HTTP/JSON: new identity remains HTTP 200 with `onboarded:false`; an existing incomplete account returns HTTP 503 from dashboard and onboarding without creating duplicate account rows.
- PostgreSQL: repeatable-read workspace snapshot, missing account classification, required tenant missing, malformed menu JSON, subscription query failure, dashboard 503 propagation and fail-closed onboarding.
- PostgreSQL tests use the existing disposable-schema helper and are gated by `ZILLBILL_TEST_DATABASE_URL`.

### Files changed from preserved parent

- `internal/engine/onboarding.go`
- `internal/engine/customer_test.go`
- `internal/engine/engine_test.go`
- `internal/engine/ownauth_test.go`
- `internal/engine/plans_test.go`
- `internal/engine/postgres_test.go`
- `internal/engine/session_management_test.go`
- `internal/engine/zb5_test.go`
- `internal/engine/workspace_test.go`
- `REPORT.md`

### Verification

- Feature branch advanced by normal expected-head commits; no force push, merge, rebase or deployment: PASS.
- Source review confirms the old nil-only workspace reader and old `Onboard` call signature are removed from the audited runtime/test call sites: PASS.
- Successful dashboard response shape is preserved; only retrieval/integrity failures now fail with 503: source review PASS.
- Full `gofmt`, `go test`, `go vet`, race tests and engine build: NOT RUN. Local Go is 1.23.2; repository `go.mod` requires Go 1.24.
- JSON regression tests: NOT RUN.
- PostgreSQL regression tests: NOT RUN; no disposable `ZILLBILL_TEST_DATABASE_URL`, PostgreSQL client or server is available in this execution environment.
- GitHub Actions push workflow: NOT RUN; no workflow run was returned for the branch head.
- Production deployment: NOT RUN. Muse remains the merge/deploy gate.

### Scope and limitations

No database schema changes or production data changes. No tenant/account/invoice records were read or modified in production. No website repository, original restaurant POS repository, POS/KDS code, Rektrs/Operqon Keycloak realm, pricing or deployment configuration was changed. Muse must run Go 1.24 and the disposable PostgreSQL tests before merge.

### Next queue

Next concrete reliability item: own-login authentication currently uses `context.Background()` for PostgreSQL credential reads and collapses non-`ErrNoRows` database failures into generic invalid credentials (HTTP 401); it also ignores failed-attempt/lockout update errors. Make `AuthenticateOwn` and its PostgreSQL reader context-aware, distinguish invalid credentials from infrastructure failure, return a generic HTTP 503 on storage failure, and add JSON/PostgreSQL plus login-route regression tests. Do not expose database errors or secrets. Muse gates, merges and deploys.

---

## Previous delivery history (preserved)

# Zill Bill delivery report — 2026-12-15

## Tenant lookup/access error propagation and legacy demo reader retirement

Repository: asadchoudharry/zillbill-engine
Branch: chatgpt/tenant-lookup-errors
Parent: chatgpt/admin-reader-retirement @ 0d5cc443ea47643bd797662ca7d442d521780e83
Source/test delivery HEAD before this report update: 059adfe2d1d0fb3e5fe4e610de65d34b5031330f

### 1. Error-aware tenant lookup

- Replaced nil-only `TenantBySlug(slug)` with `TenantBySlug(ctx, slug) (*Tenant, error)` and `tenantBySlugPG(ctx, slug)`. `ErrTenantNotFound` is distinct from `ErrTenantStoreUnavailable`; context cancellation is propagated.
- JSON-store lookups reject nil/colliding tenant records and return a copied tenant/menu slice so callers cannot mutate the stored record through the lookup result.
- PostgreSQL lookups use the request context, distinguish `pgx.ErrNoRows`, and fail closed on query/scan or menu JSON decode errors.
- `GET /api/v1/tenant/resolve` preserves 404 for unknown/reserved tenants and now returns a generic 503 on storage/query/decode failures; response remains the same minimal public tenant projection and sets `Cache-Control: no-store`.
- Loopback-only `/internal/tls-ask` preserves 403 for unknown/non-tenant hosts and now returns 503 for storage failures, never approving a certificate when lookup state is unavailable.

### 2. Tenant access and workspace lookup reliability

- Changed `TenantAccess` to accept a context and return a typed error in addition to the existing allowed/tenant/subscription state.
- JSON tenant access fails closed for malformed tenant/subscription records and deterministically selects the latest subscription by period end then ID.
- PostgreSQL tenant access uses a request-context query with deterministic tie-breaking and distinguishes no tenant from storage failures.
- `GET /api/v1/tenant/{slug}/access` returns 404 for a missing tenant, 200 only for a completed access lookup, and generic 503 on storage failure (no partial `allowed` response).
- Loopback `/internal/tenant-gate` preserves 403 for unknown or disallowed tenants and returns 503 when access or owner identity lookup fails.
- `tenantSurfaceAccess`, tenant launcher rendering and `workspaceByTenant` now propagate lookup/account-relation errors rather than treating database failures as an unauthenticated/unknown tenant. PostgreSQL account lookup and JSON account relation failures are surfaced as `ErrTenantStoreUnavailable`.
- Existing Zill Bill tenant-host routing, POS reverse-proxy paths, POS authentication, API contracts for successful lookups, Keycloak/Operqon and the original POS repository were not changed.

### 3. Legacy DemoRequestList audit and retirement

- Audited all 62 Go source/test files in the branch tree for `DemoRequestList()` and `demoRequestListPG()` consumers.
- No production/runtime consumer remained. The only non-definition caller was `internal/engine/lead_test.go`; the master-admin HTTP route already uses the newer context-aware, paginated `listAdminDemoPage(ctx, params)` reader.
- Removed the obsolete best-effort `Store.DemoRequestList` and `demoRequestListPG` methods. The PostgreSQL implementation silently returned nil on query failure and skipped individual row scan errors.
- Migrated the lead webhook regression test to the typed paginated reader. This preserves the test's newest-first lookup without retaining a failure-suppressing compatibility path.
- Existing `admin_demo_page.go` remains the runtime source for demo lead retrieval: it propagates Query, Scan and rows.Err failures and returns HTTP 503 instead of an empty successful list.

### Files changed from the preserved parent

- `internal/engine/tenant.go`
- `internal/engine/engine.go`
- `internal/engine/postgres.go`
- `internal/engine/http.go`
- `internal/engine/onboarding.go`
- `internal/engine/admin_test.go`
- `internal/engine/postgres_test.go`
- `internal/engine/zb5_test.go`
- `internal/engine/tenant_lookup_test.go`
- `internal/engine/tenant_access_test.go`
- `internal/engine/lead_test.go`
- `REPORT.md`

### Commit sequence

- `3db49535b4098e727f387dcb87c12b1932f4f4d7` — typed tenant lookup and public/TLS route propagation.
- `59cdc7a2ff92d128651bef6041a98cfcd7e82eec` — JSON/PostgreSQL tenant lookup and route regressions.
- `fb08e85777856430fc346284a92255fcb3add3da` — tenant access and workspace lookup error propagation.
- `bb23b73f33b677d8aa682712e55acf0fb5be64f2`, `35ba35142e35a87ff621417d964686c22b2665ec`, `6f505b57ff48bd7b5cc0030fb151c2fa52630486` — update existing tenant access tests for context-aware API.
- `68e07372d9502975557d540b9070a9210bff9c84`, `d9b18060ab514a26d163dc86778ee04be1341652`, `67378ae0dbd4ffc8796c87e0a6edbea4300f8926`, `78a1163e7bb986b0dc94d87079ee3a76fa5c1111` — tenant access/route/workspace failure regressions and follow-up.
- `13c75a4ccba0ebd33619373179b977643e6f4ef7` — fix missing test import.
- `059adfe2d1d0fb3e5fe4e610de65d34b5031330f` — retire legacy demo list helpers and migrate the only test consumer.

### Verification

- Feature branch created from the previous report's final head; all source/test commits pushed as fast-forward updates: PASS.
- Final branch ref and commit ancestry checked against the preserved parent: PASS.
- Tenant lookup/access source review: PASS; successful JSON projections remain minimal, missing tenant vs storage failure are distinct, and internal TLS/gate checks fail closed.
- Demo list consumer audit: PASS; all 62 Go files scanned, no runtime consumer found, one test-only consumer migrated, both obsolete helper definitions removed.
- Existing context-aware demo pagination handler remains the production reader and its JSON/PostgreSQL failure tests are present: source inspection PASS.
- Full `gofmt`, `go test`, `go vet`, race tests and engine build: NOT RUN. Local Go is 1.23.2 while `go.mod` requires Go 1.24; GitHub clone also failed because this execution environment could not resolve `github.com`.
- JSON/PostgreSQL regression tests added or updated: NOT RUN. No disposable `ZILLBILL_TEST_DATABASE_URL` was available; PostgreSQL tests are environment-gated.
- GitHub Actions push workflow result: NOT RUN; no run was returned for the source delivery head.
- Production deployment: NOT RUN. Muse remains the merge/deploy gate.

### Scope and limitations

No schema or production data changes. No tenant/customer records were read or modified. No restaurant POS repository, POS/KDS application code, Rektrs/Operqon Keycloak realm, pricing, or deployment configuration was changed. The Go tests must be run by Muse on Go 1.24 with a disposable PostgreSQL database before merge.

### Next queue

Next concrete reliability item found during this work: replace the best-effort `WorkspaceByEmail` / `workspaceByEmailPG` read path. It currently uses background context and treats account query errors as a missing workspace while silently omitting failed subscription, tenant, or invoice reads. Add a context-aware workspace snapshot that distinguishes `ErrWorkspaceNotFound` from retrieval/integrity failures; migrate onboarding and dashboard consumers so database failures cannot be mistaken for a new/unonboarded account; preserve the successful dashboard JSON contract and add JSON/PostgreSQL and route regressions. Muse gates, merges and deploys.

---

## Previous delivery history (preserved)

# Zill Bill delivery report — 2026-12-15

## Legacy admin reader retirement and tenant mutation reliability — source delivered, Muse gate pending

Repository: asadchoudharry/zillbill-engine.
Branch: chatgpt/admin-reader-retirement.
Preserved overview snapshot parent: a6538df9ef7aa91828c0d6f7dfe35ca0ac30b7b6.
Legacy reader retirement: f3c3cc060728e1b2274f936baf59a1838d7fec5b.
Tenant mutation implementation: ce88afbb1dc3748e334266e5250a62285bacae85.
Regression tests: e26ab82739df07a8ae18724ccad31b1a661b9814.
Test assertion corrections: c494004abab8cb841356846f7e1e8c486477dd5a and 4579ea811748363054f9e2cbc8417dd72867c2ff.
Detail 404 preservation: 9757190421d2f405e0f38d65140ec33f518bc0da.
Missing detail regression: d4edf9c395cfa66b864a93701b6e4a932532f0c2.

### Legacy consumer audit and retirement

- Audited all production Go source files in the repository tree. No runtime call sites remained for Store.AdminList(), adminListPG(), Store.DemoRequestCount() or demoRequestCountPG(); AdminList/adminListPG had definitions/call chain only, while DemoRequestCount was used by demo_test.go and lead_test.go only.
- Removed AdminList/adminListPG and DemoRequestCount/demoRequestCountPG. This also removes the old PostgreSQL admin reader that selected password_hash and staff_pin_hash and silently skipped query/scan/JSON errors.
- Migrated demo-count assertions in demo_test.go and lead_test.go to the error-aware AdminStats(ctx).DemoRequestsTotal via admin_test_helpers_test.go. The persistence reload assertion now reads the reloaded store (s2), not the original store.
- Source audit found no remaining legacy method references in Go source or tests. DemoRequestList/demoRequestListPG and TenantBySlug are distinct readers and were not silently conflated with the four retired methods.

### Tenant suspend / activate / trial mutation reliability

- JSON-store SetTenantSuspended and ExtendTrial snapshot the tenant and every affected subscription before mutation. If save fails, all in-memory values are restored before unlocking; failed persistence returns ErrTenantStoreUnavailable.
- ExtendTrial validates 1..365 days and refuses to partially provision a tenant with no subscription (ErrTenantSubscriptionNotFound). Ambiguous duplicate tenant slugs and nil store records fail closed.
- PostgreSQL suspend/activate and trial extension remain transactional. Query/lock/update/commit errors are mapped to ErrTenantStoreUnavailable; missing tenant remains ErrTenantNotFound; row counts are checked; trial extension with zero matching subscriptions returns ErrTenantSubscriptionNotFound so the tenant update rolls back.
- Admin routes distinguish 400 invalid trial input, 404 missing tenant, 409 no subscription, and 503 unavailable/uncertain persistence. Successful POST actions include confirmed:true only after the write transaction/save has succeeded and the refreshed tenant view has been read. A failed post-commit view refresh returns 503 with explicit 'may have committed; refresh before retrying' guidance. GET detail keeps its existing tenant-only response and 404 semantics.
- Extend-trial JSON body parsing rejects malformed, unknown-field, null-days and trailing-data payloads; empty body / omitted days retains the existing seven-day default. Cache-Control no-store remains on tenant actions.

### Paired website changes

- Suspend/activate/extend API functions now require confirmed:true and the expected slug/tenant state before returning success. Preview behavior matches engine state semantics (suspend does not rewrite subscription status; activate only restarts expired subscriptions; trial updates both period fields).
- If an action response is unconfirmed, the admin page refreshes both the tenant list and selected drawer rather than assuming rollback. Suspended filter matches tenant access status as well as subscription status.

### Files changed (diff from preserved parent)

Engine:
- internal/engine/admin.go
- internal/engine/admin_tenant_mutations_test.go
- internal/engine/admin_test_helpers_test.go
- internal/engine/billing_transaction.go
- internal/engine/demo_test.go
- internal/engine/engine.go
- internal/engine/lead_test.go
- internal/engine/postgres.go

Website:
- package.json
- src/lib/admin-tenant-mutations.ts
- src/lib/api.ts
- src/pages/admin/AdminTenantsPage.tsx
- tests/admin-tenant-mutations.test.mjs

### Verification

- GitHub feature branch commits and refs pushed; final refs checked: PASS.
- Repository-wide source audit: PASS; no remaining AdminList/adminListPG/DemoRequestCount/demoRequestCountPG references in Go source/tests. All 26 production Go files were scanned; test-only count consumers migrated.
- Isolated Go 1.23.2 harness using the committed JSON mutation method bodies and minimal Store/domain stubs: `GO111MODULE=off go test -race -v`: 3 PASS, 0 FAIL, 0 SKIP. Covers save-failure rollback for activate/trial, missing subscription, invalid days, and successful activation/trial state transitions. `GO111MODULE=off go vet`: PASS. This is an isolated logic harness, not full-engine acceptance.
- Node v22.16.0, `node --experimental-strip-types --test tests/admin-tenant-mutations.test.mjs`: 2 PASS, 0 FAIL, 0 SKIP against the committed helper and test files. Local git hash-object matched committed helper `cf7d39ef7a31ffd45209952bb323783acce9a4cc` and test `bf58a82e556d9d2cb33b4ab885d05ebc897c0dbd`: PASS.
- TypeScript 5.8.3 strict helper check (`tsc --noEmit --strict --noUnusedLocals --noUnusedParameters --target ES2022 --module ESNext --lib ES2022,DOM src/lib/admin-tenant-mutations.ts`): PASS.
- Full Go engine compile/test/vet/race: NOT RUN. Repository go.mod requires Go 1.24; local Go is 1.23.2. The isolated harness does not compile the complete engine.
- Full Go test file `admin_tenant_mutations_test.go`, real Handler route tests and PostgreSQL mutation tests: authored, NOT RUN. No disposable PostgreSQL DSN/server was available.
- Full website typecheck/build/lint, BFF/proxy integration and browser interaction: NOT RUN.
- Production deployment: NOT RUN. Muse remains the merge/deploy gate.

### Limits and operational notes

PostgreSQL commit failures can be ambiguous; the API returns 503 without confirmed:true and the website reloads list/detail before an operator retries. JSON save failures restore in-memory values; this is still a single-process JSON store, not a cross-process transaction manager. No live tenants, invoices or POS data were read or changed. Native restaurant POS, Keycloak and Operqon remain untouched.

### Next queue

Next independent reliability item discovered during the consumer audit: error-aware TenantBySlug lookup used by GET /api/v1/tenant/resolve and the loopback /internal/tls-ask endpoint. Its PostgreSQL implementation currently maps every query failure and menu JSON decode failure to nil, so infrastructure faults can masquerade as unknown tenants. Add context-aware lookup with ErrTenantNotFound versus ErrTenantStoreUnavailable; keep public resolve 404 for unknown slugs and return 503 on storage failure; keep TLS ask fail-closed on storage failure; add JSON/PostgreSQL lookup and route regressions. Separately audit DemoRequestList/demoRequestListPG. Muse gates, merges and deploys.

---

## Previous delivery history (preserved)

# Zill Bill delivery report — 2026-12-15

## Master-admin overview retrieval reliability — source delivered, Muse gate pending

Repository: asadchoudharry/zillbill-engine.
Branch: chatgpt/admin-overview-snapshot.
Preserved tenant/invoice snapshot parent: 726d4f47b2f384c098fae6e1feecc340b0cc7c93.
Implementation: 9adb00b4b4f62586d27a182897e20262f570a438.
Regression tests: 81a46272c3540827d6cb56313aa3a99336779abf.
Parity-fixture correction: c9ea986cb8ed96a90026bc3c6c28cb8334bd3b86.
Formatting alignment correction: de71bd9eedc3c246260c04a011f7db2f050e07e5.

### Delivered

- GET /api/v1/admin/overview no longer calls best-effort AdminList() or DemoRequestCount(). It uses adminOverviewView(ctx), backed by the same typed adminListSnapshot(ctx) used for tenant/invoice list reads.
- PostgreSQL account, subscription, tenant, invoice and demo_requests count reads all execute in the same read-only REPEATABLE READ transaction. Demo count uses SELECT count(*) inside that transaction. Any required Query, Scan, rows.Err, JSON menu decode, count or Commit error fails the whole snapshot.
- JSON/dev store copies all required records and counts demo requests while holding the same store mutex. Nil account/subscription/tenant/invoice/demo records fail closed. Demo count is rejected if it exceeds the exact JavaScript safe-integer range.
- The original five JSON keys are preserved: accounts, subscriptions, tenants, invoices, demo_requests. Accounts remain Account.Public() projections; tenants remain Tenant.Public() projections with the existing staff_pin_set boolean restored from a non-secret side map; subscription and invoice record arrays remain raw as before. Empty accounts/tenants remain arrays and empty subscriptions/invoices remain null as before. Demo count remains a JSON number.
- Route retains existing master-admin middleware, sets Cache-Control: no-store, uses a request-derived ten-second timeout, returns HTTP 200 only for a complete snapshot and generic HTTP 503 without partial collections or database details for any required read failure.
- Legacy AdminList/adminListPG and DemoRequestCount helpers remain in the package for compatibility but are no longer called by the /api/v1/admin/overview route. No schema, billing mutation, pricing, POS, Keycloak, Operqon or production data changes.

### Files changed

- internal/engine/admin_list_snapshot.go — add demo count to the snapshot and add AdminOverviewView projection.
- internal/engine/http.go — migrate /api/v1/admin/overview to the context-aware snapshot and explicit 503 handling.
- internal/engine/admin_overview_test.go — add JSON response-contract/failure tests, JSON/PostgreSQL parity test and PostgreSQL missing-table failure tests.
- REPORT.md — this delivery report; prior report history preserved below.

### Verification

- GitHub source/test commits and feature branch pushes: PASS (remote commits retrieved).
- Source inspection confirms /api/v1/admin/overview no longer references AdminList() or DemoRequestCount(): PASS.
- go.mod requires Go 1.24; local runtime is Go 1.23.2. Full-engine `gofmt`, compile, `go vet`, `go test` and race suite: NOT RUN.
- Full-file gofmt was NOT RUN. Struct alignment was checked/corrected against gofmt output for the changed declarations; do not treat this as full formatting verification.
- JSON route contract and failure tests: authored, NOT RUN.
- PostgreSQL parity and demo-count/collection query-failure tests: authored, NOT RUN. No disposable PostgreSQL DSN or psql executable is available.
- Full engine HTTP/master-admin integration and live browser/API acceptance: NOT RUN.
- Production deployment: NOT RUN. Muse remains the merge/deploy gate.

### Limits and notes

The PostgreSQL snapshot depends on the database's REPEATABLE READ transaction semantics; runtime confirmation is pending Muse's PostgreSQL gate. The existing JSON store mutex protects the complete in-process snapshot but does not provide cross-process coordination. The five-key JSON schema is unchanged; the numeric demo_requests Go field is int64 (the previous handler emitted int), with identical JSON number representation. No production records were read or changed.

### Next queue

Next independent item after this delivery: audit remaining consumers of legacy AdminList/adminListPG and DemoRequestCount helpers. The overview, tenant list/detail and invoice list routes now use typed snapshots, but legacy methods remain available and silently suppress PostgreSQL failures. Confirm whether any internal/test-only callers remain; remove dead best-effort helpers only after proving no runtime consumers, or migrate any remaining runtime consumer to the context-aware snapshot. Then review master-admin tenant suspend/activate/trial mutation persistence rollback and explicit response confirmation as a separate queue item. Muse gates, merges and deploys.

---

## Previous delivery history (preserved)

# Zill Bill delivery report — 2026-12-15

## Error-aware master-admin tenant and invoice list retrieval — source delivered, Muse gate pending

Repository: asadchoudharry/zillbill-engine.
Branch: chatgpt/admin-list-error-handling.
Preserved demo-status mutation parent: 6f7e057ad3433a0a210836b0c2557281c6f2bc1b.
Implementation: f330938ff7ddc78315556928ead52f244e9c7389.
Regression tests: 34e6a1bc6393f086730de93c22c8e7a28fd4998f.
Overview compatibility restore: e81d64ce0ba8e1637ee284416758f6bea0096b7f.
Formatting commit: c10914d771e3ce9280d78b545af3e0db860431f6.
No-store correction: a15c46e4bd7669e413a2d15946f0e40ccb84708c.
Orphan relation fail-closed tests: f3657a656b100574dba3eb6a8d2dcc7621a01eb9.
Final branch HEAD: f3657a656b100574dba3eb6a8d2dcc7621a01eb9.

### Delivered

- GET /api/v1/admin/tenants, GET /api/v1/admin/tenants/{slug} and GET /api/v1/admin/invoices now use typed error-returning snapshot reads. Preserve their existing JSON collection/detail shapes and count fields. Add Cache-Control: no-store and request-derived ten-second deadlines. Any required read, row scan, JSON menu decode or commit failure returns generic HTTP 503 without partial tenant/invoice arrays or raw database details.
- PostgreSQL reads accounts, subscriptions, tenants and invoices through one read-only REPEATABLE READ transaction. Each query checks Query errors; a shared row collector checks every Scan and rows.Err and closes rows; commit errors propagate. No password hash is selected. Staff PIN is projected as a boolean, not read into the public view.
- JSON store reads all maps under one store mutex, rejects nil records, copies subscription/invoice values and PaidAt, deep-copies menu items, omits account password hashes and converts staff PIN hashes to a boolean. It fails closed on orphaned tenant/invoice account references.
- Tenant view preserves latest subscription and invoice selection, with deterministic ID tie-breaks; invoice view preserves existing invoice fields and due date. JSON and PostgreSQL use the same deterministic selection/order rules. Multiple tenants for one account select the lexicographically smallest slug for the invoice association.
- Existing AdminList/adminListPG are retained solely for the pre-existing /api/v1/admin/overview path, which was explicitly outside this queue item. The tenant/invoice list and tenant detail routes no longer call those best-effort helpers. Overview behavior is preserved and remains a separately queued hardening item.
- Existing master-admin route authorization remains unchanged. No website, billing, pricing, payment, native POS, Keycloak, Operqon or production data changes.

### Files changed (diff from preserved parent)

- internal/engine/admin.go — 28 additions / 79 deletions; route integration and removal of old best-effort view builder.
- internal/engine/admin_list_snapshot.go — new; 306 lines, typed JSON/PG snapshot and view builders.
- internal/engine/admin_list_snapshot_test.go — new; 204 lines, JSON, parity, auth, no-secret and failure regressions.

### Verification evidence

- GitHub branch push and final HEAD verified: PASS.
- GitHub compare from preserved parent 6f7e057ad3433a0a210836b0c2557281c6f2bc1b confirms exactly 3 changed files (admin.go modified, snapshot source/test added): PASS.
- Final committed source blob admin_list_snapshot.go: 0e11deb3bd9ac61194abc6bc4c6f3f87fa5df992; final committed test blob admin_list_snapshot_test.go: 72b47a7746bc5d83460df8a72fa43fb47903b3ed. Both match local git hash-object after gofmt: PASS.
- gofmt -l on exact committed snapshot source/test: PASS (no output).
- Isolated Go 1.23.2 harness compiled the exact committed production snapshot source with minimal domain types and a local pgx interface stub. `go test -race -v ./...`: 3 PASS, 0 FAIL, 0 SKIP; `go vet ./...`: PASS. Covered JSON tenant/invoice views, copy isolation, PIN-hash non-disclosure through boolean view, nil records and orphan relations. This harness does not execute the real pgx implementation or full engine.
- Committed TestAdminListSnapshotJSONViewsAndRoutes, TestAdminListSnapshotJSONMissingRelationsFailClosed, TestAdminListSnapshotPostgresParity and TestAdminListSnapshotPostgresQueryAndScanFailures: authored, NOT RUN in the full engine.
- Full engine gofmt/build, go vet, go test, race suite: NOT RUN. Repository requires Go 1.24; local Go 1.23.2. No complete checkout attempted.
- Real PostgreSQL REPEATABLE READ integration, query/scan failure HTTP 503 tests and JSON/PG parity: NOT RUN. No disposable PostgreSQL server/DSN or psql binary was available.
- Live master-admin browser/API acceptance: NOT RUN.
- Production deployment: NOT RUN.

### Limits and follow-up

JSON mutex acquisition itself is not cancellable; context is checked before and after the locked copy. PostgreSQL query/scan/commit errors are propagated but not logged with raw SQL or returned to the client. The lexicographically smallest tenant slug is now the deterministic invoice slug association for multi-branch accounts; confirm this presentation choice with Muse if the owner expects a primary-branch designation. Existing /api/v1/admin/overview still uses legacy best-effort AdminList/adminListPG and remains out of scope for this slice. No production records were read or modified.

### Next queue

Next independent item: error-aware master-admin overview retrieval. The overview endpoint still calls AdminList/adminListPG and DemoRequestCount, whose PostgreSQL readers can silently suppress query/scan errors or return zero. Migrate overview to a single context-aware read-only snapshot (including demo-request count) and generic 503 on any required read failure; preserve the existing overview JSON contract and master-admin authorization. Add JSON/PostgreSQL parity and missing-table/scan failure tests. Muse gates, merges and deploys.

---

## Previous delivery history (preserved)

# Zill Bill delivery report — 2026-12-15

## Error-aware master-admin demo lead status mutations — source delivered, Muse gate pending

Branch: chatgpt/demo-status-mutations.
Preserved demo pagination parent: 864de3d2c236607119e0fe579e4ff1cb5556ebba.
Implementation: dc85fcdc5cd3a9d81fcf61a13d7c4b50935cbe3d.
Regression tests: a62d887376a269e1f71a79bc621985c85cffda7e.
SQL/cache correction: 1a2993c58bc1b6ffd08b75cb9b4306d82bcdb259.
Formatting commit: 9c86faca803921e4afdecd0700ed7825938db250.
Paired website implementation/tests: asadchoudharry/zillbillwebsite@3b9b77ef1fef533d705f33bdfba7460b42599f07.

### Delivered

- Typed errors distinguish invalid status, absent lead and unavailable storage.
- PostgreSQL uses one atomic UPDATE ... RETURNING with a ten-second timeout. pgx.ErrNoRows alone maps to 404; every other query/scan failure maps to a generic storage-unavailable error (503), never a false not-found.
- JSON store updates under its mutex. A failed save restores the complete previous DemoRequest value before releasing the lock. Nil records fail closed.
- Master-admin route maps invalid status / malformed JSON to 400, missing record to 404, storage failure to 503, and only returns HTTP 200 with {demo_request:..., confirmed:true} after successful persistence. Cache-Control no-store. Existing master-admin authorization retained. Database details are not exposed.
- Website requires the explicit confirmation flag and matching lead ID/status before showing success. Distinct guidance for 400/404/503; unknown/502 outcomes remain unconfirmed. The current list is refreshed after every attempt, without optimistic status mutation. Existing local in-flight guard remains.
- No public demo intake, lead contents, billing, POS, Keycloak or Operqon behavior changed. No production lead records read or modified.

### Files changed

Engine:
- internal/engine/admin.go
- internal/engine/admin_demo_status.go
- internal/engine/admin_demo_status_test.go

Website:
- package.json
- src/lib/admin-demo-page.ts
- src/lib/api.ts
- src/pages/admin/AdminDemoRequestsPage.tsx
- tests/demo-status-mutation.test.mjs

### Verification evidence

- Remote feature branch, commit ancestry, source/test blobs and final refs: PASS.
- Exact committed production source admin_demo_status.go hash bae9d22420a477c35b17bbfe29ae42bf326df0aa and test file hash a62b6aa767c5cfcfbb940d9e660a5c9c68af4f59 verified against local gofmt output.
- Isolated Go 1.23.2 harness compiled the exact committed production method with minimal Store and pgx interface stubs; go test -race -v ./...: 2 PASS, 0 FAIL, 0 SKIP. Covered 30 concurrent JSON updates with per-call confirmed return values, invalid/missing status, failed file save and rollback. This is not full-engine execution.
- gofmt -l on the committed production and regression Go files: PASS (no output).
- Node v22.16.0: node --experimental-strip-types --test tests/admin-demo-page.test.mjs tests/demo-status-mutation.test.mjs: 5 PASS, 0 FAIL, 0 SKIP. Exact committed helper/test blob hashes matched local git hash-object: 7047e3bb4bc1cdfc6c858b8a484ce8653af4954e and fa13bbec568d03b68113a9cb6b151e7258e14da9. Existing pagination tests also passed.
- TypeScript 5.8.3 strict helper check (tsc --noEmit --strict --noUnusedLocals --noUnusedParameters --target ES2022 --module ESNext --lib ES2022,DOM src/lib/admin-demo-page.ts): PASS.
- Full engine compile, go vet, full go test, full engine race suite, HTTP integration against real Handler, PostgreSQL status/error/concurrency tests: NOT RUN. Repository requires Go 1.24; local Go 1.23.2. No configured disposable PostgreSQL instance or psql binary. Full checkout not attempted.
- Full website type check/build/lint, live BFF/proxy, responsive/browser interaction: NOT RUN.
- Production deployment: NOT RUN.

### Limits and operational notes

PostgreSQL and JSON updates serialize writes to the same record using their respective database row update and in-process mutex. Concurrent updates are last-committer-wins; each successful response contains the status returned by that specific write, not a guarantee it remains current after a later concurrent update. Website refreshes after mutation and does not optimistically overwrite the row. A network loss after a database commit can still make the caller uncertain; the UI therefore does not infer rollback and asks it to refresh before retrying. The ten-second DB timeout is an implementation default. JSON rollback covers in-memory state if save fails; this is not a cross-process JSON store.

### Next queue

Next independent item: error-aware master-admin tenant and invoice list retrieval. Existing adminListPG suppresses query/scan errors and returns partially populated or empty slices; GET /api/v1/admin/tenants and GET /api/v1/admin/invoices can therefore present incomplete data as valid. Add context-aware typed reads, fail the whole response with a generic 503 on any required query/scan error, and test JSON/PostgreSQL parity and failure propagation. Admin overview/other unrelated endpoints remain separate. Muse gates, merges and deploys.

---

## Previous delivery history (preserved)

# Zill Bill delivery report — 2026-12-15

## Master-admin demo-request pagination and retrieval errors — source delivered, Muse gate pending

Branch: chatgpt/admin-demo-pagination.
Preserved KPI snapshot parent: ea933f62a197391701ec15f9a6f7aace2fd5916a.
Implementation: 2134fe9d50fa56037c91082fefd8137fc3d8e85a.
Regression tests: 9b5e3f8f5f1ab2563df684c7f8c5d936041d621a.
Paired website implementation: asadchoudharry/zillbillwebsite@f983ec909ed69f94e1feceb74555b3f7fe666505.

### Delivered
- Existing master-admin GET /api/v1/admin/demo-requests now supports validated limit (default 100, maximum 500), offset (0..1000000), status and literal q search (trimmed, up to 256 UTF-8 bytes). Duplicate known parameters and invalid values return 400.
- Retain demo_requests and count (page count); add offset and has_more. Filter the full dataset before paging by status and name/email/restaurant/country. SQL parameterized literal substring search, not LIKE wildcard matching. Stable created_at descending, ID descending tie break.
- One PG statement fetches limit+1 rows; any query/scan/iteration failure returns generic HTTP 503, never a misleading empty list. JSON uses value copies under the store mutex then sorts/paginates; invalid nil records fail. Request-derived 10-second deadline and no-store.
- Existing public demo intake, status mutation endpoint, role permissions, KPI calculation, pricing and original restaurant POS remain unchanged. No production leads accessed or modified.
- Website now uses 25-row pages, submitted search, status filters, next/previous, refresh and confirmed status-change reload. It rejects malformed/legacy page envelopes and does not simulate live lead administration in preview. No new API auth mechanism.

### Files
internal/engine/admin_demo_page.go
internal/engine/admin_demo_page_rules.go
internal/engine/admin_demo_page_rules_test.go
internal/engine/admin_demo_page_test.go
internal/engine/http.go
REPORT.md

### Evidence
- Remote implementation/regression commits and feature branch ref retrieved: PASS; final ref checked after report.
- Local Go 1.23.2 isolated helper harness with minimal DemoRequest fields and unchanged committed rule/test source. git hash-object matched a5ca7f11a5957b79a2431e489bad5b3405a53980 and 146b56abc21c0cdaac5dd1ac9c356397cf7067c9. GO111MODULE=off go test -v -count=1: 2 PASS, 0 FAIL, 0 SKIP. Tests cover default/invalid query values, literal percent/underscore matching, status filter, stable tie order and page at offset 700 across 725 records. Gofmt identified one alignment difference, corrected locally and reran 2 PASS. Corrected rules blob 0c62f729fbd5517c2bbbafd00ee10c437bf36f82 included in report commit; test unchanged.
- TestAdminDemoPaginationJSON and TestAdminDemoPaginationPostgres authored, NOT RUN. Cover route authorization, 400 validation, paging beyond 500, legacy default, value-copy semantics and explicit 503 after invalid data/query failure.
- Full-engine gofmt, compile, vet, race, HTTP auth, PostgreSQL and deployment: NOT RUN. Local Go 1.23.2 vs required 1.24, github.com DNS unavailable, no disposable DB or PostgreSQL binary. Full checkout not attempted. Focused harness is not integration acceptance.
- Production deployment: NOT RUN.

### Decisions and limits
Offset pagination uses independent snapshots; concurrent inserts or status changes may shift records between pages. A manual refresh or reapplying a filter starts from the selected page; the UI resets offset on submitted search/filter changes. Offset maximum one million and 256-byte search limit are implementation defaults. No global filtered total is claimed. Non-ASCII case folding may vary with PostgreSQL locale versus Go. Existing status-update error mapping is a separate unresolved issue; UI refreshes actual data even when the mutation response is unconfirmed. Paired engine+website rollout required because new UI intentionally rejects old responses missing has_more and offset.

### Next queue
Next independent source slice: error-aware demo lead status mutations with correct distinction between invalid status (400), absent lead (404) and unavailable storage (503), JSON rollback on save failure and explicit confirmed response; test concurrent/status refresh behavior without touching public lead intake. Native POS SSO, verified email migration and plan activation/proration remain contract-dependent. Muse gates/merges/deploys.

---

## Previous delivery (preserved)

# Zill Bill delivery report — 2026-12-15

## Snapshot-consistent master-admin KPI retrieval — source delivered, Muse gate pending

Branch: chatgpt/admin-kpi-snapshot.
Preserved engine parent: 07701dd0351652ff143ce76b6f3db93583aae36e.
Implementation: fd90ea5fba2bb461d75b60c02aafc8c12ef780da.
Regression tests: 1f404c1afaa6e10e77c00c5b83072c5773cb2ef7.
Website remains on approved billing-run-results head 6ac2bc00bf9db128fde35445d197e0d7674ac3bd.

### Delivered
- Replace AdminStats with a typed context-aware aggregate and explicit errors. PostgreSQL uses a single SELECT with latest-subscription, tenant, invoice and demo aggregates in one statement snapshot. JSON reads the complete maps under one existing store lock. No credential, account-contact or menu payload is read for KPIs.
- Count every pending demo, independent of DemoRequestList(500). Preserve existing metrics: per-tenant latest subscription, trial/active/expired status counts, independent suspended-tenant count, trial/active monthly amounts (including manually suspended tenants), paid/unpaid invoice totals and new/total demo leads. Equal period-end ties select greatest subscription ID consistently in both stores. No pricing or entitlement changes.
- Reject invalid nil JSON records, canceled reads, overflow and values outside the exact existing browser JSON-number range rather than showing fabricated or rounded counts.
- GET /api/v1/admin/stats remains master-admin only, returns no-store and a generic HTTP 503 if aggregation fails, and preserves the existing 11 numeric response fields on success. Ten-second request-derived query deadline. No error text from the database is exposed. Existing website requestJson and overview error handling already consume non-2xx responses.
- No schema change, financial mutation, production read, POS/auth/realm modification or deployment.

### Files
internal/engine/admin.go
internal/engine/admin_kpi.go
internal/engine/admin_kpi_json_test.go
internal/engine/admin_kpi_test.go
REPORT.md

### Evidence
- GitHub feature branch implementation and regression commits pushed. Exact final ref verified separately after report.
- Local go version go1.23.2. Copied exact committed admin_kpi.go (git hash-object c97e3f2a6d7382e9791417ca898829cc6b585fbd) and admin_kpi_json_test.go (481831818ea4946dee4c81dbc6c828d1ea221bda) into isolated harness with minimal equivalent Store and record types and a deliberately non-executable PG stub. GO111MODULE=off go test -v -count=1: 2 PASS, 0 FAIL, 0 SKIP (TestAdminKPIJSONSnapshot and TestAdminKPIJSONUnavailable). Covers 620 pending/725 total, multiple branches, latest period/ID ties, manual suspension, no subscription, void invoices, cancellation, nil record, unsafe JSON integer and overflow. Gofmt initially identified spacing in test; corrected locally and reran 2 PASS. Corrected test hash d973c3cc906f08ebef1947d961a8cac6e0de7c14 included in this report commit. Focused source/test gofmt -l then empty.
- Full engine TestAdminKPIRouteJSON: authored, NOT RUN. TestAdminKPIPostgresSnapshot: authored, NOT RUN; isolated schema, counts above 500, uncommitted/committed multi-table changes, missing table error/503. Explicit SQL timestamp cast included in final report commit; no PG execution.
- Full engine compile, gofmt across all changed files, vet, test, race, HTTP auth, live website/proxy/browser and production deployment: NOT RUN. Go 1.24 required; local Go 1.23.2, no local psql or configured disposable DB; github.com DNS lookup returned no address. No complete checkout attempted.
- Focused harness is not full-engine or PostgreSQL acceptance. No runtime PASS asserted for those gates.

### Decisions and limits
Existing KPI monetary semantics retained even when a manually suspended tenant has trial/active status; this does not define expected collectible revenue or imply payment. For exact-number overflow the read fails instead of silently changing numeric contract. JSON locking is development-store only; deadline can be checked after mutex acquisition, not used to interrupt waiting for the existing mutex. PostgreSQL statement returns one consistent snapshot, not a durable report. Existing non-KPI list endpoints still have their own read/error limitations. No schema migration needed.

### Next queue
Next independent item: master-admin demo-request pipeline pagination and explicit list retrieval failures. The existing GET /api/v1/admin/demo-requests silently normalizes out-of-range limits, caps the list and may return empty 200 on query failure; website loads only a bounded list. Preserve existing response fields and legacy default page size while adding validated offset/status, has_more, stable ordering and explicit errors, and wire page controls without simulated data. This is separate from uncapped KPI totals. Muse gates/merges/deploys.

---

## Previous delivery (preserved)

# Zill Bill delivery report — 2026-12-15

## Legacy billing consistency diagnostics — source delivered, Muse gate pending

Branch: chatgpt/legacy-billing-diagnostics.
Preserved transactional billing parent: 4617519c11026b25843ea3bd493c17844b1045aa.
Engine implementation: 2ecc16e53eeb53c3b6d4e822d70ef5a8a26b369d.
Engine regression tests: d472a36142fa77284ff55b27134758ce516210f8.
Paired website implementation: asadchoudharry/zillbillwebsite@ba555451944a1bab670d2c9d29f7f75c99f1114a.

### Implemented

- Read-only GET /api/v1/admin/billing-diagnostics?issue=&limit=&offset= behind the existing master-admin guard; validated filters and pagination, no-store, ten-second query deadline, generic 503 on retrieval error.
- Review candidates for currently expired subscription records: missing tenant, non-suspended tenant, missing/duplicate exact-period renewal invoice, missing expected-key reminder for an unpaid renewal, inconsistent canonical reminder linkage, paid renewal on an expired subscription, ambiguous multiple subscriptions.
- Shared pure classification rules for both JSON development store and PostgreSQL. PostgreSQL obtains facts in a single statement snapshot, JSON under its existing store mutex. Filter matches finding records; ordered by period end and subscription ID; no global totals inferred.
- Verify exact-period invoice/account association and expected canonical reminder key/link. Paid and void renewals do not require payment reminders. Multiple subscriptions are flagged as ambiguous rather than inferring which subscription controls entitlement. Active/manual-suspended accounts are outside scope.
- Expose only necessary review evidence, never recipient emails, raw reminder keys, foreign invoice IDs, passwords or staff PINs. No mutations, remediation actions, SMTP dispatch, schema changes, new POS, or authentication changes.
- Master-admin website invoices screen has explicit run/refresh controls, finding filters, paginated evidence and review guidance. No preview success data.

### Changed files

internal/engine/billing_diagnostic_rules.go
internal/engine/billing_diagnostics.go
internal/engine/billing_diagnostic_rules_test.go
internal/engine/billing_diagnostics_test.go
internal/engine/http.go
REPORT.md

### Verification

- GitHub implementation and regression commits/branch ref retrieved: PASS.
- Isolated Go 1.23.2 execution with GO111MODULE=off go test -v -count=1: 2 top-level tests PASS (TestBillingDiagnosticRules with 12 passing subtests; TestBillingDiagnosticFilter), 0 FAIL, 0 SKIP. Exact original committed source blob 47dce2dce12358a4b5ef4ff709782589b013235b and test blob de6fb23c0ac210689299328e1261c4b2771d0cef matched local git hash-object before execution. Classifier gofmt initially reported one file; alignment corrected locally and rerun PASS. Corrected classifier blob 7c6b83e0756d04ad25fcfa5eb8a4cc8511ecd9f4 is included in this report commit; test blob unchanged.
- TestBillingDiagnosticsJSONReadOnly: authored, NOT RUN against complete engine.
- TestBillingDiagnosticsPostgres: authored, NOT RUN. Includes real PostgreSQL facts, filter, unchanged snapshot and retrieval-error behavior.
- Full engine formatting, compile, vet, test, race and authenticated route acceptance: NOT RUN. Local Go 1.23.2 vs repository Go 1.24. No local PostgreSQL binary available; github.com DNS resolution returned no address. Full checkout not attempted.
- Production deployment or database audit: NOT RUN. No live billing records read or modified.

### Decisions and limitations

The report checks current stored expired subscription periods only, not every historical invoice or arbitrary orphan reminder across the ledger. A missing expected-key reminder is not proof that no email was ever sent; noncanonical extra records outside that key are not comprehensively audited. Unknown/ambiguous records need operator review; the checks do not determine debt, authorize payment or grant tenant access. JSON skips orphan subscription records without a corresponding account, which PostgreSQL foreign keys prevent. Paginated requests are independent snapshots, so changes between pages are possible. The ten-second deadline is an implementation default. Full SQL, HTTP and browser verification remains Muse's gate.

### Next queue

Next independent source slice: master-admin billing-run partial-commit result handling. The transactional engine now returns 503 with committed counts and a failed/unconfirmed work-unit count, but website requestJson throws away the structured counts and AdminOverviewPage displays only an error toast. Preserve typed partial results, show the actual committed counts and unconfirmed status, refresh stats after partial completion and distinguish failed/no-response from confirmed partial completion. No change to commercial policy or billing execution semantics. POS SSO, verified login-email migration and automatic plan activation/proration remain contract-dependent. Muse gates, merges and deploys.

---

## Previous delivery (preserved)

# Zill Bill delivery report — 2026-12-15

## Transactional PostgreSQL billing cycle — source delivered, Muse gate pending

Branch: chatgpt/transactional-billing-cycle.
Preserved reminder delivery parent: 32d65b562d6094acc955f17851b77d08bf65ebef.
Implementation: 8bfd1f0f34c080f972d35e19d1f4653033cd5693.
Regression tests: a70639e30b568a4de4b393b3cca7108f62848b8d.
Website unchanged; paired reminder website head remains d2cfc33066a2ce92ac57482b9981b551bb8ee657.

### Delivered source

- PostgreSQL billing candidates are identities only. Acquire an account row lock in an explicit read-committed transaction and re-read current subscription status, price and period before acting.
- Expiry, suspension, renewal invoice and eligible reminder are committed together, per subscription. A failed account does not roll back another account's completed transaction. Counts are accumulated only after acknowledged commit.
- Existing unique renewal index and reminder dedupe key preserved. Reuse the actual existing renewal ID, avoid generating a payment reminder for a paid or void invoice, reject a conflicting reminder link instead of rewriting delivery history.
- Invoice payment, trial extension and tenant activation/suspension use the same account-first lock protocol; admin operations changing multiple records now commit atomically. Existing pricing, one-month payment extension, trial duration, expiry timing and plan policy remain unchanged.
- BillingResult.failed is an additive, omitted-when-zero field. Existing admin billing-run endpoint returns HTTP 503 plus committed counts and a generic error when work is unconfirmed; background worker logs only a failure count and retries eligible records at its next scheduled tick.
- No schema migration or website change required. No production database, mail, POS repository, auth realm or commercial policy modification.

### Files changed

cmd/zillbill/main.go
internal/engine/admin.go
internal/engine/billing_transaction.go
internal/engine/billing_transaction_test.go
internal/engine/engine.go
internal/engine/http.go
internal/engine/postgres.go
REPORT.md

### Verification evidence

- Remote implementation and test commits retrieved, parent chain verified from 32d65b562d6094acc955f17851b77d08bf65ebef: PASS.
- Remote implementation file list and regression file list verified: PASS.
- Committed blobs: billing_transaction.go a46f1c1725f5b9376b9f78a9e0bd03a687d3433b; billing_transaction_test.go 736b9313bcdae95d4eb0b99f763a76ea3704be9a. Five named PostgreSQL tests confirmed present. This is source inspection, not execution.
- Local full checkout/build/gofmt/vet/go test/race: NOT RUN. Container go version reports go1.23.2; go.mod requires Go 1.24. getent hosts github.com returned no address. No full checkout was attempted. No psql, postgres or docker command was available in the container; no disposable PostgreSQL instance was supplied.
- TestBillingTransactionPostgresRollbackAndRetry: NOT RUN.
- TestBillingTransactionPostgresConcurrentExpiry: NOT RUN.
- TestBillingTransactionPostgresStaleCandidate: NOT RUN.
- TestBillingTransactionPostgresExistingRenewal: NOT RUN.
- TestBillingTransactionPostgresPaymentAndExpiryRace: NOT RUN.
- Existing regression suite, actual authenticated HTTP acceptance and production deployment: NOT RUN.
- Website tests: NOT RUN (website unchanged).
- Runtime tests executed this slice: 0. No runtime PASS asserted.

### Muse gate

Use Go 1.24 and an authorized disposable PostgreSQL database with ZILLBILL_TEST_DATABASE_URL. Run gofmt verification on the changed Go files, go vet ./..., go test ./..., and go test -race ./internal/engine -run '^TestBillingTransactionPostgres' -count=1 -v with the database variable present. Inspect named test output; a skipped integration test is not a pass. New tests create random isolated schemas and drop only those schemas; existing repository tests may truncate test tables, so never use production data. Verify actual admin authentication, 503 partial-failure semantics and old/new worker coordination before deployment.

### Decisions and limitations

Transactions are per subscription, not a global all-account transaction; ten-second transaction and thirty-second candidate-query timeouts are implementation defaults. An unacknowledged commit is reported as failed/unconfirmed rather than claiming rollback; existing database uniqueness and current-state rechecks make retry idempotent. The account lock coordinates upgraded engine writers; old-version writers do not participate, so Muse must stop old billing workers and coordinate rollout. If expiry wins a race before a payment, its then-valid renewal may exist; payment subsequently activates the tenant and the reminder dispatcher rechecks eligibility. Existing historical invoice settlement rules are not changed. Historical already-expired partial records are not automatically repaired, and the JSON development store's existing persistence behavior is unchanged. No destructive reconciliation or automatic invoice voiding added.

### Next queue

Next independent item: read-only legacy billing consistency diagnostics for already-expired subscriptions with missing renewal invoices/reminders or mismatched tenant state; surface discrepancies in master-admin with no payment, invoice or tenant mutations. Native POS SSO, verified login-email migration and automatic plan activation/proration remain contract-dependent. Muse retains merge/deploy authority.

---

## Previous delivery (preserved)

# Zill Bill delivery report — 2026-12-15

## Billing reminder delivery reliability — source delivered, Muse gate pending

Branch: chatgpt/billing-reminder-delivery.
Preserved invoice-statements parent: 157aa41ee75a044332ab9f936ff5c934e4fa942c.
Exact implementation commit: 49186cd83a80e886b28bc950c7858ec439fc5536.
Engine regression commit: fd47196f03d3b81c0d7830543ffda19e5e5aba69.
Paired website implementation: asadchoudharry/zillbillwebsite@d42b63f804f97638386cee16e0dc401a2dc2dbe5.

### Implemented

- Additive PostgreSQL migration and equivalent JSON fields for delivery state, attempt count, next/last attempt and relay acceptance timestamps, and sanitized outcome codes. Existing sent reminders remain sent; historical times are not invented.
- Durable per-reminder claim before SMTP; PostgreSQL SELECT FOR UPDATE OF r SKIP LOCKED, one transaction per claim, no database locks held across network I/O. JSON single-store claims serialized by its mutex and persisted before sending.
- Bounded batches of 100; definite failures retry no earlier than 1, 2, 4 and 8 hours, then terminal failed after five attempts. Existing hourly worker controls actual dispatch cadence.
- Unknown acceptance and stale sending claims (five minutes, recovered on the next configured dispatch run) become uncertain, without automatic replay. Same-attempt late definitive outcomes may complete safely. SMTP DATA acknowledgement is the acceptance boundary; QUIT failure after acceptance does not trigger a duplicate send.
- Recheck current subscription period, status and invoice ownership/status before each claim; obsolete or already-paid/void renewal reminders suppressed. Reminder HTML uses escaped dynamic text.
- Read-only GET /api/v1/admin/reminder-delivery?status=&limit=&offset=, through existing master-admin guard. No recipient address, raw SMTP errors, body or internal dedupe key in payload; no resend action. Configured flag describes configuration presence, not connectivity.
- No modification to subscription pricing, invoice payment verification, native POS, realm, POS credentials or operational data.

Files changed: internal/engine/engine.go, postgres.go, mail.go, http.go, reminder_state.go, reminder_delivery.go, mail_test.go, postgres_test.go, admin_test.go, reminder_state_test.go, reminder_delivery_test.go (all under internal/engine); REPORT.md.

### Evidence

- Remote feature commits and source files pushed: PASS, subject to final ref verification after report commit.
- Go focused tests: 3 PASS, 0 FAIL, 0 SKIP (TestReminderRetryState, TestReminderAmbiguousOutcome, TestReminderEligibility). Actual local execution with Go 1.23.2: GO111MODULE=off go test -v -count=1 in isolated package containing unchanged committed reminder_state.go and reminder_state_test.go and copied Reminder type. git hash-object matched b4d62c7c133752d981d193da9e8da29913f09858 and 2f36583e9964a69fc23115c97bb31aa34389ceb6. gofmt -l on both files returned no paths.
- Full engine gofmt/vet/build/test and race execution: NOT RUN. Local Go 1.23.2 vs go.mod 1.24; getent hosts github.com returned no address. No full repository checkout attempted in this slice.
- JSON concurrent dispatch/restart, full HTTP admin gate and existing mail test: tests authored/updated, NOT RUN.
- PostgreSQL dual-pool claims, interruption, retry timing and paid-reminder suppression in TestPostgresStoreCycle: authored, NOT RUN; disposable database and Go 1.24 required.
- Actual SMTP relay acceptance, timeout, QUIT failure, delivery and deployment: NOT RUN. No production emails sent.

### Decisions and limitations

Five attempts, exponential delays and five-minute interruption review cutoff are implementation defaults; no owner-specified retry policy existed. SMTP and database commits cannot be exactly atomic: unknown acceptance is held for operator review, not silently marked sent or retried. This prevents automatic replay but may leave a legitimately undelivered message needing intervention. Eligibility is checked immediately before claiming; a concurrent payment after claim or while SMTP is in flight cannot retract a message. JSON is development only; cross-process locking is supported by PostgreSQL, not shared JSON files. Manual redelivery deliberately omitted pending an authorized reconciliation workflow. For migration, do not run old and new dispatch workers concurrently; Muse should stop old workers before coordinated rollout. Keep original SMTP relay IP approval/configuration with owner.

### Next queue

Next independent source slice: transactional integrity of the PostgreSQL billing cycle (expiry, tenant suspension, renewal invoice and reminder currently use separate writes). Keep existing commercial behavior and test concurrency/rollback against disposable PostgreSQL. Native POS SSO, verified login-email migration, plan activation and proration remain contract-dependent. No production deployment; Muse gates/merges/deploys.

---

## Previous delivery (preserved)

# Zill Bill delivery report — 2026-12-15

## Customer invoice statements — source delivered, Muse gate pending

Branch: chatgpt/customer-invoice-statements.
Implementation commit: c4d65416e21dcd0e7053c4334c43d64a791a67ab.
Paired website implementation: asadchoudharry/zillbillwebsite@309ffa07743e8b5d0975910af66cf912dd242bdf.
Parent account-management delivery preserved: 87ef854cd28c098c3e19f4616744250387437686.

The next independent billing slice is a read-only, authenticated customer invoice statement. GET /api/v1/customer/invoices/{id}/statement uses existing owner-session authorization, account-scoped invoice lookup in both stores, exact integer-paisa formatting, escaped HTML and print styling. It shows the current restaurant name explicitly as current data, and recorded invoice period, amount, status and paid date. No tax invoice, gateway receipt, payment initiation, entitlement mutation or POS integration is claimed. Responses enforce no-store, noindex and restrictive document headers. Website adds the per-invoice statement action and preserves document protections through the engine proxy.

Files: internal/engine/customer.go, internal/engine/customer_invoice_statement.go, internal/engine/customer_invoice_statement_test.go, internal/engine/customer_test.go. This report commit includes only Go test formatting and this report.

## Evidence

- Remote branch ref and implementation parent/changed files verified: PASS.
- Exact committed source and unit-test blobs copied locally and verified with git hash-object: e77d0cba9c560bb9a48faa2daf85c9c654070c22 and ae3d98956fecc215e7d164b00fee62d34dc085f6.
- Standalone Go 1.23.2 renderer harness extracted the unchanged record type and rendering functions from that verified source, supplied a minimal Invoice type, and executed the committed rendering and integer amount tests: 2 PASS, 0 FAIL. This is not a full engine build or endpoint execution.
- gofmt parsed both new Go files; test struct formatting was corrected in this report commit.
- Full engine build/vet/test, HTTP authorization/isolation regressions and PostgreSQL integration: NOT RUN. Repository requires Go 1.24; local Go is 1.23.2, and the prior checkout/DNS blocker remains assigned to Muse. No full checkout was attempted in this slice.
- Production deployment: NOT RUN. Muse gates and deploys the paired branches.

## Queue and boundaries

Original POS SSO remains blocked on the native POS repository/authentication contract. Upgrade activation/proration remains blocked on commercial rules. Verified login-email changes remain blocked on account identity migration/linkage rules; email is an existing identity key. No auth bypass or speculative integration was added. Independent next candidate: billing reminder delivery reliability (duplicate-send handling, retry/dispatch status and safe operator visibility), subject to existing billing contracts. Do not mark the unexecuted gates PASS.
