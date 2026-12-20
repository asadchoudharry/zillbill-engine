import { createHash } from 'node:crypto';
import { lstatSync, realpathSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { validateDeployedEvidence } from './validate-deployed-evidence.mjs';

import { readBoundedRegularFile, readEvidenceRecordSnapshot } from './read-local-evidence.mjs';
const MAX_ARTIFACT_BYTES = 16 * 1024 * 1024;

function integrityError(label) {
  // Only fixed labels are emitted. Never print paths, file contents or digests.
  throw new Error('Artifact integrity failed: ' + label);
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
  let bytes;
  try {
    bytes = readBoundedRegularFile(join(root, name), MAX_ARTIFACT_BYTES);
  } catch {
    integrityError(label);
  }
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
    let snapshot;
    try {
      snapshot = readEvidenceRecordSnapshot(process.argv[2]);
    } catch {
      integrityError('record');
    }
    const result = verifyDeployedEvidenceArtifacts(snapshot.record, process.argv[3], process.argv[4], { requireFull });
    process.stdout.write(JSON.stringify({ ...result, recordSha256: snapshot.recordSha256 }, null, 2) + '\n');
    process.exitCode = result.reviewHandoffReady ? 0 : result.claimStatus === 'FAIL' ? 1 : 2;
  } catch (error) {
    const message = /^Invalid evidence field: [A-Za-z0-9.]+$/.test(error.message) ||
      /^Artifact integrity failed: [A-Za-z0-9.]+$/.test(error.message) ||
      error.message.startsWith('Usage: ') ? error.message : 'Evidence integrity verification rejected';
    process.stderr.write(message + '\n');
    process.exitCode = 1;
  }
}
