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
  const r = run(validator, { ZILLBILL_E2E_ENABLED: 'true', ZILLBILL_E2E_BASE_URL: '', ZILLBILL_E2E_EMAIL: 'synthetic@example.invalid', ZILLBILL_E2E_PASSWORD: 'synthetic-placeholder' }, process.cwd());
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /ZILLBILL_E2E_BASE_URL/);
});
test('enabled rejects missing credentials without echoing values', () => {
  const r = run(validator, { ZILLBILL_E2E_ENABLED: 'true', ZILLBILL_E2E_BASE_URL: 'https://e2e-fixture.zillbill.com', ZILLBILL_E2E_EMAIL: '', ZILLBILL_E2E_PASSWORD: '' }, process.cwd());
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /ZILLBILL_E2E_EMAIL/);
  assert.doesNotMatch(r.stderr, /synthetic-placeholder/);
});
test('enabled rejects invalid URL schemes and hostnames', () => {
  for (const url of ['http://e2e-fixture.zillbill.com', 'https://app.zillbill.com', 'https://zillbill.com', 'https://e2e-fixture.example.invalid']) {
    const r = run(validator, { ZILLBILL_E2E_ENABLED: 'true', ZILLBILL_E2E_BASE_URL: url, ZILLBILL_E2E_EMAIL: 'synthetic@example.invalid', ZILLBILL_E2E_PASSWORD: 'synthetic-placeholder' }, process.cwd());
    assert.notEqual(r.status, 0, 'expected reject: ' + url);
  }
});
test('disabled mode requires no secrets', () => {
  const r = run(validator, { ZILLBILL_E2E_ENABLED: 'false' }, process.cwd());
  assert.equal(r.status, 0, r.stderr);
});
function withReport(statuses, fn) {
  const cwd = mkdtempSync(join(tmpdir(), 'zillbill-guard-'));
  try {
    mkdirSync(join(cwd, 'test-results'));
    writeFileSync(join(cwd, 'test-results', 'results.json'), JSON.stringify({ suites: [{ specs: statuses.map((status, i) => ({ title: 'synthetic ' + i, tests: [{ results: [{ status }] }] })) }] }));
    fn(cwd);
  } finally { rmSync(cwd, { recursive: true, force: true }); }
}
test('enabled accepts 3 PASS and zero skips', () => withReport(['passed','passed','passed'], cwd => {
  const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd);
  assert.equal(r.status, 0, r.stderr);
}));
test('enabled rejects unexpected skip', () => withReport(['passed','passed','skipped'], cwd => {
  const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd);
  assert.notEqual(r.status, 0);
}));
test('enabled rejects missing and extra test counts', () => {
  for (const statuses of [['passed','passed'], ['passed','passed','passed','passed']]) withReport(statuses, cwd => {
    const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd);
    assert.notEqual(r.status, 0);
  });
});
test('disabled accepts 1 PASS and 2 intentional skips', () => withReport(['passed','skipped','skipped'], cwd => {
  const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'false' }, cwd);
  assert.equal(r.status, 0, r.stderr);
}));
