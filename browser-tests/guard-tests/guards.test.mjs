import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, writeFileSync, rmSync, readFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { assertBrowserReport, mechanicsTitles, mockTitles, appTitles, uiTitles } from '../assert-results.mjs';

function run(script, env, cwd) {
  return spawnSync(process.execPath, [script], { cwd, env: { ...process.env, ...env }, encoding: 'utf8' });
}
const validator = new URL('../validate-env.mjs', import.meta.url).pathname;
const assertion = new URL('../assert-results.mjs', import.meta.url).pathname;
const candidate = 'a'.repeat(40);
const validEnvironment = overrides => ({
  ZILLBILL_E2E_ENABLED: 'true',
  ZILLBILL_E2E_DISPOSABLE_ACCOUNT: 'true',
  ZILLBILL_E2E_BASE_URL: 'https://e2e-app.zillbill.com',
  ZILLBILL_E2E_API_URL: 'https://e2e-api.zillbill.com',
  ZILLBILL_E2E_SIBLING_URL: 'https://e2e-tenant.zillbill.com',
  ZILLBILL_E2E_EMAIL: 'synthetic@example.invalid',
  ZILLBILL_E2E_PASSWORD: 'synthetic-placeholder',
  ZILLBILL_E2E_DEPLOYED_SHA: candidate,
  ZILLBILL_E2E_BUILD_ID: 'synthetic-build',
  ZILLBILL_E2E_SCHEMA_VERSION: 'synthetic-schema',
  ZILLBILL_E2E_DISPATCH_CANDIDATE_SHA: candidate,
  ZILLBILL_E2E_COOKIE_DOMAIN: '.zillbill.com',
  ZILLBILL_E2E_UI_EMAIL_SELECTOR: '#email',
  ZILLBILL_E2E_UI_PASSWORD_SELECTOR: '#password',
  ZILLBILL_E2E_UI_SUBMIT_SELECTOR: '#submit',
  ZILLBILL_E2E_UI_AUTHENTICATED_SELECTOR: '#authenticated',
  ZILLBILL_E2E_UI_IDENTITY_SELECTOR: '#identity',
  ZILLBILL_E2E_UI_ERROR_SELECTOR: '#error',
  ...overrides
});

test('enabled rejects missing base URL', () => {
  const r = run(validator, validEnvironment({ ZILLBILL_E2E_BASE_URL: '' }), process.cwd());
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /ZILLBILL_E2E_BASE_URL/);
});
test('enabled rejects missing credentials without echoing values', () => {
  const r = run(validator, validEnvironment({ ZILLBILL_E2E_EMAIL: '', ZILLBILL_E2E_PASSWORD: '' }), process.cwd());
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /ZILLBILL_E2E_EMAIL/);
  assert.doesNotMatch(r.stderr, /synthetic-placeholder/);
});
test('enabled rejects invalid API URL schemes and hostnames', () => {
  for (const url of ['http://e2e-api.zillbill.com', 'https://api.zillbill.com', 'https://zillbill.com', 'https://e2e-api.example.invalid']) {
    const r = run(validator, validEnvironment({ ZILLBILL_E2E_API_URL: url }), process.cwd());
    assert.notEqual(r.status, 0, 'expected reject: ' + url);
  }
});
test('enabled rejects API origin collision with app or sibling', () => {
  const r = run(validator, validEnvironment({ ZILLBILL_E2E_API_URL: 'https://e2e-app.zillbill.com' }), process.cwd());
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /three distinct isolated e2e origins/);
});
test('enabled rejects invalid URL schemes and hostnames', () => {
  for (const url of ['http://e2e-fixture.zillbill.com', 'https://app.zillbill.com', 'https://zillbill.com',
    'https://e2e-fixture.example.invalid', 'https://e2e-fixture.nested.zillbill.com',
    'https://e2e-fixture.zillbill.com:8443', 'https://e2e-fixture.zillbill.com/unexpected',
    'https://e2e-fixture.zillbill.com/?unexpected=true']) {
    const r = run(validator, validEnvironment({ ZILLBILL_E2E_BASE_URL: url }), process.cwd());
    assert.notEqual(r.status, 0, 'expected reject: ' + url);
  }
});
test('disabled mode fails closed and cannot turn an authenticated dispatch into skips', () => {
  const r = run(validator, { ZILLBILL_E2E_ENABLED: 'false' }, process.cwd());
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /requires ZILLBILL_E2E_ENABLED=true/);
});
test('enabled exact-candidate disposable preflight accepts complete synthetic configuration', () => {
  const r = run(validator, validEnvironment({}), process.cwd());
  assert.equal(r.status, 0, r.stderr);
});
test('enabled exact-candidate preflight rejects a deployment SHA mismatch', () => {
  const r = run(validator, validEnvironment({ ZILLBILL_E2E_DEPLOYED_SHA: 'b'.repeat(40) }), process.cwd());
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /exactly match/);
});
test('enabled requires explicit disposable-account confirmation', () => {
  const r = run(validator, validEnvironment({ ZILLBILL_E2E_DISPOSABLE_ACCOUNT: '' }), process.cwd());
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /ZILLBILL_E2E_DISPOSABLE_ACCOUNT/);
});

test('authenticated workflow dispatch is owner-only, exact-SHA-bound and artifact-retaining', () => {
  const workflow = readFileSync(new URL('../../.github/workflows/zillbill-browser-auth.yml', import.meta.url), 'utf8');
  for (const contract of [
    'workflow_dispatch:',
    'candidate_sha:',
    'confirm_disposable_environment:',
    'required: true',
    'type: string',
    'type: boolean',
    'test "$ZILLBILL_E2E_DISPOSABLE_CONFIRMATION" = "true"',
    'test "$ZILLBILL_E2E_DISPATCH_CANDIDATE_SHA" = "$GITHUB_SHA"',
    'test "$(git rev-parse HEAD)" = "$GITHUB_SHA"',
    'test "$ZILLBILL_E2E_ENABLED" = "true"',
    'if: always()',
    'retention-days: 30'
  ]) {
    assert.ok(workflow.includes(contract), 'workflow must include contract: ' + contract);
  }
  assert.ok(!workflow.includes('\n  push:'), 'credentialed workflow must not run on push');
  assert.ok(!workflow.includes('\n  pull_request:'), 'credentialed workflow must not run on pull_request');
});


test('isolated API origin is mandatory and shared API requests are pinned to it', () => {
  const missingApi = run(validator, validEnvironment({ ZILLBILL_E2E_API_URL: '' }), process.cwd());
  assert.notEqual(missingApi.status, 0);
  assert.match(missingApi.stderr, /ZILLBILL_E2E_API_URL/);
  const sharedContract = readFileSync(new URL('../auth-contract.mjs', import.meta.url), 'utf8');
  assert.ok(sharedContract.includes('new URL(pathname, apiBaseURL).toString()'),
    'shared API requests must resolve against the isolated API origin');
  const workflow = readFileSync(new URL('../../.github/workflows/zillbill-browser-auth.yml', import.meta.url), 'utf8');
  assert.ok(workflow.includes('ZILLBILL_E2E_API_URL: ${{ secrets.ZILLBILL_E2E_API_URL }}'),
    'authenticated workflow must source API origin from a secret');
});

const catalog = [...mechanicsTitles, ...mockTitles, ...appTitles, ...uiTitles];
const disabledStatuses = [...Array(12).fill('passed'), ...Array(14).fill('skipped')];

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
        status: status === 'skipped' ? 'skipped' : 'expected', results: [{ status, retry: 0, errors: [] }] }]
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
test('enabled accepts 26 PASS and zero skips', () => withReport(Array(26).fill('passed'), cwd => {
  const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd);
  assert.equal(r.status, 0, r.stderr);
}));
test('enabled rejects unexpected skip', () => withReport([...Array(25).fill('passed'), 'skipped'], cwd => {
  assert.notEqual(run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd).status, 0);
}));
test('enabled rejects missing and extra test counts', () => {
  for (const count of [25, 27]) withReport(Array(count).fill('passed'), cwd => {
    assert.notEqual(run(assertion, { ZILLBILL_E2E_ENABLED: 'true' }, cwd).status, 0);
  });
});
test('disabled accepts 12 synthetic PASS and 14 intentional skips', () => withReport(disabledStatuses, cwd => {
  const r = run(assertion, { ZILLBILL_E2E_ENABLED: 'false' }, cwd);
  assert.equal(r.status, 0, r.stderr);
}));
test('enabled rejects duplicate or substituted scenario titles', () => {
  for (const entries of [
    [...catalog.slice(0, 25), catalog[24]],
    [...catalog.slice(0, 25), ['unrelated passing test', catalog[25][1]]]
  ]) withReport(Array(26).fill('passed'), cwd => {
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
  assert.match(preflight.stderr, /legacy B10 opt-in/);
  withReport(disabledStatuses, cwd => {
    const r = run(assertion, env, cwd);
    assert.notEqual(r.status, 0);
    assert.match(r.stderr, /Deployed B10 acceptance/);
  });
});
test('mock-only rejects the superseded logout-only B09 title', () => {
  const staleCatalog = mockTitles.map(([title, file]) => title.startsWith('B09 ')
    ? ['B09 mock unavailable logout retains cookie and session until successful retry', file]
    : [title, file]);
  assert.throws(() => assertBrowserReport(reportFor(Array(8).fill('passed'), staleCatalog), 'mock-only'));
});
test('mock-only rejects the superseded B09 title without individual retry coverage', () => {
  const staleCatalog = mockTitles.map(([title, file]) => title.startsWith('B09 ')
    ? ['B09 mock storage failures preserve cookies and sessions until recovery', file]
    : [title, file]);
  assert.throws(() => assertBrowserReport(reportFor(Array(8).fill('passed'), staleCatalog), 'mock-only'));
});
test('mock-only rejects the superseded expiry-only B11 title', () => {
  const staleCatalog = mockTitles.map(([title, file]) => title.startsWith('B11 ')
    ? ['B11 mock server expiry rejects old cookie and preserves fresh session', file]
    : [title, file]);
  assert.throws(() => assertBrowserReport(reportFor(Array(8).fill('passed'), staleCatalog), 'mock-only'));
});
test('mock-only rejects the superseded B11 title without refresh coverage', () => {
  const staleCatalog = mockTitles.map(([title, file]) => title.startsWith('B11 ')
    ? ['B11 mock expiry cleanup failure blocks fallback until recovery', file]
    : [title, file]);
  assert.throws(() => assertBrowserReport(reportFor(Array(8).fill('passed'), staleCatalog), 'mock-only'));
});
test('mock-only accepts exactly eight named records', () => {
  assert.deepEqual(assertBrowserReport(reportFor(Array(8).fill('passed'), mockTitles), 'mock-only'),
    { passed: 8, skipped: 0 });
});
for (const [label, mutate] of [
  ['aggregate-only', r => { r.suites = []; }],
  ['wrong file', r => { r.suites[0].specs[0].file = 'session-cookie.spec.mjs'; }],
  ['retried test', r => { r.suites[0].specs[0].tests[0].results.unshift({ status: 'failed' }); }],
  ['nonzero retry index', r => { r.suites[0].specs[0].tests[0].results[0].retry = 1; }],
  ['missing retry index', r => { delete r.suites[0].specs[0].tests[0].results[0].retry; }],
  ['hidden result error list', r => { r.suites[0].specs[0].tests[0].results[0].errors = [{ message: 'synthetic' }]; }],
  ['hidden primary result error', r => { r.suites[0].specs[0].tests[0].results[0].error = { message: 'synthetic' }; }],
  ['missing result errors', r => { delete r.suites[0].specs[0].tests[0].results[0].errors; }],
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
    secure: true, httpOnly: true, sameSite: 'Lax', value: 'synthetic', expires: Date.now() / 1000 + 3600 };
  const context = cookies => ({ cookies: async () => cookies });
  await assertCookiePolicy(context([valid]), origin, '.zillbill.com');
  for (const cookies of [
    [], [valid, { ...valid, domain: 'e2e-fixture.zillbill.com' }],
    [{ ...valid, domain: 'e2e-fixture.zillbill.com' }],
    [{ ...valid, secure: false }], [{ ...valid, httpOnly: false }],
    [{ ...valid, sameSite: 'None' }], [{ ...valid, path: '/api' }],
    [{ ...valid, expires: -1 }], [{ ...valid, expires: 1 }]
  ]) await assert.rejects(assertCookiePolicy(context(cookies), origin, '.zillbill.com'),
    /exactly one parent-domain/);
});

test('shared rejection assertion fails on identity disclosure, unexpected authentication or issued cookie', async () => {
  const { assertRejectedLogin } = await import('../auth-contract.mjs');
  const origin = 'https://e2e-fixture.zillbill.com';
  const rejection = { status: 401, json: { error: 'Email or password is incorrect.' } };
  const client = (status, cookies = []) => ({
    page: { evaluate: async () => ({ status, json: { authenticated: status === 200 } }) },
    context: { cookies: async () => cookies }
  });
  await assertRejectedLogin(client(401), origin, rejection);
  await assert.rejects(assertRejectedLogin(client(401), origin,
    { status: 401, json: { ...rejection.json, identity: 'synthetic' } }), /generic error/);
  await assert.rejects(assertRejectedLogin(client(200), origin, rejection), /unauthenticated response must be rejected/);
  await assert.rejects(assertRejectedLogin(client(401, [{name:'zillbill_session'}]), origin, rejection),
    /must not issue a session cookie/);
});


test('authenticated view rejects HTTP 200 with wrong identity, false auth, admin or invalid expiry', async () => {
  const { assertAuthenticatedView } = await import('../auth-contract.mjs');
  const email = 'synthetic@example.invalid';
  const view = { authenticated: true, email, master_admin: false,
    expires_at: new Date(Date.now() + 60000).toISOString() };
  assertAuthenticatedView({ status: 200, json: view }, email.toUpperCase());
  for (const json of [null, {}, { ...view, email: 'different@example.invalid' },
    { ...view, authenticated: false }, { ...view, master_admin: true },
    { ...view, expires_at: 'not-a-date' }, { ...view, expires_at: '2000-01-01T00:00:00Z' }]) {
    assert.throws(() => assertAuthenticatedView({ status: 200, json }, email), /expected disposable non-admin identity/);
  }
});

test('unauthenticated and logout assertions reject misleading response bodies and uncleared cookies', async () => {
  const { assertUnauthenticated, assertLogout } = await import('../auth-contract.mjs');
  const page = json => ({ evaluate: async () => ({ status: 401, json }) });
  await assert.rejects(assertUnauthenticated(page({ authenticated: true })), /authenticated=false/);
  const origin = 'https://e2e-fixture.zillbill.com';
  const client = cookies => ({ page: page({ authenticated: false }), context: { cookies: async () => cookies } });
  const loggedOut = { status: 200, json: { authenticated: false } };
  await assertLogout(client([]), origin, loggedOut);
  await assert.rejects(assertLogout(client([]), origin, { status: 200, json: { authenticated: true } }), /logout must report/);
  await assert.rejects(assertLogout(client([{ name: 'zillbill_session' }]), origin, loggedOut), /cookie scopes must be cleared/);
});


test('fresh-session assertion rejects a noncurrent row even when the ID matches', async () => {
  const { assertFreshSession } = await import('../auth-contract.mjs');
  const email = 'synthetic@example.invalid', origin = 'https://e2e-fixture.zillbill.com';
  const responses = [
    { status: 200, json: { authenticated: true, email, master_admin: false, expires_at: new Date(Date.now() + 60000).toISOString() } },
    { status: 200, json: { sessions: [{ id: 'synthetic-session', current: true }] } },
    { status: 200, json: { sessions: [{ id: 'synthetic-session', current: false }] } }
  ];
  const client = { page: { evaluate: async () => responses.shift() }, context: { cookies: async () => [
    { name: 'zillbill_session', value: 'synthetic-cookie', domain: '.zillbill.com', path: '/',
      secure: true, httpOnly: true, sameSite: 'Lax', expires: Date.now() / 1000 + 60 }
  ] } };
  await assert.rejects(assertFreshSession(client, origin, '.zillbill.com', email), /exactly one session/);
});
