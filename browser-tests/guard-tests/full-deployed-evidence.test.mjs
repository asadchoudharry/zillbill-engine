import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawnSync } from 'node:child_process';
import { validateDeployedEvidence } from '../validate-deployed-evidence.mjs';
import { verifyDeployedEvidenceArtifacts } from '../verify-deployed-evidence-artifacts.mjs';

const expected = 'a'.repeat(40);
const digest = value => createHash('sha256').update(value).digest('hex');
const full = JSON.parse(readFileSync(new URL('../../docs/testing/SESSION_BROWSER_EVIDENCE_TEMPLATE.json', import.meta.url), 'utf8'));
const subset = JSON.parse(readFileSync(new URL('../../docs/testing/B10_B12_EVIDENCE_TEMPLATE.json', import.meta.url), 'utf8'));
const ids = Array.from({ length: 12 }, (_, i) => 'B' + String(i + 1).padStart(2, '0'));
const blank = () => structuredClone(full);

// Local synthetic artifacts and claims only. No deployment or network operations.
function withFixture(fn, source = full) {
  const directory = mkdtempSync(join(tmpdir(), 'zillbill-full-evidence-'));
  try {
    const record = structuredClone(source);
    const approval = 'synthetic full approval fixture';
    writeFileSync(join(directory, 'owner-approval.redacted'), approval);
    record.candidateSha = expected;
    Object.assign(record.deployment, {
      deployedSha: expected, buildDigest: 'sha256:' + digest('fixture-build'),
      schemaVersion: 'fixture-schema-1', environmentLabel: 'disposable-fixture',
      browserVersion: '100.0.0', playwrightVersion: '1.0.0',
      originLabels: ['origin-01', 'origin-02'], ownerApprovalDigest: digest(approval),
      cookiePolicy: { scope: 'parent-domain', rootPath: true, secure: true, httpOnly: true, sameSite: 'Lax' }
    });
    for (const key of Object.keys(record.deployment)) {
      if (typeof record.deployment[key] === 'boolean') record.deployment[key] = true;
    }
    for (const [id, scenario] of Object.entries(record.scenarios)) {
      scenario.status = 'PASS';
      scenario.startedAt = '2026-01-01T00:00:00.000Z';
      scenario.endedAt = '2026-01-01T00:01:00.000Z';
      scenario.cleanupComplete = true;
      for (const key of Object.keys(scenario.checks)) scenario.checks[key] = true;
      scenario.evidence = ['browser', 'backend', 'cleanup'].map(kind => {
        const bytes = 'synthetic full fixture ' + id + ' ' + kind;
        writeFileSync(join(directory, id + '-' + kind + '.redacted'), bytes);
        return { kind, sha256: digest(bytes) };
      });
    }
    record.scenarios.B10.originResults = record.deployment.originLabels.map(label => ({
      label, cookiePolicyMatched: true, logoutScopesCleared: true
    }));
    fn(record, directory);
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
}

test('version 2 blank template contains all twelve NOT RUN scenarios', () => {
  const result = validateDeployedEvidence(blank(), expected, { requireFull: true });
  assert.deepEqual(Object.keys(result.recordedClaims), ids);
  assert.ok(Object.values(result.recordedClaims).every(s => s === 'NOT RUN'));
  assert.equal(result.reviewScope, 'B01-B12');
  assert.equal(result.fullScopeClaimsReady, false);
  const integrity = verifyDeployedEvidenceArtifacts(blank(), expected, undefined, { requireFull: true });
  assert.deepEqual(Object.keys(integrity.scenarioArtifactIntegrity), ids);
  assert.equal(integrity.declaredArtifactIntegrity, 'NOT RUN');
  assert.equal(integrity.fullReviewHandoffReady, false);
});

test('complete subset remains backward-compatible but cannot pass full scope', () => withFixture((record, dir) => {
  const result = validateDeployedEvidence(record, expected);
  assert.equal(result.reviewScope, 'B10-B12');
  assert.equal(result.reviewHandoffReady, true);
  assert.equal(result.fullScopeClaimsReady, false);
  const integrity = verifyDeployedEvidenceArtifacts(record, expected, dir);
  assert.equal(integrity.fullReviewHandoffReady, false);
  assert.throws(() => validateDeployedEvidence(record, expected, { requireFull: true }), /requiredFullScope/);
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir, { requireFull: true }), /requiredFullScope/);
}, subset));

test('complete synthetic full claims and matching files are only review-ready', () => withFixture((record, dir) => {
  const result = validateDeployedEvidence(record, expected, { requireFull: true });
  assert.equal(result.fullScopeClaimsReady, true);
  assert.equal(result.independentAcceptance, 'NOT RUN');
  const integrity = verifyDeployedEvidenceArtifacts(record, expected, dir, { requireFull: true });
  assert.equal(integrity.fullReviewHandoffReady, true);
  assert.deepEqual(Object.keys(integrity.scenarioArtifactIntegrity), ids);
  assert.ok(Object.values(integrity.scenarioArtifactIntegrity).every(s => s === 'PASS'));
  assert.equal(integrity.independentAcceptance, 'NOT RUN');
  assert.equal(integrity.releaseReadiness, 'NOT READY');
}));

test('full version rejects missing, extra or downgraded scenario sets', () => {
  const incomplete = blank(); delete incomplete.scenarios.B01;
  assert.throws(() => validateDeployedEvidence(incomplete, expected), /scenarios/);
  const extra = blank(); extra.scenarios.B13 = extra.scenarios.B01;
  assert.throws(() => validateDeployedEvidence(extra, expected), /scenarios/);
  const downgrade = blank(); downgrade.schemaVersion = 1;
  assert.throws(() => validateDeployedEvidence(downgrade, expected, { requireFull: true }), /requiredFullScope/);
});

test('all three additional full-scope owner confirmations are required', () => withFixture(record => {
  for (const label of ['twoSyntheticAccountsConfirmed', 'passwordChangeScopeApproved', 'storageFailureControlApproved']) {
    const copy = structuredClone(record); copy.deployment[label] = false;
    assert.throws(() => validateDeployedEvidence(copy, expected), /executionPrerequisites/);
  }
}));

test('B01-B09 cannot claim PASS with missing check, negative outcome or absent evidence category', () => withFixture(record => {
  for (const id of ids.slice(0, 9)) {
    const key = Object.keys(record.scenarios[id].checks)[0];
    const missing = structuredClone(record); delete missing.scenarios[id].checks[key];
    assert.throws(() => validateDeployedEvidence(missing, expected), /checks/);
    const negative = structuredClone(record); negative.scenarios[id].checks[key] = false;
    assert.throws(() => validateDeployedEvidence(negative, expected), /passRequirements/);
    const absent = structuredClone(record); absent.scenarios[id].evidence.pop();
    assert.throws(() => validateDeployedEvidence(absent, expected), /passRequirements/);
  }
}));

test('mixed full-scope outcomes are not ready and failure is retained', () => withFixture((record, dir) => {
  record.scenarios.B01 = blank().scenarios.B01;
  for (const kind of ['browser', 'backend', 'cleanup']) rmSync(join(dir, 'B01-' + kind + '.redacted'));
  let result = verifyDeployedEvidenceArtifacts(record, expected, dir);
  assert.equal(result.claimStatus, 'NOT RUN');
  assert.equal(result.scenarioArtifactIntegrity.B01, 'NOT RUN');
  assert.equal(result.fullReviewHandoffReady, false);
  record.scenarios.B09.status = 'FAIL';
  record.scenarios.B09.checks.http503Observed = false;
  result = verifyDeployedEvidenceArtifacts(record, expected, dir);
  assert.equal(result.claimStatus, 'FAIL');
  assert.equal(result.fullReviewHandoffReady, false);
}));

test('full integrity verification checks early-scenario files and rejects cross-scope digest reuse', () => withFixture((record, dir) => {
  rmSync(join(dir, 'B02-backend.redacted'));
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir), /B02.backend/);
  record.scenarios.B12.evidence[0].sha256 = record.scenarios.B01.evidence[0].sha256;
  assert.throws(() => validateDeployedEvidence(record, expected), /evidence/);
}));

test('both CLIs support require-full and reject subset downgrade', () => {
  const dir = mkdtempSync(join(tmpdir(), 'zillbill-full-cli-'));
  try {
    const path = join(dir, 'record.json');
    for (const [script, args] of [
      ['validate-deployed-evidence.mjs', []],
      ['verify-deployed-evidence-artifacts.mjs', [dir]]
    ]) {
      const scriptPath = fileURLToPath(new URL('../' + script, import.meta.url));
      writeFileSync(path, JSON.stringify(subset));
      const rejected = spawnSync(process.execPath, [scriptPath, path, expected, ...args, '--require-full'], { encoding: 'utf8' });
      assert.equal(rejected.status, 1);
      assert.match(rejected.stderr, /requiredFullScope/);
      writeFileSync(path, JSON.stringify(full));
      const incomplete = spawnSync(process.execPath, [scriptPath, path, expected, ...args, '--require-full'], { encoding: 'utf8' });
      assert.equal(incomplete.status, 2, incomplete.stderr);
      assert.equal(JSON.parse(incomplete.stdout).reviewScope, 'B01-B12');
      assert.equal(JSON.parse(incomplete.stdout).independentAcceptance, 'NOT RUN');
    }
  } finally { rmSync(dir, { recursive: true, force: true }); }
});

test('failed records cannot assert a positive summary that conflicts with detailed results', () => {
  for (const source of [subset, full]) {
    withFixture(record => {
      const s = record.scenarios.B10;
      s.status = 'FAIL';
      s.cleanupComplete = false;
      for (const [summary, detail] of [
        ['cookiePolicyMatched', 'cookiePolicyMatched'],
        ['expectedLogoutScopesCleared', 'logoutScopesCleared']
      ]) {
        const inconsistent = structuredClone(record);
        inconsistent.scenarios.B10.originResults[0][detail] = false;
        assert.throws(() => validateDeployedEvidence(inconsistent, expected), /originResults/);
        inconsistent.scenarios.B10.checks[summary] = false;
        assert.equal(validateDeployedEvidence(inconsistent, expected).claimStatus, 'FAIL');
      }
      const incomplete = structuredClone(record);
      incomplete.scenarios.B10.originResults.pop();
      assert.throws(() => validateDeployedEvidence(incomplete, expected), /originResults/);
      incomplete.scenarios.B10.checks.approvedOriginsCovered = null;
      incomplete.scenarios.B10.checks.cookiePolicyMatched = null;
      incomplete.scenarios.B10.checks.expectedLogoutScopesCleared = null;
      assert.equal(validateDeployedEvidence(incomplete, expected).claimStatus, 'FAIL');
    }, source);
  }
});
