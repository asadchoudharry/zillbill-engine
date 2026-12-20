import { readEvidenceRecordSnapshot } from './read-local-evidence.mjs';
import { fileURLToPath } from 'node:url';
import { resolve } from 'node:path';

const SHA = /^[0-9a-f]{40}$/;
const DIGEST = /^[0-9a-f]{64}$/;
const LABEL = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/;
const VERSION = /^[0-9]+(?:\.[0-9]+){1,4}$/;
const statuses = new Set(['PASS', 'FAIL', 'NOT RUN']);
const evidenceKinds = ['browser', 'backend', 'cleanup'];
const subsetChecks = Object.freeze({
  B10: ['approvedOriginsCovered', 'cookiePolicyMatched', 'unrelatedOriginExcluded', 'expectedLogoutScopesCleared'],
  B11: ['expiredSessionRejected', 'freshSessionPreserved', 'expiredCleanupVerified', 'browserNoLongerAuthenticated'],
  B12: ['independentContextsIsolated', 'parallelLifecycleCompleted', 'noStaleAuthorization', 'noResurrection', 'noDeadlock']
});
const fullChecks = Object.freeze({
  B01: ['authenticatedLanding','cookiePolicyMatched','oneEffectiveSession'],
  B02: ['genericRejection','noAuthenticatedUi','noNewSession','noIdentityLeak'],
  B03: ['reloadAuthenticated','secondTabAuthenticated','sessionConsistent'],
  B04: ['serverSessionRemoved','expectedCookieScopesCleared','revisitUnauthenticated'],
  B05: ['deterministicLookup','bothScopesCleared','noStaleAuthorization'],
  B06: ['selectedSessionRejected','currentSessionPreserved'],
  B07: ['otherSessionsRejected','currentSessionPreserved'],
  B08: ['currentSessionPreserved','otherSessionsRejected','oldPasswordRejected','newPasswordAccepted'],
  B09: ['http503Observed','noPartialSuccess','noPrematureCookieClear'],
  ...subsetChecks
});
const baseDeploymentKeys = ['deployedSha', 'buildDigest', 'schemaVersion', 'environmentLabel',
  'browserVersion', 'playwrightVersion', 'originLabels', 'ownerApprovalDigest', 'cookiePolicy',
  'isolatedNonRestuEnvironment', 'syntheticAccountsOnly', 'httpsVerified',
  'sameDisposableBackend', 'cleanupPlanVerified', 'redactionVerified',
  'expiryControlApproved', 'concurrencyScopeApproved'];
const fullOnlyApprovals = ['twoSyntheticAccountsConfirmed', 'passwordChangeScopeApproved', 'storageFailureControlApproved'];

function reject(field) {
  // Deliberately log only fixed schema labels, never untrusted values.
  throw new Error('Invalid evidence field: ' + field);
}

function exactObject(value, keys, field) {
  if (!value || typeof value !== 'object' || Array.isArray(value) ||
      Object.keys(value).length !== keys.length ||
      keys.some(key => !Object.hasOwn(value, key))) reject(field);
}

function optionalString(value, regex, field) {
  if (value !== null && (typeof value !== 'string' || !regex.test(value))) reject(field);
}

function utc(value, field) {
  if (typeof value !== 'string' || !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$/.test(value)) reject(field);
  const date = new Date(value);
  if (!Number.isFinite(date.getTime()) || date.toISOString() !== value) reject(field);
  return date.getTime();
}

// Offline structural validation only. No network, credentials, database access,
// deployment operations, browser automation, or independent evidence attestation.
export function validateDeployedEvidence(record, expectedSha, { requireFull = false } = {}) {
  if (typeof expectedSha !== 'string' || !SHA.test(expectedSha)) reject('expectedSha');
  exactObject(record, ['schemaVersion', 'candidateSha', 'deployment', 'scenarios'], 'record');
  if (record.schemaVersion !== 1 && record.schemaVersion !== 2) reject('schemaVersion');
  const full = record.schemaVersion === 2;
  if (requireFull && !full) reject('requiredFullScope');
  const checks = full ? fullChecks : subsetChecks;
  const scope = Object.keys(checks);
  const deploymentKeys = full ? [...baseDeploymentKeys, ...fullOnlyApprovals] : baseDeploymentKeys;
  const approvals = deploymentKeys.slice(9);
  optionalString(record.candidateSha, SHA, 'candidateSha');
  if (record.candidateSha !== null && record.candidateSha !== expectedSha) reject('candidateSha');

  const d = record.deployment;
  exactObject(d, deploymentKeys, 'deployment');
  optionalString(d.deployedSha, SHA, 'deployment.deployedSha');
  if (d.deployedSha !== null && d.deployedSha !== expectedSha) reject('deployment.deployedSha');
  optionalString(d.buildDigest, /^sha256:[0-9a-f]{64}$/, 'deployment.buildDigest');
  optionalString(d.schemaVersion, LABEL, 'deployment.schemaVersion');
  optionalString(d.environmentLabel, /^disposable-[a-z0-9-]{1,32}$/, 'deployment.environmentLabel');
  optionalString(d.browserVersion, VERSION, 'deployment.browserVersion');
  optionalString(d.playwrightVersion, VERSION, 'deployment.playwrightVersion');
  optionalString(d.ownerApprovalDigest, DIGEST, 'deployment.ownerApprovalDigest');
  if (!Array.isArray(d.originLabels) || d.originLabels.length > 8 ||
      d.originLabels.some(label => typeof label !== 'string' || !/^origin-[0-9]{2}$/.test(label)) ||
      new Set(d.originLabels).size !== d.originLabels.length) reject('deployment.originLabels');
  if (d.cookiePolicy !== null) {
    exactObject(d.cookiePolicy, ['scope', 'rootPath', 'secure', 'httpOnly', 'sameSite'], 'deployment.cookiePolicy');
    if (d.cookiePolicy.scope !== 'parent-domain' || d.cookiePolicy.rootPath !== true ||
        d.cookiePolicy.secure !== true || d.cookiePolicy.httpOnly !== true ||
        d.cookiePolicy.sameSite !== 'Lax') reject('deployment.cookiePolicy');
  }
  if (approvals.some(key => typeof d[key] !== 'boolean')) reject('deployment.approvals');

  exactObject(record.scenarios, scope, 'scenarios');
  const recordedClaims = {};
  const seenDigests = new Set();
  for (const id of scope) {
    const scenario = record.scenarios[id];
    const field = 'scenarios.' + id;
    exactObject(scenario, ['status', 'startedAt', 'endedAt', 'checks', 'cleanupComplete', 'evidence',
      ...(id === 'B10' ? ['originResults'] : [])], field);
    if (!statuses.has(scenario.status)) reject(field + '.status');
    exactObject(scenario.checks, checks[id], field + '.checks');
    const values = Object.values(scenario.checks);
    if (values.some(value => value !== null && typeof value !== 'boolean')) reject(field + '.checks');
    if (scenario.cleanupComplete !== null && typeof scenario.cleanupComplete !== 'boolean') reject(field + '.cleanupComplete');
    if (!Array.isArray(scenario.evidence) || scenario.evidence.length > evidenceKinds.length) reject(field + '.evidence');
    recordedClaims[id] = scenario.status;
    const origins = new Set();
    if (id === 'B10') {
      if (!Array.isArray(scenario.originResults) || scenario.originResults.length > d.originLabels.length) reject(field + '.originResults');
      for (const item of scenario.originResults) {
        exactObject(item, ['label', 'cookiePolicyMatched', 'logoutScopesCleared'], field + '.originResults');
        if (!d.originLabels.includes(item.label) || origins.has(item.label) ||
            typeof item.cookiePolicyMatched !== 'boolean' ||
            typeof item.logoutScopesCleared !== 'boolean') reject(field + '.originResults');
        origins.add(item.label);
      }
    }

    if (scenario.status === 'NOT RUN') {
      if (scenario.startedAt !== null || scenario.endedAt !== null ||
          values.some(value => value !== null) || scenario.cleanupComplete !== null ||
          scenario.evidence.length !== 0 || (id === 'B10' && origins.size !== 0)) reject(field + '.notRun');
      continue;
    }

    // A claimed execution must bind to the independently supplied candidate
    // and owner-attested isolated environment. A fixture result cannot satisfy it.
    if (record.candidateSha !== expectedSha || d.deployedSha !== expectedSha ||
        deploymentKeys.slice(1, 9).some(key => key !== 'originLabels' && d[key] === null) ||
        d.originLabels.length < 2 || approvals.some(key => d[key] !== true)) reject('deployment.executionPrerequisites');
    if (utc(scenario.startedAt, field + '.startedAt') > utc(scenario.endedAt, field + '.endedAt')) reject(field + '.timeOrder');

    const kinds = new Set();
    for (const item of scenario.evidence) {
      exactObject(item, ['kind', 'sha256'], field + '.evidence');
      if (!evidenceKinds.includes(item.kind) || kinds.has(item.kind) ||
          typeof item.sha256 !== 'string' || !DIGEST.test(item.sha256) ||
          seenDigests.has(item.sha256)) reject(field + '.evidence');
      kinds.add(item.kind);
      seenDigests.add(item.sha256);
    }
    // Positive summaries must agree with the supporting details even when
    // another check or cleanup failed. Partial failed reports may use null.
    if (id === 'B10') {
      const completeOrigins = origins.size === d.originLabels.length;
      if ((scenario.checks.approvedOriginsCovered === true && !completeOrigins) ||
          (scenario.checks.cookiePolicyMatched === true && scenario.originResults.some(item => !item.cookiePolicyMatched)) ||
          (scenario.checks.expectedLogoutScopesCleared === true && scenario.originResults.some(item => !item.logoutScopesCleared))) reject(field + '.originResults');
    }
    if (scenario.status === 'PASS') {
      if (id === 'B10' && (origins.size !== d.originLabels.length ||
          scenario.originResults.some(item => !item.cookiePolicyMatched || !item.logoutScopesCleared))) reject(field + '.originResults');
      if (values.some(value => value !== true) || scenario.cleanupComplete !== true ||
          evidenceKinds.some(kind => !kinds.has(kind))) reject(field + '.passRequirements');
    } else {
      if (!scenario.evidence.length ||
          (!values.includes(false) && scenario.cleanupComplete !== false)) reject(field + '.failRequirements');
    }
  }

  const claims = Object.values(recordedClaims);
  const claimStatus = claims.includes('FAIL') ? 'FAIL' : claims.includes('NOT RUN') ? 'NOT RUN' : 'PASS';
  return {
    candidateSha: expectedSha,
    packageValidation: 'PASS',
    reviewScope: full ? 'B01-B12' : 'B10-B12',
    fullScopeClaimsReady: full && claimStatus === 'PASS',
    recordedClaims,
    claimStatus,
    reviewHandoffReady: claimStatus === 'PASS',
    independentAcceptance: 'NOT RUN',
    releaseReadiness: 'NOT READY',
    note: 'Structural claims only; Muse must independently verify privately held redacted artifacts, deployment identity and full B01-B12 acceptance.'
  };
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  try {
    const requireFull = process.argv.length === 5 && process.argv[4] === '--require-full';
    if (process.argv.length !== 4 && !requireFull) throw new Error('Usage: node validate-deployed-evidence.mjs <local-json-file> <expected-commit-sha> [--require-full]');
    let snapshot;
    try {
      snapshot = readEvidenceRecordSnapshot(process.argv[2]);
    } catch {
      reject('record.readOrParse');
    }
    const result = validateDeployedEvidence(snapshot.record, process.argv[3], { requireFull });
    process.stdout.write(JSON.stringify({ ...result, recordSha256: snapshot.recordSha256 }, null, 2) + '\n');
    process.exitCode = result.claimStatus === 'PASS' ? 0 : result.claimStatus === 'FAIL' ? 1 : 2;
  } catch (error) {
    // Only errors emitted by the schema validator are allowed out.
    const message = /^Invalid evidence field: [A-Za-z0-9.]+$/.test(error.message) ||
      error.message.startsWith('Usage: ') ? error.message : 'Evidence package rejected';
    process.stderr.write(message + '\n');
    process.exitCode = 1;
  }
}
