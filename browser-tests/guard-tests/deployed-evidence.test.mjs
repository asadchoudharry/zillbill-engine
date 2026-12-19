import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync, mkdtempSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { createHash } from 'node:crypto';
import { spawnSync } from 'node:child_process';
import { validateDeployedEvidence } from '../validate-deployed-evidence.mjs';

const expected = 'a'.repeat(40);
const digest = value => createHash('sha256').update(value).digest('hex');
const template = JSON.parse(readFileSync(new URL('../../docs/testing/B10_B12_EVIDENCE_TEMPLATE.json', import.meta.url), 'utf8'));
const blank = () => structuredClone(template);

// Deliberately synthetic labels and digests. Never evidence of a deployment.
function complete() {
  const record = blank();
  record.candidateSha = expected;
  Object.assign(record.deployment, {
    deployedSha: expected, buildDigest: 'sha256:' + digest('fixture-build'),
    schemaVersion: 'fixture-schema-1', environmentLabel: 'disposable-fixture',
    browserVersion: '100.0.0', playwrightVersion: '1.0.0',
    originLabels: ['origin-01', 'origin-02'], ownerApprovalDigest: digest('fixture-approval'),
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
    scenario.evidence = ['browser', 'backend', 'cleanup'].map(kind => ({ kind, sha256: digest(id + kind) }));
  }
  record.scenarios.B10.originResults = record.deployment.originLabels.map(label => ({
    label, cookiePolicyMatched: true, logoutScopesCleared: true
  }));
  return record;
}

test('blank template remains NOT RUN and cannot be ready', () => {
  const result = validateDeployedEvidence(blank(), expected);
  assert.equal(result.packageValidation, 'PASS');
  assert.deepEqual(result.recordedClaims, { B10: 'NOT RUN', B11: 'NOT RUN', B12: 'NOT RUN' });
  assert.equal(result.claimStatus, 'NOT RUN');
  assert.equal(result.reviewHandoffReady, false);
  assert.equal(result.releaseReadiness, 'NOT READY');
});

test('complete synthetic claim package is only review-ready, not acceptance', () => {
  const result = validateDeployedEvidence(complete(), expected);
  assert.equal(result.claimStatus, 'PASS');
  assert.equal(result.reviewHandoffReady, true);
  assert.equal(result.independentAcceptance, 'NOT RUN');
  assert.equal(result.releaseReadiness, 'NOT READY');
});

test('rejects short or mismatched candidate and deployed SHA', () => {
  assert.throws(() => validateDeployedEvidence(complete(), 'aaa'), /expectedSha/);
  for (const field of ['candidateSha', 'deployedSha']) {
    const r = complete();
    if (field === 'candidateSha') r.candidateSha = 'b'.repeat(40);
    else r.deployment.deployedSha = 'b'.repeat(40);
    assert.throws(() => validateDeployedEvidence(r, expected), new RegExp(field));
  }
});

test('every execution prerequisite must be confirmed', () => {
  for (const key of Object.keys(complete().deployment)) {
    if (typeof complete().deployment[key] !== 'boolean') continue;
    const r = complete(); r.deployment[key] = false;
    assert.throws(() => validateDeployedEvidence(r, expected), /executionPrerequisites/);
  }
  for (const key of ['buildDigest', 'schemaVersion', 'environmentLabel', 'browserVersion',
    'playwrightVersion', 'ownerApprovalDigest', 'cookiePolicy']) {
    const r = complete(); r.deployment[key] = null;
    assert.throws(() => validateDeployedEvidence(r, expected), /executionPrerequisites/);
  }
});

test('rejects actual URLs, duplicate origin aliases and unsupported policy', () => {
  for (const labels of [['https://fixture.invalid', 'origin-02'],
    ['origin-01', 'origin-01'], ['origin-01', 'zillbill.com']]) {
    const r = complete(); r.deployment.originLabels = labels;
    assert.throws(() => validateDeployedEvidence(r, expected), /originLabels/);
  }
  const r = complete(); r.deployment.cookiePolicy.secure = false;
  assert.throws(() => validateDeployedEvidence(r, expected), /cookiePolicy/);
});

test('B10 PASS must cover every distinct approved origin', () => {
  for (const mutate of [
    r => r.scenarios.B10.originResults.pop(),
    r => { r.scenarios.B10.originResults[1].label = 'origin-01'; },
    r => { r.scenarios.B10.originResults[0].logoutScopesCleared = false; }
  ]) {
    const r = complete(); mutate(r);
    assert.throws(() => validateDeployedEvidence(r, expected), /originResults/);
  }
});

test('PASS requires every check, cleanup and each evidence category', () => {
  for (const id of ['B10', 'B11', 'B12']) {
    for (const mutate of [
      s => { s.checks[Object.keys(s.checks)[0]] = false; },
      s => { s.cleanupComplete = false; },
      s => s.evidence.pop()
    ]) {
      const r = complete(); mutate(r.scenarios[id]);
      assert.throws(() => validateDeployedEvidence(r, expected), /passRequirements/);
    }
  }
});

test('rejects reused evidence digests across scenarios', () => {
  const r = complete(); r.scenarios.B12.evidence[0].sha256 = r.scenarios.B10.evidence[0].sha256;
  assert.throws(() => validateDeployedEvidence(r, expected), /evidence/);
});

test('real FAIL claims require an observed failed check or failed cleanup and evidence', () => {
  const r = complete(); r.scenarios.B11.status = 'FAIL';
  assert.throws(() => validateDeployedEvidence(r, expected), /failRequirements/);
  r.scenarios.B11.checks.expiredSessionRejected = false;
  const result = validateDeployedEvidence(r, expected);
  assert.equal(result.claimStatus, 'FAIL');
  assert.equal(result.reviewHandoffReady, false);
  r.scenarios.B11.evidence = [];
  assert.throws(() => validateDeployedEvidence(r, expected), /failRequirements/);
});

test('mixed executed and NOT RUN remains incomplete', () => {
  const r = complete(); r.scenarios.B12 = blank().scenarios.B12;
  const result = validateDeployedEvidence(r, expected);
  assert.equal(result.claimStatus, 'NOT RUN');
  assert.equal(result.reviewHandoffReady, false);
});

test('NOT RUN cannot carry execution fragments', () => {
  const r = blank(); r.scenarios.B10.checks.cookiePolicyMatched = true;
  assert.throws(() => validateDeployedEvidence(r, expected), /notRun/);
});

test('rejects malformed or reversed UTC timestamps', () => {
  for (const value of ['2026-02-30T00:00:00.000Z', '2026-01-01', '2026-01-01T00:02:00.000Z']) {
    const r = complete(); r.scenarios.B10.startedAt = value;
    assert.throws(() => validateDeployedEvidence(r, expected), /startedAt|timeOrder/);
  }
});

test('rejects missing or additional scenarios and secret-like fields without echo', () => {
  const r = complete(); delete r.scenarios.B12;
  assert.throws(() => validateDeployedEvidence(r, expected), /scenarios/);
  const s = complete(); s.scenarios.B10['sensitive-extra-field'] = 'DO-NOT-ECHO';
  assert.throws(() => validateDeployedEvidence(s, expected), error =>
    /scenarios.B10/.test(error.message) && !error.message.includes('DO-NOT-ECHO') &&
    !error.message.includes('sensitive-extra-field'));
});

test('CLI exit codes separate incomplete, invalid and structurally review-ready claims', () => {
  const cwd = mkdtempSync(join(tmpdir(), 'zillbill-evidence-'));
  try {
    const script = fileURLToPath(new URL('../validate-deployed-evidence.mjs', import.meta.url));
    const fn = join(cwd, 'fixture.json');
    for (const [record, code] of [[blank(), 2], [complete(), 0]]) {
      writeFileSync(fn, JSON.stringify(record));
      const result = spawnSync(process.execPath, [script, fn, expected], { encoding: 'utf8' });
      assert.equal(result.status, code, result.stderr);
      assert.equal(JSON.parse(result.stdout).independentAcceptance, 'NOT RUN');
    }
    writeFileSync(fn, '{"secret":"DO-NOT-ECHO"}');
    const invalid = spawnSync(process.execPath, [script, fn, expected], { encoding: 'utf8' });
    assert.equal(invalid.status, 1);
    assert.doesNotMatch(invalid.stderr, /DO-NOT-ECHO|secret/);
  } finally { rmSync(cwd, { recursive: true, force: true }); }
});
