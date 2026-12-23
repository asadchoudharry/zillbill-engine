import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { assertBrowserReport, mechanicsTitles, mockTitles, appTitles } from '../assert-results.mjs';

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
const catalog = [...mechanicsTitles, ...mockTitles, ...appTitles];
const disabledStatuses = [...Array(12).fill('passed'), ...Array(7).fill('skipped')];

function reportFor(statuses, entries = catalog) {
  return {
    stats: { expected: statuses.filter(x => x === 'passed').length,
      skipped: statuses.filter(x => x === 'skipped').length, unexpected: 0, flaky: 0 },
    errors: [],
    suites: [{ specs: statuses.map((status, i) => ({
      title: entries[i]?.[0] ?? 'unexpected ' + i,
      file: entries[i]?.[1] ?? 'unexpected.spec.mjs',
      ok: true,
      tests: [{ expectedStatus: status === 'skipped' ? 'skipped' : 'passed',
        status: status === 'skipped' ? 'skipped' : 'expected', results: [{ status }] }]
    })) }]
  };
}
function withReport(statuses, fn, entries = catalog) {
  const cwd = mkdtempSync(join(tmpdir(), 'zillbill-guard-'));
  try {
    mkdirSync(join(cwd, 'test-results'));
    writeFileSync(join(cwd, 'test-results', 'results.json'), JSON.stringify(reportFor(statuses, entries)));
    fn(cwd);
  } finally { rmSync(cwd, { recursive: true, force: true }); }
}
test('enabled accepts 19 PASS and zero skips', () => withReport(Array(19).fill('passed'), cwd => {
  const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd);
  assert.equal(r.status, 0, r.stderr);
}));
test('enabled rejects unexpected skip', () => withReport([...Array(18).fill('passed'), 'skipped'], cwd => {
  assert.notEqual(run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd).status, 0);
}));
test('enabled rejects missing and extra test counts', () => {
  for (const count of [18, 20]) withReport(Array(count).fill('passed'), cwd => {
    assert.notEqual(run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd).status, 0);
  });
});
test('disabled accepts 12 synthetic PASS and 7 intentional skips', () => withReport(disabledStatuses, cwd => {
  const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'false' }, cwd);
  assert.equal(r.status, 0, r.stderr);
}));
test('enabled rejects duplicate or substituted scenario titles', () => {
  for (const entries of [
    [...catalog.slice(0, 18), catalog[17]],
    [...catalog.slice(0, 18), ['unrelated passing test', catalog[18][1]]]
  ]) withReport(Array(19).fill('passed'), cwd => {
    assert.notEqual(run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd).status, 0);
  }, entries);
});
test('disabled rejects mechanics or mock skip substituted for an application pass', () => {
  for (let i = 0; i < 12; i++) {
    const statuses = [...disabledStatuses];
    statuses[i] = 'skipped';
    statuses[12] = 'passed';
    withReport(statuses, cwd => {
      assert.notEqual(run(assertion, { ZILLBILL_E2E_ENABLED: 'false' }, cwd).status, 0);
    });
  }
});
test('disabled rejects failed or skipped B10/B11/B12 fixtures', () => {
  for (const index of [1, 2, 3]) {
    for (const status of ['failed', 'skipped']) {
      const statuses = [...disabledStatuses];
      statuses[index] = status;
      withReport(statuses, cwd => {
        assert.notEqual(run(assertion, { ZILLBILL_E2E_ENABLED: 'false' }, cwd).status, 0);
      });
    }
  }
});
test('B10 opt-in cannot be mistaken for deployed acceptance', () => {
  const env = { ZILLBILL_E2E_ENABLED: 'false', ZILLBILL_E2E_B10_ENABLED: 'true' };
  const preflight = run(validator, env, process.cwd());
  assert.notEqual(preflight.status, 0);
  assert.match(preflight.stderr, /Deployed B10 acceptance/);
  withReport(disabledStatuses, cwd => {
    const r = run(assertion, env, cwd);
    assert.notEqual(r.status, 0);
    assert.match(r.stderr, /Deployed B10 acceptance/);
  });
});
test('mock-only accepts exactly eight named records', () => {
  assert.deepEqual(assertBrowserReport(reportFor(Array(8).fill('passed'), mockTitles), 'mock-only'),
    { passed: 8, skipped: 0 });
});
for (const [label, mutate] of [
  ['aggregate-only', r => { r.suites = []; }],
  ['wrong file', r => { r.suites[0].specs[0].file = 'session-cookie.spec.mjs'; }],
  ['retried test', r => { r.suites[0].specs[0].tests[0].results.unshift({ status: 'failed' }); }],
  ['expected failure', r => { r.suites[0].specs[0].tests[0].expectedStatus = 'failed'; }],
  ['report error', r => { r.errors.push({ message: 'fixture failure' }); }],
  ['unexpected count', r => { r.stats.unexpected = 1; }],
  ['flaky count', r => { r.stats.flaky = 1; }],
  ['wrong skip total', r => { r.stats.skipped = 0; }],
  ['duplicate named record', r => { r.suites[0].specs[1] = r.suites[0].specs[0]; }]
]) test('report guard rejects ' + label, () => {
  const report = reportFor(disabledStatuses);
  mutate(report);
  assert.throws(() => assertBrowserReport(report, 'disabled'), /incomplete or inconsistent/);
});

test('shared cookie assertion rejects duplicate, host-only or insecure session cookies', async () => {
  const { assertCookiePolicy } = await import('../auth-contract.mjs');
  const origin = 'https://e2e-fixture.zillbill.com';
  const valid = { name: 'zillbill_session', domain: '.zillbill.com', path: '/',
    secure: true, httpOnly: true, sameSite: 'Lax', value: 'synthetic' };
  const context = cookies => ({ cookies: async () => cookies });
  await assertCookiePolicy(context([valid]), origin, '.zillbill.com');
  for (const cookies of [
    [], [valid, { ...valid, domain: 'e2e-fixture.zillbill.com' }],
    [{ ...valid, domain: 'e2e-fixture.zillbill.com' }],
    [{ ...valid, secure: false }], [{ ...valid, httpOnly: false }],
    [{ ...valid, sameSite: 'None' }], [{ ...valid, path: '/api' }]
  ]) await assert.rejects(assertCookiePolicy(context(cookies), origin, '.zillbill.com'),
    /exactly one parent-domain/);
});

test('shared rejection assertion fails on identity disclosure, unexpected authentication or issued cookie', async () => {
  const { assertRejectedLogin } = await import('../auth-contract.mjs');
  const origin = 'https://e2e-fixture.zillbill.com';
  const rejection = { status: 401, json: { error: 'Email or password is incorrect.' } };
  const client = (status, cookies = []) => ({
    page: { evaluate: async () => ({ status, json: {} }) },
    context: { cookies: async () => cookies }
  });
  await assertRejectedLogin(client(401), origin, rejection);
  await assert.rejects(assertRejectedLogin(client(401), origin,
    { status: 401, json: { ...rejection.json, identity: 'synthetic' } }), /generic error/);
  await assert.rejects(assertRejectedLogin(client(200), origin, rejection), /must not authenticate/);
  await assert.rejects(assertRejectedLogin(client(401, [{name:'zillbill_session'}]), origin, rejection),
    /must not issue a session cookie/);
});
