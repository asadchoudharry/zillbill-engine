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

test('acceptance plan, full manifest, runbook and independent checklist agree on twelve scenario IDs', () => {
  const plan = text('SESSION_BROWSER_ACCEPTANCE.md').split('## Browser acceptance scenarios\n')[1]?.split('\n## ')[0];
  assert.ok(plan, 'numbered browser acceptance scenario section is required');
  const planIds = [...plan.matchAll(/^(\d+)\. \*\*/gm)]
    .map(match => 'B' + match[1].padStart(2, '0'));
  assert.deepEqual(planIds, ids);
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

test('blank independent review explicitly records document consistency and leaves every review gate NOT RUN', () => {
  const review = text('SESSION_BROWSER_MUSE_REVIEW_CHECKLIST.md');
  assert.match(review, /^- Exact-candidate offline document consistency evidence: ____________________$/m);
  const section = review.split('## B. Independent evidence review\n')[1]?.split('\n## ')[0];
  assert.ok(section, 'independent evidence review section is required');
  const rows = section.split('\n')
    .filter(line => line.trimStart().startsWith('|'))
    .map(line => line.trim().split('|').slice(1, -1).map(cell => cell.trim()));
  const requiredGates = [
    'Candidate/build identity independently confirmed',
    'Owner approval, environment isolation and synthetic-only scope independently confirmed',
    'Exact-candidate Go and browser CI reviewed',
    'Exact-candidate offline document consistency reviewed',
    'Full-scope structural validation',
    'Full-scope artifact byte integrity',
    'Redaction and evidence authenticity independently reviewed',
    'Cleanup evidence independently reviewed',
  ];
  assert.deepEqual(rows.slice(0, 2), [['Review gate', 'Result'], ['---', '---']]);
  assert.deepEqual(rows.slice(2), requiredGates.map(gate => [gate, 'NOT RUN']));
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

test('evidence traceability covers every manifest check without inventing a new result state', () => {
  const record = manifest('SESSION_BROWSER_EVIDENCE_TEMPLATE.json');
  const reference = text('SESSION_BROWSER_EVIDENCE_TRACEABILITY.md');
  const rows = scenarioRows(reference);
  assert.deepEqual(rows.map(row => row[0]), ids);
  for (const [id, area, outcome, checks, evidenceKinds, ...extra] of rows) {
    assert.equal(extra.length, 0);
    assert.ok(area && outcome);
    const names = checks.split(', ').map(name => name.replace(/^`|`$/g, ''));
    assert.deepEqual(names, Object.keys(record.scenarios[id].checks));
    assert.equal(evidenceKinds, 'browser, backend, cleanup');
  }
  assert.match(reference, /Independent deployed acceptance: \*\*NOT RUN\*\*/);
  assert.match(reference, /Release readiness: \*\*NOT READY\*\*/);
  assert.match(text('SESSION_BROWSER_MUSE_REVIEW_CHECKLIST.md'), /\]\(SESSION_BROWSER_EVIDENCE_TRACEABILITY\.md\)/);
});

test('traceability inventories all deployment metadata fields exactly once', () => {
  const record = manifest('SESSION_BROWSER_EVIDENCE_TEMPLATE.json');
  const reference = text('SESSION_BROWSER_EVIDENCE_TRACEABILITY.md');
  const section = reference.split('## Deployment evidence metadata coverage\n')[1]?.split('\n## ')[0];
  assert.ok(section, 'deployment metadata coverage is required');
  const rows = section.split('\n').filter(line => line.trimStart().startsWith('|'))
    .map(line => line.trim().split('|').slice(1, -1).map(cell => cell.trim()));
  assert.deepEqual(rows.slice(0, 2), [['Manifest deployment keys', 'Reviewer evidence handling'], ['---', '---']]);
  const listed = rows.slice(2).flatMap(row => {
    assert.equal(row.length, 2);
    assert.ok(row[1]);
    return row[0].split(', ').map(name => {
      assert.match(name, /^`[A-Za-z][A-Za-z0-9]*`$/);
      return name.slice(1, -1);
    });
  });
  assert.deepEqual(listed.sort(), Object.keys(record.deployment).sort());
});

test('traceability inventories root, shared scenario and nested evidence object members', () => {
  const record = manifest('SESSION_BROWSER_EVIDENCE_TEMPLATE.json');
  const reference = text('SESSION_BROWSER_EVIDENCE_TRACEABILITY.md');
  const section = reference.split('## Nested evidence schema coverage\n')[1]?.split('\n## ')[0];
  assert.ok(section);
  const rows = section.split('\n').filter(line => line.trimStart().startsWith('|'))
    .map(line => line.trim().split('|').slice(1, -1).map(cell => cell.trim()));
  assert.deepEqual(rows.slice(0, 2), [['Manifest object', 'Exact member names', 'Review purpose'], ['---', '---', '---']]);
  const expected = [
    ['record', Object.keys(record)],
    ['scenarios.<ID>', Object.keys(record.scenarios.B01)],
    ['deployment.cookiePolicy', ['scope', 'rootPath', 'secure', 'httpOnly', 'sameSite']],
    ['scenarios.<ID>.evidence[]', ['kind', 'sha256']],
    ['scenarios.B10.originResults[]', ['label', 'cookiePolicyMatched', 'logoutScopesCleared']],
  ];
  const actual = rows.slice(2).map(row => {
    assert.equal(row.length, 3);
    assert.ok(row[2]);
    return [row[0].replace(/^`|`$/g, ''), row[1].split(', ').map(name => {
      assert.match(name, /^`[A-Za-z][A-Za-z0-9]*`$/);
      return name.slice(1, -1);
    })];
  });
  assert.deepEqual(actual, expected);
  for (const id of ids) {
    assert.deepEqual(Object.keys(record.scenarios[id]),
      [...expected[1][1], ...(id === 'B10' ? ['originResults'] : [])]);
  }
});

test('committed full and legacy blank manifests contain no deployment attestations or candidate identity', () => {
  for (const name of ['SESSION_BROWSER_EVIDENCE_TEMPLATE.json', 'B10_B12_EVIDENCE_TEMPLATE.json']) {
    const record = manifest(name);
    assert.ok(record.candidateSha === null, name + ': candidate identity must remain blank');
    for (const [key, value] of Object.entries(record.deployment)) {
      const blank = key === 'originLabels'
        ? Array.isArray(value) && value.length === 0
        : value === null || value === false;
      assert.ok(blank, name + ': deployment.' + key + ' must remain blank or unconfirmed');
    }
  }
});

test('committed independent review record keeps candidate and disposition metadata blank', () => {
  const review = text('SESSION_BROWSER_MUSE_REVIEW_CHECKLIST.md');
  const expectedSections = [
    ['A. Candidate and source gate', [
      'Repository / branch',
      'Independently selected full candidate commit SHA',
      'Immutable build digest and schema identity',
      'Exact-candidate Go workflow run ID and final conclusion',
      'Exact-candidate browser workflow run ID and final conclusion',
      'Exact-candidate offline document consistency evidence',
      'Reviewed manifest SHA-256 (must match both offline CLI `recordSha256` results)',
      "Reviewer's private approval-record reference",
    ].map(label => '- ' + label + ': ____________________')],
    ['D. Final disposition', [
      '- Independent B01–B12 acceptance: **NOT RUN**',
      '- Release readiness: **NOT READY**',
      '- Reviewer and UTC review date: ____________________',
      '- Remaining blockers / remediation reference: ____________________',
    ]],
  ];
  for (const [heading, expected] of expectedSections) {
    const section = review.split('## ' + heading + '\n')[1]?.split('\n## ')[0];
    assert.ok(section, 'required blank review section missing: ' + heading);
    const rows = section.split('\n').filter(line => line.trimStart().startsWith('- ')).map(line => line.trim());
    assert.ok(rows.length === expected.length, 'blank review field count mismatch: ' + heading);
    // Do not print populated private metadata in assertion output.
    assert.ok(rows.every((row, index) => row === expected[index]), 'review fields must remain blank: ' + heading);
  }
});
