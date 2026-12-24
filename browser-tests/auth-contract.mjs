// Shared browser API assertions. Never include credential, cookie or identity
// values in assertion messages. Callers choose either an isolated real target
// or an entirely intercepted synthetic origin.
import assert from 'node:assert/strict';

const apiBaseURL = process.env.ZILLBILL_E2E_API_URL;

export async function request(page, pathname, method = 'GET', body) {
  return page.evaluate(async ({ pathname, method, body, apiBaseURL }) => {
    const target = apiBaseURL ? new URL(pathname, apiBaseURL).toString() : pathname;
    const response = await fetch(target, {
      method, credentials: 'include', redirect: 'error', cache: 'no-store',
      ...(body === undefined ? {} : {
        headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body)
      })
    });
    const json = response.headers.get('content-type')?.includes('application/json')
      ? await response.json() : null;
    return { status: response.status, json };
  }, { pathname, method, body, apiBaseURL });
}

export async function authStatus(page) {
  return (await request(page, '/api/v1/auth/me')).status;
}

// The engine returns an authenticated session view, not just HTTP 200.
export function assertAuthenticatedView(result, expectedEmail) {
  assert.equal(result.status, 200, 'authenticated response must succeed');
  assert.ok(typeof expectedEmail === 'string' && expectedEmail.trim() &&
    result.json?.authenticated === true && result.json.email === expectedEmail.trim().toLowerCase() &&
    result.json.master_admin === false && typeof result.json.expires_at === 'string' &&
    Date.parse(result.json.expires_at) > Date.now(),
  'authenticated response must identify the expected disposable non-admin identity and expiry');
}

export async function assertAuthMe(page, expectedEmail) {
  assertAuthenticatedView(await request(page, '/api/v1/auth/me'), expectedEmail);
}

export async function assertUnauthenticated(page) {
  const result = await request(page, '/api/v1/auth/me');
  assert.equal(result.status, 401, 'unauthenticated response must be rejected');
  assert.ok(result.json?.authenticated === false, 'unauthenticated response must report authenticated=false');
}

export async function assertSessionCookiesCleared(context, origin) {
  const origins = [...new Set([origin, apiBaseURL].filter(Boolean))];
  const cookies = (await Promise.all(origins.map(value => context.cookies(value)))).flat();
  assert.ok(!cookies.some(c => c.name === 'zillbill_session'),
    'session cookie scopes must be cleared on app and API origins');
}

export async function assertLogout(client, origin, result) {
  assert.equal(result.status, 200, 'logout must succeed');
  assert.ok(result.json?.authenticated === false, 'logout must report authenticated=false');
  await assertSessionCookiesCleared(client.context, origin);
  await assertUnauthenticated(client.page);
}

export async function currentSession(page) {
  const result = await request(page, '/api/v1/customer/sessions');
  assert.equal(result.status, 200, 'session list must succeed');
  const sessions = result.json?.sessions;
  assert.ok(Array.isArray(sessions), 'session list must be an array');
  const current = sessions.filter(s => s?.current === true);
  assert.ok(current.length === 1 && typeof current[0].id === 'string' && current[0].id.length > 0,
    'exactly one current session must be identified');
  return current[0].id;
}

export async function assertCookiePolicy(context, origin, parent) {
  const cookies = (await context.cookies(origin)).filter(c => c.name === 'zillbill_session');
  const c = cookies[0];
  assert.ok(cookies.length === 1 && c?.domain === parent && c.path === '/' &&
    c.secure === true && c.httpOnly === true && c.sameSite === 'Lax' &&
    typeof c.value === 'string' && c.value.length > 0 &&
    Number.isFinite(c.expires) && c.expires > Date.now() / 1000,
  'exactly one parent-domain Secure HttpOnly Lax root session cookie with future expiry required');
}

export async function assertFreshSession(client, origin, domain, expectedEmail) {
  await assertAuthMe(client.page, expectedEmail);
  await assertCookiePolicy(client.context, origin, domain);
  const current = await currentSession(client.page);
  const list = await request(client.page, '/api/v1/customer/sessions');
  assert.ok(list.status === 200 && Array.isArray(list.json?.sessions) &&
    list.json.sessions.length === 1 && list.json.sessions[0]?.id === current &&
    list.json.sessions[0]?.current === true,
  'disposable identity must have exactly one session');
  return current;
}

export async function assertRejectedLogin(client, origin, result) {
  assert.equal(result.status, 401, 'invalid credentials must be rejected');
  assert.ok(result.json && Object.keys(result.json).length === 1 &&
    result.json.error === 'Email or password is incorrect.',
  'invalid login must return only the generic error');
  await assertUnauthenticated(client.page);
  assert.ok(!(await client.context.cookies(origin)).some(c => c.name === 'zillbill_session'),
    'rejected login must not issue a session cookie');
}

export async function assertContinuity(client, expectedId, origin, expectedEmail) {
  await client.page.reload();
  await assertAuthMe(client.page, expectedEmail);
  assert.ok(await currentSession(client.page) === expectedId, 'reload must retain the current session');
  const second = await client.context.newPage();
  try {
    await second.goto(origin + '/');
    await assertAuthMe(second, expectedEmail);
    assert.ok(await currentSession(second) === expectedId, 'second tab must share the same session');
  } finally { await second.close(); }
}
