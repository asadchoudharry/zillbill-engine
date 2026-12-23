// Shared browser API assertions. Never include credential, cookie or identity
// values in assertion messages. Callers choose either an isolated real target
// or an entirely intercepted synthetic origin.
import assert from 'node:assert/strict';

export async function request(page, pathname, method = 'GET', body) {
  return page.evaluate(async ({ pathname, method, body }) => {
    const response = await fetch(pathname, {
      method, credentials: 'include', redirect: 'error', cache: 'no-store',
      ...(body === undefined ? {} : {
        headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body)
      })
    });
    const json = response.headers.get('content-type')?.includes('application/json')
      ? await response.json() : null;
    return { status: response.status, json };
  }, { pathname, method, body });
}

export async function authStatus(page) {
  return (await request(page, '/api/v1/auth/me')).status;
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
    typeof c.value === 'string' && c.value.length > 0,
  'exactly one parent-domain Secure HttpOnly Lax root session cookie required');
}

export async function assertFreshSession(client, origin, domain) {
  assert.equal(await authStatus(client.page), 200, 'fresh session must authenticate');
  await assertCookiePolicy(client.context, origin, domain);
  const current = await currentSession(client.page);
  const list = await request(client.page, '/api/v1/customer/sessions');
  assert.ok(list.status === 200 && Array.isArray(list.json?.sessions) &&
    list.json.sessions.length === 1 && list.json.sessions[0]?.id === current,
  'disposable identity must have exactly one session');
  return current;
}

export async function assertRejectedLogin(client, origin, result) {
  assert.equal(result.status, 401, 'invalid credentials must be rejected');
  assert.ok(result.json && Object.keys(result.json).length === 1 &&
    result.json.error === 'Email or password is incorrect.',
  'invalid login must return only the generic error');
  assert.equal(await authStatus(client.page), 401, 'rejected login must not authenticate');
  assert.ok(!(await client.context.cookies(origin)).some(c => c.name === 'zillbill_session'),
    'rejected login must not issue a session cookie');
}

export async function assertContinuity(client, expectedId, origin) {
  await client.page.reload();
  assert.equal(await authStatus(client.page), 200, 'reload must stay authenticated');
  assert.ok(await currentSession(client.page) === expectedId, 'reload must retain the current session');
  const second = await client.context.newPage();
  try {
    await second.goto(origin + '/');
    assert.equal(await authStatus(second), 200, 'second tab must authenticate');
    assert.ok(await currentSession(second) === expectedId, 'second tab must share the same session');
  } finally { await second.close(); }
}
