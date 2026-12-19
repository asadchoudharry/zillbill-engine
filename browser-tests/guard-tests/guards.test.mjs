import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';

function run(script, env, cwd) {
  return spawnSync(process.execPath, [script], { cwd, env: { ...process.env, ...env }, encoding: 'utf8' });
}
const validator = new URL('../validate-env.mjs', import.meta.url).pathname;
const assertion = new URL('../assert-results.mjs', import.meta.url).pathname;

test('enabled rejects missing base URL', () => {
  const r = run(validator, { ZILLBILL_E2E_ENABLED: 'true', ZILLBILL_E2E_DISPOSABLE_ACCOUNT: 'true', ZILLBILL_E2E_BASE_URL: '', ZILLBILL_E2E_EMAIL: 'synthetic@example.invalid', ZILLBILL_E2E_PASSWORD: 'synthetic-placeholder' }, process.cwd());
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /ZILLBILL_E2E_BASE_URL/);
});
test('enabled rejects missing credentials without echoing values', () => {
  const r = run(validator, { ZILLBILL_E2E_ENABLED: 'true', ZILLBILL_E2E_DISPOSABLE_ACCOUNT: 'true', ZILLBILL_E2E_BASE_URL: 'https://e2e-fixture.zillbill.com', ZILLBILL_E2E_EMAIL: '', ZILLBILL_E2E_PASSWORD: '' }, process.cwd());
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /ZILLBILL_E2E_EMAIL/);
  assert.doesNotMatch(r.stderr, /synthetic-placeholder/);
});
test('enabled rejects invalid URL schemes and hostnames', () => {
  for (const url of ['http://e2e-fixture.zillbill.com', 'https://app.zillbill.com', 'https://zillbill.com', 'https://e2e-fixture.example.invalid', 'https://e2e-fixture.nested.zillbill.com', 'https://e2e-fixture.zillbill.com:8443', 'https://e2e-fixture.zillbill.com/unexpected', 'https://e2e-fixture.zillbill.com/?unexpected=true']) {
    const r = run(validator, { ZILLBILL_E2E_ENABLED: 'true', ZILLBILL_E2E_DISPOSABLE_ACCOUNT: 'true', ZILLBILL_E2E_BASE_URL: url, ZILLBILL_E2E_EMAIL: 'synthetic@example.invalid', ZILLBILL_E2E_PASSWORD: 'synthetic-placeholder' }, process.cwd());
    assert.notEqual(r.status, 0, 'expected reject: ' + url);
  }
});
test('disabled mode requires no secrets', () => {
  const r = run(validator, { ZILLBILL_E2E_ENABLED: 'false' }, process.cwd());
  assert.equal(r.status, 0, r.stderr);
});
test('enabled requires explicit disposable-account confirmation', () => {
  const r = run(validator, { ZILLBILL_E2E_ENABLED: 'true', ZILLBILL_E2E_DISPOSABLE_ACCOUNT: '',
    ZILLBILL_E2E_BASE_URL: 'https://e2e-fixture.zillbill.com',
    ZILLBILL_E2E_EMAIL: 'synthetic@example.invalid', ZILLBILL_E2E_PASSWORD: 'synthetic-placeholder' }, process.cwd());
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /ZILLBILL_E2E_DISPOSABLE_ACCOUNT/);
});
const expectedTitles = [
  'Chromium sends both host-only and parent-domain same-name cookies',
  'B10 fixture isolates host-only cookies and shares parent-domain scope',
  'B11 fixture expires a short-lived cookie without touching a fresh context',
  'B12 fixture concurrent browser cookie clearing preserves an independent context',
  'logout sends duplicate cookies and clears host-only plus parent-domain entries',
  'revoking the current managed session clears both cookie scopes',
  'B06 individual revocation invalidates only the selected browser session',
  'B07 bulk revocation preserves the current browser and invalidates both other sessions'
];
function withReport(statuses, fn, titles = expectedTitles) {
  const cwd = mkdtempSync(join(tmpdir(), 'zillbill-guard-'));
  try {
    mkdirSync(join(cwd, 'test-results'));
    writeFileSync(join(cwd, 'test-results', 'results.json'), JSON.stringify({ suites: [{ specs: statuses.map((status, i) => ({ title: titles[i] ?? 'unexpected ' + i, tests: [{ results: [{ status }] }] })) }] }));
    fn(cwd);
  } finally { rmSync(cwd, { recursive: true, force: true }); }
}
test('enabled accepts 8 PASS and zero skips', () => withReport(Array(8).fill('passed'), cwd => {
  const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd);
  assert.equal(r.status, 0, r.stderr);
}));
test('enabled rejects unexpected skip', () => withReport([...Array(7).fill('passed'), 'skipped'], cwd => {
  const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd);
  assert.notEqual(r.status, 0);
}));
test('enabled rejects missing and extra test counts', () => {
  for (const statuses of [Array(7).fill('passed'), Array(9).fill('passed')]) withReport(statuses, cwd => {
    const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd);
    assert.notEqual(r.status, 0);
  });
});
test('disabled accepts 4 fixture PASS and 4 intentional skips', () => withReport([...Array(4).fill('passed'), ...Array(4).fill('skipped')], cwd => {
  const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'false' }, cwd);
  assert.equal(r.status, 0, r.stderr);
}));

test('enabled rejects duplicate or substituted scenario titles', () => {
  for (const titles of [
    [...expectedTitles.slice(0, 7), expectedTitles[6]],
    [...expectedTitles.slice(0, 7), 'unrelated passing test']
  ]) withReport(Array(8).fill('passed'), cwd => {
    const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd);
    assert.notEqual(r.status, 0);
  }, titles);
});
test('disabled rejects a mechanics skip substituted for an application pass', () =>
  withReport(['skipped','passed','passed','passed','passed','skipped','skipped','skipped'], cwd => {
    const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'false' }, cwd);
    assert.notEqual(r.status, 0);
  }));

test('disabled rejects failed or skipped B10/B11/B12 fixtures', () => {
  for (const index of [1, 2, 3]) {
    for (const status of ['failed', 'skipped']) {
      const statuses = [...Array(4).fill('passed'), ...Array(4).fill('skipped')];
      statuses[index] = status;
      withReport(statuses, cwd => {
        const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'false' }, cwd);
        assert.notEqual(r.status, 0);
      });
    }
  }
});

test('B10 opt-in cannot be mistaken for deployed acceptance', () => {
  const env = { ZILLBILL_E2E_ENABLED: 'false', ZILLBILL_E2E_B10_ENABLED: 'true' };
  const preflight = run(validator, env, process.cwd());
  assert.notEqual(preflight.status, 0);
  assert.match(preflight.stderr, /Deployed B10 acceptance/);
  withReport([...Array(4).fill('passed'), ...Array(4).fill('skipped')], cwd => {
    const r = run(assertion, env, cwd);
    assert.notEqual(r.status, 0);
    assert.match(r.stderr, /Deployed B10 acceptance/);
  });
});
