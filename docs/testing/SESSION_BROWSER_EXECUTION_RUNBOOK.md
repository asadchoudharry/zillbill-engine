# Session Browser Acceptance Execution Runbook

Status: PREPARATION ONLY — no owner disposable HTTPS target was supplied or accessible during this work. All real-browser scenarios remain NOT RUN.

## 1. Hard execution gate

Do not launch Playwright or contact any host until the owner supplies and confirms all of the following for one isolated disposable environment:

- App HTTPS origin
- Authentication/API HTTPS origin(s)
- DNS resolution and valid TLS for every supplied origin
- Exact candidate source SHA deployed
- Deployed build/image identifier
- Database migration/schema version
- Owner-approved cookie policy (Domain, Path, Secure, HttpOnly, SameSite)
- Synthetic tenant
- Synthetic primary test account and second synthetic account
- Test credentials injected by the owner through the CI secret manager
- Disposable PostgreSQL connection provisioned through the owner secret manager
- Database reset and test-session cleanup procedure
- Playwright runner access and browser version
- Owner approval for isolated failure-injection controls

Do not put credential values, cookie values, database URLs, API tokens, or private endpoints in this document, source control, screenshots, traces, or reports. Record only variable/secret names and redacted evidence.

## 2. Fail-closed preflight

The operator must mark every scenario NOT RUN if any precondition is absent or uncertain.

1. Confirm both origins are HTTPS and belong to the same owner-approved disposable environment.
2. Confirm DNS and TLS hostname validation for every origin.
3. Confirm the deployed source SHA equals the candidate SHA selected for acceptance; a different SHA requires a new run record.
4. Confirm build/image and database schema/migration identifiers.
5. Confirm synthetic-only identities and test data.
6. Confirm test credentials and database connection are supplied by owner-managed secrets, never hard-coded.
7. Confirm expected cookie attributes and whether each hostname is expected to use host-only or parent-domain cookies.
8. Confirm Playwright/browser versions and redaction of credentials, authorization headers, cookie values and storage state.
9. Confirm the failure-injection deployment is isolated from all non-test systems.
10. Confirm database reset and session cleanup can be completed and verified.

A preflight blocker is NOT RUN, not PASS and not a scenario FAIL. Never substitute a guessed URL, endpoint, selector, tenant, account or credential.

## 3. Scenario execution matrix

| ID | Scenario | Required evidence for PASS |
|---|---|---|
| B01 | Fresh login | Authenticated landing; expected cookie flags/scope; one effective session |
| B02 | Invalid login | Generic rejection; no authenticated UI; no new session |
| B03 | Session persistence | Reload and second tab remain consistently authenticated |
| B04 | Logout | Server-side session removed; intended cookies invalidated; refresh cannot restore access |
| B05 | Duplicate cookie scopes | Host-only and domain cookie handling deterministic; logout clears both as designed |
| B06 | Individual revocation | Target device session rejected; current session remains valid |
| B07 | Bulk revocation | Other sessions rejected; current session remains valid |
| B08 | Password change | Current session retained; other sessions revoked; old/new password behavior verified |
| B09 | Storage failure | Isolated injected failure returns expected unavailable response; no partial success or premature cookie clear |
| B10 | Cross-subdomain behavior | Every owner-approved hostname exhibits the configured host-only/domain cookie policy |
| B11 | Expiry | Expired session rejected; refreshed session not deleted by cleanup |
| B12 | Concurrency | Parallel login/logout/revoke/multi-cookie operations show no resurrection, stale authorization or deadlock |

Each scenario must have its own PASS / FAIL / NOT RUN result. A full run is not PASS if any scenario is FAIL or NOT RUN.

## 4. Evidence record template

Create one sanitized record per scenario with:

- Scenario ID
- UTC start/end time
- Repository and branch
- Exact source SHA deployed
- Deployment build/image identifier
- Database schema/migration version
- App/auth origin labels (use owner-approved aliases if endpoints are sensitive)
- Browser and Playwright versions
- Result: PASS / FAIL / NOT RUN
- Sanitized HTTP status and observable UI result
- Cookie attribute metadata only; redact all cookie names if sensitive and always redact values
- Synthetic database row counts / session state summary
- Screenshot or trace reference with credentials, headers, cookie values and storage state redacted
- Failure details and linked remediation commit, if applicable
- Post-run reset and session-cleanup result

## 5. Failure and remediation protocol

- Stop the affected scenario on unexpected cross-environment navigation, TLS failure, non-synthetic identity, production data, or secret exposure.
- Preserve redacted evidence; do not retry against a different build under the same run identifier.
- Fix only a reproducible source defect, add a regression test, push a new candidate SHA, and rerun exact-HEAD Go CI.
- Deploy only through the owner's approved disposable-environment process; this runbook grants no deployment authority.
- Repeat affected browser scenarios against the new exact SHA. Re-run all 12 before declaring the complete browser gate PASS.
- Reset the database and revoke all test sessions; verify cleanup before closing the run.

## 6. Release decision

Browser acceptance remains NOT RUN until all 12 scenarios execute against the exact deployed candidate and have recorded evidence. Production remains NOT READY until browser acceptance passes and Muse completes its independent release gate. This runbook does not authorize merge, deployment, production access, or customer-data testing.

## 7. B10–B12 structured evidence handoff (offline)

1. Copy [B10_B12_EVIDENCE_TEMPLATE.json](B10_B12_EVIDENCE_TEMPLATE.json) into a private local directory; its initial scenario statuses are all NOT RUN.
2. Only Muse/owner fills the record after confirming the exact candidate deployment and the isolation requirements above. No deployment or host probing is performed by the validator. Keep all origins as opaque aliases `origin-01`, `origin-02`, etc.; keep the actual mapping and owner approval privately. Use a digest of the immutable build and a digest of the owner approval record. Record the expected parent-domain/root-path/Secure/HttpOnly/SameSite=Lax policy.
3. For B10 record the result for every approved origin; B11 requires evidence of server expiry rejection, fresh-session preservation and cleanup; B12 requires isolated independent contexts and evidence of correct lifecycle completion and absence of stale authorization, resurrection and deadlock. These are review criteria, not an executable remote runner.
4. For each executed scenario, record UTC timestamps (ISO format with milliseconds), check outcomes, cleanup result and the SHA-256 digests of the separately retained redacted browser, backend and cleanup evidence. An incomplete scenario stays NOT RUN; a documented failure stays FAIL. Do not include raw evidence, secrets or production/customer data in the JSON.
5. From `browser-tests`, run `npm run validate:deployed-evidence -- /path/to/private/record.json EXPECTED_FULL_COMMIT_SHA`. The expected SHA must come from Muse independently, not copied from an untrusted record. Exit 0 means all claims are structurally review-ready, 1 means invalid/FAIL, 2 means incomplete/NOT RUN.
6. Muse independently verifies the artifacts and digests, source/build identity, isolation and recorded claims. This tool cannot validate authenticity or grant deployment authority. A successful validation never changes independent acceptance from NOT RUN; the full B01–B12 gate is still separate.

Never install, migrate, test against, or deploy Zill Bill onto the Restu server or apex/www. Do not modify public DNS, production hosts or existing Zill Bill surfaces as part of this handoff.

## 8. Private artifact integrity review

Before granting any independent acceptance, Muse can run the offline integrity verifier described in [browser-tests/README.md](../../browser-tests/README.md). Keep the approval record and each scenario's browser/backend/cleanup evidence separately redacted in a private, stable local directory. The fixed filenames and independently supplied candidate SHA prevent manifest-supplied paths and candidate substitution. The verifier compares only declared SHA-256 digests; never share or commit filled manifests or artifacts.

For an incomplete record, verify any declared files but leave missing scenarios NOT RUN. A failed integrity check blocks review; a matching digest does not establish authenticity or acceptance. Muse separately reviews the contents, build identity, isolation, observed results, cleanup and complete B01–B12 gate. No live access or deployment is needed for this step.

## 9. Complete B01–B12 review package

For the complete gate, start from [SESSION_BROWSER_EVIDENCE_TEMPLATE.json](SESSION_BROWSER_EVIDENCE_TEMPLATE.json), schema version 2. All twelve scenarios initially remain NOT RUN. The first nine capture the outcome criteria from the acceptance matrix; B10–B12 retain their existing evidence contract. The full record also requires explicit owner confirmations for two synthetic accounts, password-change scope and isolated storage-failure control.

Run the two offline commands in the [browser test README](../../browser-tests/README.md) with `--require-full`. This rejects a smaller version-1 record rather than treating a subset as complete. No filled example, live endpoint, credential, failure-injection mechanism or deployment operation is included. Only Muse can independently assess actual redacted evidence and authorize the release; every missing scenario remains NOT RUN.

Both offline CLI commands use the same bounded regular-file input reader for manifests (64 KiB maximum, strict UTF-8). Keep manifests private and unlinked; malformed or unreadable records block review. This is an input-integrity safeguard only and cannot establish actual acceptance.

## 10. Independent Muse sign-off

Use the [blank independent review record](SESSION_BROWSER_MUSE_REVIEW_CHECKLIST.md) in a private location. It keeps exact-candidate CI, offline structural and artifact integrity checks, individual B01–B12 outcomes and the independent release decision separate. Record a new review for a changed candidate; do not carry acceptance across different builds. The blank record is NOT READY and every scenario is NOT RUN.

Both offline CLI JSON outputs include `recordSha256`, computed from the exact bounded record bytes parsed in that invocation. Retain the results privately and require an exact digest match between the two outputs and the reviewed manifest. If the record changes, rerun both checks and review the new snapshot. A digest match establishes byte identity only, not authenticity, execution or acceptance.

Offline manifest parsing rejects repeated JSON member names, including equivalent escaped spellings, before accepting any structured claim. A rejected manifest must be corrected by its owner and independently reviewed as a new snapshot; no acceptance result is inferred.
