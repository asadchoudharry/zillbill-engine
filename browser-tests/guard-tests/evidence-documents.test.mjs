import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { validateDeployedEvidence } from '../validate-deployed-evidence.mjs';

const docs = new URL('../../docs/testing/', import.meta.url);
const text = name => readFileSync(new URL(name, docs), 'utf8');
const manifest = name => JSON.parse(text(name));
const ids = Array.from({ length: 12 }, (_, index) =>
  'B' + String(index + 1).padStart(2, '0'));
const fixtureCandidate = 'a'.repeat(40);

function scenarioRows(markdown) {
  return markdown.split('\n')
    .filter(line => /^\|\s*B\d{2}\s*\|/.test(line))
    .map(line => line.split('|').slice(1, -1).map(cell => cell.trim()));
}

test('full manifest, runbook and independent checklist agree on the twelve scenario IDs', () => {
  const record = manifest('SESSION_BROWSER_EVIDENCE_TEMPLATE.json');
  const runbook = scenarioRows(text('SESSION_BROWSER_EXECUTION_RUNBOOK.md'));
  const review = scenarioRows(text('SESSION_BROWSER_MUSE_REVIEW_CHECKLIST.md'));
  assert.equal(record.schemaVersion, 2);
  assert.deepEqual(Object.keys(record.scenarios), ids);
  assert.deepEqual(runbook.map(row => row[0]), ids);
  assert.deepEqual(review.map(row => row[0]), ids);
  assert.ok(runbook.every(row => row.length === 3 && row[1] && row[2]));
  assert.ok(review.every(row => row.length === 3 && row[1] === 'NOT RUN' && row[2] === '—'));
});

test('committed blank evidence documents cannot establish acceptance or readiness', () => {
  const record = manifest('SESSION_BROWSER_EVIDENCE_TEMPLATE.json');
  const result = validateDeployedEvidence(record, fixtureCandidate, { requireFull: true });
  assert.deepEqual(result.recordedClaims, Object.fromEntries(ids.map(id => [id, 'NOT RUN'])));
  assert.equal(result.fullScopeClaimsReady, false);
  assert.equal(result.reviewHandoffReady, false);
  assert.equal(result.independentAcceptance, 'NOT RUN');
  assert.equal(result.releaseReadiness, 'NOT READY');
  const review = text('SESSION_BROWSER_MUSE_REVIEW_CHECKLIST.md');
  assert.match(review, /^- Independent B01–B12 acceptance: \*\*NOT RUN\*\*$/m);
  assert.match(review, /^- Release readiness: \*\*NOT READY\*\*$/m);
});

test('legacy blank subset remains explicitly incomplete and is not full-scope evidence', () => {
  const record = manifest('B10_B12_EVIDENCE_TEMPLATE.json');
  assert.equal(record.schemaVersion, 1);
  assert.deepEqual(Object.keys(record.scenarios), ids.slice(9));
  const result = validateDeployedEvidence(record, fixtureCandidate);
  assert.equal(result.claimStatus, 'NOT RUN');
  assert.equal(result.fullScopeClaimsReady, false);
  assert.equal(result.releaseReadiness, 'NOT READY');
  assert.throws(() => validateDeployedEvidence(record, fixtureCandidate, { requireFull: true }),
    /requiredFullScope/);
});
