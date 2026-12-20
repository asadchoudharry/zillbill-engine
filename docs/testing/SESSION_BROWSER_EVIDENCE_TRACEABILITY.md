# B01–B12 evidence traceability checklist (blank reference)

This offline reference maps the existing acceptance IDs to security outcomes and exact version-2 manifest fields. It is not an execution harness, route inventory, or evidence of acceptance. Muse must privately confirm the authorized route identity and actual outcome for the selected isolated deployment; keep deployment locators, account data and credentials out of the repository. Never execute against the Restu production apex/www or any unapproved environment.

Use the [blank manifest](SESSION_BROWSER_EVIDENCE_TEMPLATE.json) and [independent review checklist](SESSION_BROWSER_MUSE_REVIEW_CHECKLIST.md). Each row's check names are relative to `scenarios.<ID>.checks`; they describe claims to verify, not instructions for manipulating a session.

| Scenario | Functional area | Expected security outcome | Manifest check keys | Required evidence kinds for PASS |
|---|---|---|---|---|
| B01 | Authentication | Successful authentication produces one consistent session. | `authenticatedLanding`, `cookiePolicyMatched`, `oneEffectiveSession` | browser, backend, cleanup |
| B02 | Rejected authentication | The rejected interaction grants no authenticated state or identity disclosure. | `genericRejection`, `noAuthenticatedUi`, `noNewSession`, `noIdentityLeak` | browser, backend, cleanup |
| B03 | Session continuity | The same valid session remains consistent across supported browser views. | `reloadAuthenticated`, `secondTabAuthenticated`, `sessionConsistent` | browser, backend, cleanup |
| B04 | Logout | The session is invalidated and the browser returns to unauthenticated state. | `serverSessionRemoved`, `expectedCookieScopesCleared`, `revisitUnauthenticated` | browser, backend, cleanup |
| B05 | Cookie policy consistency | Session selection is deterministic and invalidated state cannot authorize access. | `deterministicLookup`, `bothScopesCleared`, `noStaleAuthorization` | browser, backend, cleanup |
| B06 | Individual session management | Only the selected session is invalidated. | `selectedSessionRejected`, `currentSessionPreserved` | browser, backend, cleanup |
| B07 | Bulk session management | The current authorized session is retained; other designated sessions are invalidated. | `otherSessionsRejected`, `currentSessionPreserved` | browser, backend, cleanup |
| B08 | Credential change | Credential change has the expected session and credential lifecycle outcomes. | `currentSessionPreserved`, `otherSessionsRejected`, `oldPasswordRejected`, `newPasswordAccepted` | browser, backend, cleanup |
| B09 | Service failure handling | The expected service-unavailable result is recorded without partial success. | `http503Observed`, `noPartialSuccess`, `noPrematureCookieClear` | browser, backend, cleanup |
| B10 | Origin scope policy | All approved origin aliases satisfy the expected cookie and logout policy. | `approvedOriginsCovered`, `cookiePolicyMatched`, `unrelatedOriginExcluded`, `expectedLogoutScopesCleared` | browser, backend, cleanup |
| B11 | Session expiry | Expired state is rejected; unrelated valid state remains unaffected. | `expiredSessionRejected`, `freshSessionPreserved`, `expiredCleanupVerified`, `browserNoLongerAuthenticated` | browser, backend, cleanup |
| B12 | Concurrent lifecycle | Independent contexts remain isolated and lifecycle state stays consistent. | `independentContextsIsolated`, `parallelLifecycleCompleted`, `noStaleAuthorization`, `noResurrection`, `noDeadlock` | browser, backend, cleanup |

## Shared evidence fields

- `candidateSha` and `deployment.buildDigest`: exact selected source/build identity, reviewed privately against the independently confirmed deployment.
- `scenarios.<ID>.status`, `startedAt`, `endedAt` and `cleanupComplete`: actual recorded outcome, UTC timing and cleanup confirmation. Do not populate an unexecuted scenario.
- `scenarios.<ID>.evidence`: for a PASS claim, three distinct entries containing only `kind` (`browser`, `backend`, `cleanup`) and `sha256` of the corresponding privately retained redacted artifact. The digest is not an attestation of authenticity.
- `scenarios.B10.originResults`: existing schema fields `label`, `cookiePolicyMatched` and `logoutScopesCleared`; use approved symbolic aliases only.
- Keep the route-to-case identity reference with the private reviewer record, bound to the selected commit and build. Do not add URLs, request or response payloads, raw headers, cookie values, session identifiers, credentials or personal data to the committed manifest or checklist.
- Reviewer independently validates artifact authenticity, redaction, candidate identity and cleanup. A local fixture or CI result is supporting evidence only and cannot establish deployed acceptance.

## Deployment evidence metadata coverage

These are exact field names relative to `deployment` in the v2 manifest. The table inventories metadata for review, not configuration instructions. The committed blank manifest does not establish any of these confirmations.

| Manifest deployment keys | Reviewer evidence handling |
|---|---|
| `deployedSha`, `buildDigest`, `schemaVersion` | Candidate and schema identity: private reviewer confirms against the approved build. |
| `environmentLabel`, `browserVersion`, `playwrightVersion`, `originLabels` | Use only symbolic environment/origin labels and recorded version metadata. |
| `ownerApprovalDigest` | Digest of the privately held owner authorization record; not a substitute for authorization. |
| `isolatedNonRestuEnvironment`, `syntheticAccountsOnly`, `httpsVerified`, `sameDisposableBackend` | Reviewer confirms isolation and approved synthetic-only scope. |
| `cleanupPlanVerified`, `redactionVerified` | Reviewer confirms cleanup and redaction arrangements. |
| `expiryControlApproved`, `concurrencyScopeApproved`, `cookiePolicy`, `twoSyntheticAccountsConfirmed`, `passwordChangeScopeApproved`, `storageFailureControlApproved` | Reviewer confirms applicable scope and policy attestations from the private approval record. |


## Nested evidence schema coverage

Exact object member names are listed here for offline review of the existing schema; this is not a deployment or test execution specification. The shared scenario object includes the additional `originResults` member only for B10.

| Manifest object | Exact member names | Review purpose |
|---|---|---|
| `record` | `schemaVersion`, `candidateSha`, `deployment`, `scenarios` | Top-level schema and candidate identity. |
| `scenarios.<ID>` | `status`, `startedAt`, `endedAt`, `checks`, `cleanupComplete`, `evidence` | Shared scenario result metadata, check claims and private artifact references. |
| `deployment.cookiePolicy` | `scope`, `rootPath`, `secure`, `httpOnly`, `sameSite` | Summarized policy metadata; never retain raw cookies or credentials. |
| `scenarios.<ID>.evidence[]` | `kind`, `sha256` | Category and digest of a privately retained, redacted artifact. |
| `scenarios.B10.originResults[]` | `label`, `cookiePolicyMatched`, `logoutScopesCleared` | Symbolic result labels and boolean assertions only. |


Independent deployed acceptance: **NOT RUN**. Release readiness: **NOT READY**.
