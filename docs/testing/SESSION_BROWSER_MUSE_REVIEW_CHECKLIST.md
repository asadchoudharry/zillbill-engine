# Muse independent B01–B12 review record (blank)

This is an offline handoff template, not evidence of execution or authorization to deploy. Copy it to a private location; never commit a filled checklist, private artifacts, credentials or deployment locators. All acceptance outcomes are initially NOT RUN.

## A. Candidate and source gate

- Repository / branch: ____________________
- Independently selected full candidate commit SHA: ____________________
- Immutable build digest and schema identity: ____________________
- Exact-candidate Go workflow run ID and final conclusion: ____________________
- Exact-candidate browser workflow run ID and final conclusion: ____________________
- Exact-candidate offline document consistency evidence: ____________________
- Reviewed manifest SHA-256 (must match both offline CLI `recordSha256` results): ____________________
- Reviewer's private approval-record reference: ____________________

Confirm Go and browser CI are final and successful on the selected SHA. Record a successful offline document-consistency check on that same SHA, using the workflow run ID and final conclusion or an independently reproduced local check with its exact commit and result if the path-filtered workflow did not run. A successful fixture-only CI or offline check is not deployed acceptance. If the build or SHA changes, create a new independent review record instead of transferring previous outcomes.

When the offline workflow runs, retain its `zillbill-offline-evidence` summary artifact with the review record. Match its repository, candidate SHA, workflow run and attempt to the independently verified successful CI run. Confirm the workflow and blank-manifest SHA-256 values against the selected candidate. This summary covers synthetic offline checks only; it is not a private acceptance record, browser evidence, or release authorization.

The separate isolated browser fixture workflow runs only the two committed synthetic fixture files, without deployed-environment inputs. Retain its redacted `zillbill-browser-fixtures` summary and confirm identity, workflow digest and four passing fixture results against the exact candidate. This is supporting browser-mechanics evidence only, not the exact-candidate application browser gate or B01–B12 deployed acceptance.

## B. Independent evidence review

Use the [version-2 blank manifest](SESSION_BROWSER_EVIDENCE_TEMPLATE.json), [execution runbook](SESSION_BROWSER_EXECUTION_RUNBOOK.md) and [offline validation instructions](../../browser-tests/README.md). Use the [evidence traceability checklist](SESSION_BROWSER_EVIDENCE_TRACEABILITY.md) to align each scenario with the exact manifest checks. Require full scope in both offline commands. A zero exit code is necessary for a complete review-ready claim package but not sufficient for acceptance.

| Review gate | Result |
|---|---|
| Candidate/build identity independently confirmed | NOT RUN |
| Owner approval, environment isolation and synthetic-only scope independently confirmed | NOT RUN |
| Exact-candidate Go and browser CI reviewed | NOT RUN |
| Exact-candidate offline document consistency reviewed | NOT RUN |
| Full-scope structural validation | NOT RUN |
| Full-scope artifact byte integrity | NOT RUN |
| Redaction and evidence authenticity independently reviewed | NOT RUN |
| Cleanup evidence independently reviewed | NOT RUN |

## C. Scenario review

Use the [acceptance matrix](SESSION_BROWSER_ACCEPTANCE.md) and the runbook as the criteria. For each B01–B12 entry, inspect the privately retained evidence and independently record PASS, FAIL or NOT RUN. Missing, incomplete or uncertain evidence stays NOT RUN; observed failure stays FAIL until a new verified run resolves it. Do not infer a scenario result from the aggregate CI or the manifest alone.

| Scenario | Independent result | Private evidence reference |
|---|---|---|
| B01 | NOT RUN | — |
| B02 | NOT RUN | — |
| B03 | NOT RUN | — |
| B04 | NOT RUN | — |
| B05 | NOT RUN | — |
| B06 | NOT RUN | — |
| B07 | NOT RUN | — |
| B08 | NOT RUN | — |
| B09 | NOT RUN | — |
| B10 | NOT RUN | — |
| B11 | NOT RUN | — |
| B12 | NOT RUN | — |

## D. Final disposition

- Independent B01–B12 acceptance: **NOT RUN**
- Release readiness: **NOT READY**
- Reviewer and UTC review date: ____________________
- Remaining blockers / remediation reference: ____________________

Only Muse may change the disposition after independently verifying all prerequisites and all twelve outcomes against the exact candidate. Failed or incomplete gates block release; no tooling result substitutes for owner-environment evidence. This template does not authorize a merge, deployment, migration, access to a live host or any changes to existing surfaces. Never install, deploy or migrate Zill Bill onto the Restu server or overwrite Restu apex/www.
