import { createHash } from 'node:crypto';
import { closeSync, constants, fstatSync, lstatSync, openSync, readSync, realpathSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { validateDeployedEvidence } from './validate-deployed-evidence.mjs';

const MAX_RECORD_BYTES = 65536;
const MAX_ARTIFACT_BYTES = 16 * 1024 * 1024;

function integrityError(label) {
  // Only fixed labels are emitted. Never print paths, file contents or digests.
  throw new Error('Artifact integrity failed: ' + label);
}

// The operator chooses a private, stable local directory. Refuse links and
// nonregular files; read no more than the fixed byte limit, even if a file grows.
function readBoundedRegularFile(path, limit, label) {
  let fd;
  try {
    if (typeof constants.O_NOFOLLOW !== 'number' || typeof constants.O_NONBLOCK !== 'number') integrityError(label);
    const entry = lstatSync(path);
    if (!entry.isFile() || entry.nlink !== 1 || entry.size < 1 || entry.size > limit) integrityError(label);
    fd = openSync(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    const before = fstatSync(fd);
    if (!before.isFile() || before.nlink !== 1 || before.dev !== entry.dev ||
        before.ino !== entry.ino || before.size !== entry.size) integrityError(label);
    const chunks = [];
    const buffer = Buffer.alloc(65536);
    let count = 0;
    for (;;) {
      const read = readSync(fd, buffer, 0, buffer.length, null);
      if (read === 0) break;
      count += read;
      if (count > limit) integrityError(label);
      chunks.push(Buffer.from(buffer.subarray(0, read)));
    }
    const after = fstatSync(fd);
    if (count !== before.size || after.size !== before.size || after.nlink !== 1 ||
        after.mtimeMs !== before.mtimeMs || after.ctimeMs !== before.ctimeMs) integrityError(label);
    return Buffer.concat(chunks, count);
  } catch {
    integrityError(label);
  } finally {
    if (fd !== undefined) closeSync(fd);
  }
}

function canonicalDirectory(path) {
  try {
    if (typeof path !== 'string' || !path || !lstatSync(path).isDirectory()) integrityError('artifactDirectory');
    return realpathSync(path);
  } catch {
    integrityError('artifactDirectory');
  }
}

function verifyFile(root, name, digest, label) {
  const bytes = readBoundedRegularFile(join(root, name), MAX_ARTIFACT_BYTES, label);
  if (createHash('sha256').update(bytes).digest('hex') !== digest) integrityError(label);
}

// No network, deployment, browser, credentials or recursive file discovery.
// The schema defines the only allowed file names; the record supplies no paths.
// Integrity means byte-for-byte match, not authenticity, redaction or acceptance.
export function verifyDeployedEvidenceArtifacts(record, expectedSha, artifactDirectory, options = {}) {
  const structural = validateDeployedEvidence(record, expectedSha, options);
  // IDs are from the validator's exact versioned scenario allowlist, not arbitrary file paths.
  const scenarioIds = Object.keys(structural.recordedClaims);
  const artifactChecks = Object.fromEntries(scenarioIds.map(id => [id, 'NOT RUN']));
  const executed = scenarioIds.filter(id => structural.recordedClaims[id] !== 'NOT RUN');
  let approvalIntegrity = 'NOT RUN';
  let artifactIntegrity = 'NOT RUN';
  if (executed.length) {
    const root = canonicalDirectory(artifactDirectory);
    const approvalDigest = record.deployment.ownerApprovalDigest;
    if (executed.some(id => record.scenarios[id].evidence.some(item => item.sha256 === approvalDigest))) {
      integrityError('ownerApproval');
    }
    verifyFile(root, 'owner-approval.redacted', approvalDigest, 'ownerApproval');
    approvalIntegrity = 'PASS';
    for (const id of executed) {
      for (const item of record.scenarios[id].evidence) {
        // Both id and kind were validated against fixed enumerations above.
        verifyFile(root, id + '-' + item.kind + '.redacted', item.sha256, id + '.' + item.kind);
      }
      artifactChecks[id] = 'PASS';
    }
    artifactIntegrity = 'PASS';
  }
  return {
    candidateSha: structural.candidateSha,
    packageValidation: structural.packageValidation,
    reviewScope: structural.reviewScope,
    fullReviewHandoffReady: structural.fullScopeClaimsReady && artifactIntegrity === 'PASS',
    recordedClaims: structural.recordedClaims,
    claimStatus: structural.claimStatus,
    ownerApprovalIntegrity: approvalIntegrity,
    declaredArtifactIntegrity: artifactIntegrity,
    scenarioArtifactIntegrity: artifactChecks,
    reviewHandoffReady: structural.reviewHandoffReady && artifactIntegrity === 'PASS',
    independentAcceptance: 'NOT RUN',
    releaseReadiness: 'NOT READY',
    note: 'Only declared local file bytes were checked. Muse must independently establish authenticity, redaction, deployment identity, isolation and full B01-B12 acceptance.'
  };
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  try {
    const requireFull = process.argv.length === 6 && process.argv[5] === '--require-full';
    if (process.argv.length !== 5 && !requireFull) throw new Error('Usage: node verify-deployed-evidence-artifacts.mjs <local-json-file> <expected-commit-sha> <local-artifact-directory> [--require-full]');
    let record;
    try {
      record = JSON.parse(readBoundedRegularFile(process.argv[2], MAX_RECORD_BYTES, 'record').toString('utf8'));
    } catch {
      integrityError('record');
    }
    const result = verifyDeployedEvidenceArtifacts(record, process.argv[3], process.argv[4], { requireFull });
    process.stdout.write(JSON.stringify(result, null, 2) + '\n');
    process.exitCode = result.reviewHandoffReady ? 0 : result.claimStatus === 'FAIL' ? 1 : 2;
  } catch (error) {
    const message = /^Invalid evidence field: [A-Za-z0-9.]+$/.test(error.message) ||
      /^Artifact integrity failed: [A-Za-z0-9.]+$/.test(error.message) ||
      error.message.startsWith('Usage: ') ? error.message : 'Evidence integrity verification rejected';
    process.stderr.write(message + '\n');
    process.exitCode = 1;
  }
}
