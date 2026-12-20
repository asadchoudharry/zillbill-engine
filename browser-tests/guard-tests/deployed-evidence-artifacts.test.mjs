import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { linkSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, truncateSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawnSync } from 'node:child_process';
import { verifyDeployedEvidenceArtifacts } from '../verify-deployed-evidence-artifacts.mjs';

const expected = 'a'.repeat(40);
const digest = value => createHash('sha256').update(value).digest('hex');
const template = JSON.parse(readFileSync(new URL('../../docs/testing/B10_B12_EVIDENCE_TEMPLATE.json', import.meta.url), 'utf8'));
const blank = () => structuredClone(template);

// Synthetic local files only. These checks cannot prove a deployed run.
function withFixture(fn) {
  const directory = mkdtempSync(join(tmpdir(), 'zillbill-artifacts-'));
  try {
    const record = blank();
    const approval = 'synthetic approval fixture';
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
        const bytes = 'synthetic fixture ' + id + ' ' + kind;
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

test('blank template does not read artifact directory or claim integrity', () => {
  const result = verifyDeployedEvidenceArtifacts(blank(), expected, undefined);
  assert.equal(result.declaredArtifactIntegrity, 'NOT RUN');
  assert.equal(result.ownerApprovalIntegrity, 'NOT RUN');
  assert.equal(result.reviewHandoffReady, false);
  assert.equal(result.independentAcceptance, 'NOT RUN');
});

test('matching synthetic artifacts are review-ready, not deployed acceptance', () => withFixture((record, dir) => {
  const result = verifyDeployedEvidenceArtifacts(record, expected, dir);
  assert.equal(result.ownerApprovalIntegrity, 'PASS');
  assert.equal(result.declaredArtifactIntegrity, 'PASS');
  assert.deepEqual(result.scenarioArtifactIntegrity, { B10: 'PASS', B11: 'PASS', B12: 'PASS' });
  assert.equal(result.reviewHandoffReady, true);
  assert.equal(result.independentAcceptance, 'NOT RUN');
  assert.equal(result.releaseReadiness, 'NOT READY');
}));

test('wrong candidate rejected before checking directory', () => withFixture((record) => {
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, 'b'.repeat(40), undefined), /candidateSha/);
}));

test('missing or changed owner approval bytes rejected', () => withFixture((record, dir) => {
  const path = join(dir, 'owner-approval.redacted');
  writeFileSync(path, 'changed synthetic approval');
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir), /ownerApproval/);
  rmSync(path);
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir), /ownerApproval/);
}));

test('missing or changed scenario artifact bytes rejected', () => withFixture((record, dir) => {
  const path = join(dir, 'B11-backend.redacted');
  writeFileSync(path, 'changed synthetic evidence');
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir), /B11.backend/);
  rmSync(path);
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir), /B11.backend/);
}));

test('refuses symbolic links, hard links and directories in artifact slots', () => withFixture((record, dir) => {
  const file = join(dir, 'B12-cleanup.redacted');
  const source = join(dir, 'fixture-source');
  writeFileSync(source, readFileSync(file));
  rmSync(file);
  symlinkSync(source, file);
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir), /B12.cleanup/);
  rmSync(file);
  linkSync(source, file);
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir), /B12.cleanup/);
  rmSync(file);
  mkdirSync(file);
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir), /B12.cleanup/);
}));

test('refuses symlink as artifact directory', () => withFixture((record, dir) => {
  const alias = join(dir, 'alias');
  symlinkSync(dir, alias, 'dir');
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, alias), /artifactDirectory/);
}));

test('refuses empty and oversized artifacts', () => withFixture((record, dir) => {
  const file = join(dir, 'B10-browser.redacted');
  writeFileSync(file, '');
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir), /B10.browser/);
  truncateSync(file, 16 * 1024 * 1024 + 1);
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir), /B10.browser/);
}));

test('owner approval bytes cannot be reused as scenario evidence', () => withFixture((record, dir) => {
  record.scenarios.B10.evidence[0].sha256 = record.deployment.ownerApprovalDigest;
  writeFileSync(join(dir, 'B10-browser.redacted'), readFileSync(join(dir, 'owner-approval.redacted')));
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir), /ownerApproval/);
}));

test('partial and failed claims remain non-ready even when declared bytes match', () => withFixture((record, dir) => {
  record.scenarios.B12 = blank().scenarios.B12;
  // A NOT RUN scenario must not require any artifact files.
  for (const kind of ['browser', 'backend', 'cleanup']) rmSync(join(dir, 'B12-' + kind + '.redacted'));
  const partial = verifyDeployedEvidenceArtifacts(record, expected, dir);
  assert.equal(partial.scenarioArtifactIntegrity.B12, 'NOT RUN');
  assert.equal(partial.declaredArtifactIntegrity, 'PASS');
  assert.equal(partial.claimStatus, 'NOT RUN');
  assert.equal(partial.reviewHandoffReady, false);
  record.scenarios.B11.status = 'FAIL';
  record.scenarios.B11.checks.expiredSessionRejected = false;
  const failed = verifyDeployedEvidenceArtifacts(record, expected, dir);
  assert.equal(failed.claimStatus, 'FAIL');
  assert.equal(failed.reviewHandoffReady, false);
  assert.equal(failed.independentAcceptance, 'NOT RUN');
}));

test('record cannot supply an arbitrary artifact path', () => withFixture((record, dir) => {
  record.scenarios.B10.evidence[0].path = 'DO-NOT-ECHO';
  assert.throws(() => verifyDeployedEvidenceArtifacts(record, expected, dir), error =>
    /Invalid evidence field/.test(error.message) && !error.message.includes('DO-NOT-ECHO'));
}));

test('CLI separates valid claims, incomplete records and integrity failures without exposing bytes or paths', () => withFixture((record, dir) => {
  const script = fileURLToPath(new URL('../verify-deployed-evidence-artifacts.mjs', import.meta.url));
  const path = join(dir, 'record.json');
  function run(value, status) {
    writeFileSync(path, JSON.stringify(value));
    const result = spawnSync(process.execPath, [script, path, expected, dir], { encoding: 'utf8' });
    assert.equal(result.status, status, result.stderr);
    assert.doesNotMatch(result.stdout + result.stderr, /synthetic fixture|DO-NOT-ECHO/);
    assert.ok(!(result.stdout + result.stderr).includes(dir));
    return result;
  }
  assert.equal(JSON.parse(run(record, 0).stdout).independentAcceptance, 'NOT RUN');
  assert.equal(JSON.parse(run(blank(), 2).stdout).declaredArtifactIntegrity, 'NOT RUN');
  writeFileSync(join(dir, 'B10-browser.redacted'), 'DO-NOT-ECHO');
  assert.match(run(record, 1).stderr, /B10.browser/);
}));
