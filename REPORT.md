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
