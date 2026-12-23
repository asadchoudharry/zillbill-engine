import { test, expect } from '@playwright/test';
import { randomUUID } from 'node:crypto';
import { request, authStatus, currentSession, assertFreshSession, assertRejectedLogin,
  assertContinuity, assertCookiePolicy } from './auth-contract.mjs';

const left = 'https://left.auth-fixture.test';
const right = 'https://right.auth-fixture.test';
const outside = 'https://outside.unrelated-fixture.test';
const domain = '.auth-fixture.test';
const name = 'zillbill_session';
const loginPath = '/api/v1/auth/login';
const logoutPath = '/api/v1/auth/logout';
const sessionsPath = '/api/v1/customer/sessions';
const changePath = '/api/v1/customer/password/change';

// A deliberately in-memory model of the verified HTTP contracts; never a
// substitute for engine/store behavior or deployed acceptance. All routes are
// fulfilled/aborted, including unexpected hosts. No environment or secrets.
async function withModel(browser, exercise) {
  const contexts = [];
  const sessions = new Map();
  const email = 'fixture@example.invalid';
  let password = 'Synthetic-' + randomUUID();
  const credentials = () => ({ email, password });
  let unavailable = false;
  let now = 0;
  const status = (route, code, json, cookie) => route.fulfill({
    status: code, contentType: 'application/json', body: JSON.stringify(json),
    ...(cookie ? { headers: { 'set-cookie': cookie } } : {})
  });
  const cookie = value => name + '=' + value + '; Domain=' + domain +
    '; Path=/; Secure; HttpOnly; SameSite=Lax';
  const clear = cookie('') + '; Max-Age=0';

  async function client(origin = left) {
    const context = await browser.newContext({ serviceWorkers: 'block', ignoreHTTPSErrors: false });
    contexts.push(context);
    await context.route('**/*', async route => {
      const req = route.request();
      const url = new URL(req.url());
      if (![left, right, outside].includes(url.origin)) return route.abort();
      if (url.pathname === '/' && req.isNavigationRequest()) {
        return route.fulfill({ status: 200, contentType: 'text/html',
          body: '<!doctype html><title>Mock auth contract only</title>' });
      }
      const method = req.method();
      const path = url.pathname;
      const header = (await req.allHeaders()).cookie ?? '';
      const token = header.split(';').map(x => x.trim()).find(x => x.startsWith(name + '='))?.slice(name.length + 1);
      if (unavailable) return status(route, 503, { error: 'Session service unavailable. Please retry.' });
      const active = sessions.get(token);
      if (active && active.expires <= now) sessions.delete(token);
      if (url.origin === outside) return status(route, token ? 400 : 401, { error: 'login required' });
      if (path === loginPath && method === 'POST') {
        const body = req.postDataJSON();
        if (body.email !== email || body.password !== password) {
          return status(route, 401, { error: 'Email or password is incorrect.' });
        }
        const issued = randomUUID();
        sessions.set(issued, { id: randomUUID(), expires: now + 100 });
        return status(route, 200, { email }, cookie(issued));
      }
      if (!sessions.has(token)) return status(route, 401, { error: 'login required' });
      if (path === '/api/v1/auth/me' && method === 'GET') return status(route, 200, { email });
      if (path === sessionsPath && method === 'GET') {
        return status(route, 200, { sessions: [...sessions].filter(([, s]) => s.expires > now)
          .map(([key, s]) => ({ id: s.id, current: key === token })) });
      }
      if (path === logoutPath && method === 'POST') {
        sessions.delete(token);
        return status(route, 200, { ok: true }, clear);
      }
      if (path === changePath && method === 'POST') {
        const body = req.postDataJSON();
        if (body.current_password !== password) return status(route, 400, { error: 'Invalid current password' });
        password = body.new_password;
        const count = sessions.size - 1;
        for (const key of sessions.keys()) if (key !== token) sessions.delete(key);
        return status(route, 200, { ok: true, other_sessions_revoked: count });
      }
      if (path === sessionsPath && method === 'DELETE') {
        const count = sessions.size - 1;
        for (const key of sessions.keys()) if (key !== token) sessions.delete(key);
        return status(route, 200, { revoked: count, current_session_preserved: true });
      }
      if (path.startsWith(sessionsPath + '/') && method === 'DELETE') {
        const id = decodeURIComponent(path.slice(sessionsPath.length + 1));
        const selected = [...sessions].find(([, s]) => s.id === id);
        if (!selected) return status(route, 404, { error: 'Session not found' });
        const isCurrent = selected[0] === token;
        sessions.delete(selected[0]);
        return status(route, 200, { revoked: true, current_session_revoked: isCurrent }, isCurrent ? clear : null);
      }
      return route.abort();
    });
    const page = await context.newPage();
    expect((await page.goto(origin + '/'))?.status()).toBe(200);
    return { context, page };
  }
  async function login(c, body = credentials()) {
    return request(c.page, loginPath, 'POST', body);
  }
  try {
    await exercise({ client, login, credentials, sessions,
      fail: enabled => { unavailable = enabled; },
      advance: amount => { now += amount; } });
  } finally {
    await Promise.all(contexts.map(context => context.close()));
  }
}

test('B01 mock fresh login establishes one effective session', async ({ browser }) => {
  await withModel(browser, async m => {
    const c = await m.client();
    expect((await m.login(c)).status).toBe(200);
    await assertFreshSession(c, left, domain);
    expect(m.sessions.size).toBe(1);
  });
});

test('B02 mock rejected login creates no session or identity disclosure', async ({ browser }) => {
  await withModel(browser, async m => {
    const a = await m.client(), b = await m.client();
    await assertRejectedLogin(a, left, await m.login(a, { ...m.credentials(), password: 'wrong' }));
    await assertRejectedLogin(b, left, await m.login(b, { email: 'missing@example.invalid', password: 'wrong' }));
    expect(m.sessions.size).toBe(0);
  });
});

test('B03 mock reload and second tab retain the same session', async ({ browser }) => {
  await withModel(browser, async m => {
    const c = await m.client();
    expect((await m.login(c)).status).toBe(200);
    const id = await assertFreshSession(c, left, domain);
    await assertContinuity(c, id, left);
    expect(m.sessions.size).toBe(1);
  });
});

test('B08 mock password change preserves current and rejects old credentials', async ({ browser }) => {
  await withModel(browser, async m => {
    const current = await m.client(), other = await m.client();
    const old = m.credentials();
    expect((await m.login(current)).status).toBe(200);
    expect((await m.login(other)).status).toBe(200);
    const id = await currentSession(current.page);
    const result = await request(current.page, changePath, 'POST', {
      current_password: old.password, new_password: 'NewSynthetic-' + randomUUID()
    });
    expect(result).toEqual({ status: 200, json: { ok: true, other_sessions_revoked: 1 } });
    expect(await authStatus(current.page)).toBe(200);
    expect(await currentSession(current.page) === id).toBe(true);
    expect(await authStatus(other.page)).toBe(401);
    expect(m.sessions.size).toBe(1);
    const fresh = await m.client();
    await assertRejectedLogin(fresh, left, await m.login(fresh, old));
    expect((await m.login(fresh)).status).toBe(200);
    expect(await authStatus(fresh.page)).toBe(200);
    expect(m.sessions.size).toBe(2);
  });
});

test('B09 mock unavailable logout retains cookie and session until successful retry', async ({ browser }) => {
  await withModel(browser, async m => {
    const c = await m.client();
    expect((await m.login(c)).status).toBe(200);
    const id = await assertFreshSession(c, left, domain);
    const before = (await c.context.cookies(left)).find(x => x.name === name);
    m.fail(true);
    const failed = await request(c.page, logoutPath, 'POST');
    expect(failed.status).toBe(503);
    expect(failed.json?.ok === true).toBe(false);
    expect(await authStatus(c.page)).toBe(503);
    expect(m.sessions.size).toBe(1);
    expect((await c.context.cookies(left)).some(x => x.name === name && x.value === before.value)).toBe(true);
    m.fail(false);
    expect(await currentSession(c.page) === id).toBe(true);
    expect((await request(c.page, logoutPath, 'POST')).status).toBe(200);
    expect(await authStatus(c.page)).toBe(401);
    expect((await c.context.cookies(left)).some(x => x.name === name)).toBe(false);
    expect(m.sessions.size).toBe(0);
  });
});

test('B10 mock sibling origins share authenticated domain session and logout', async ({ browser }) => {
  await withModel(browser, async m => {
    const c = await m.client();
    expect((await m.login(c)).status).toBe(200);
    const id = await assertFreshSession(c, left, domain);
    const sibling = await c.context.newPage(), unrelated = await c.context.newPage();
    await sibling.goto(right + '/');
    await unrelated.goto(outside + '/');
    expect(await authStatus(sibling)).toBe(200);
    expect(await currentSession(sibling) === id).toBe(true);
    await assertCookiePolicy(c.context, right, domain);
    expect(await authStatus(unrelated)).toBe(401);
    expect((await c.context.cookies(outside)).some(x => x.name === name)).toBe(false);
    expect((await request(sibling, logoutPath, 'POST')).status).toBe(200);
    expect(await authStatus(c.page)).toBe(401);
    expect(await authStatus(sibling)).toBe(401);
    expect(m.sessions.size).toBe(0);
  });
});

test('B11 mock server expiry rejects old cookie and preserves fresh session', async ({ browser }) => {
  await withModel(browser, async m => {
    const old = await m.client(), fresh = await m.client();
    expect((await m.login(old)).status).toBe(200);
    m.advance(90);
    expect((await m.login(fresh)).status).toBe(200);
    const freshId = await currentSession(fresh.page);
    m.advance(11);
    expect(await authStatus(old.page)).toBe(401);
    await old.page.reload();
    expect(await authStatus(old.page)).toBe(401);
    expect(await authStatus(fresh.page)).toBe(200);
    expect(await currentSession(fresh.page) === freshId).toBe(true);
    expect(m.sessions.size).toBe(1);
  });
});

test('B12 mock concurrent logout and revocation cannot resurrect sessions', async ({ browser }) => {
  await withModel(browser, async m => {
    const [a, b, c] = await Promise.all([m.client(), m.client(), m.client()]);
    expect((await Promise.all([m.login(a), m.login(b), m.login(c)])).every(x => x.status === 200)).toBe(true);
    const [aId, bId] = await Promise.all([currentSession(a.page), currentSession(b.page)]);
    const [revoked, logout] = await Promise.all([
      request(a.page, sessionsPath + '/' + encodeURIComponent(bId), 'DELETE'),
      request(c.page, logoutPath, 'POST')
    ]);
    expect(revoked.status).toBe(200);
    expect(logout.status).toBe(200);
    expect(await authStatus(b.page)).toBe(401);
    expect(await authStatus(c.page)).toBe(401);
    expect(await currentSession(a.page) === aId).toBe(true);
    const d = await m.client();
    expect((await m.login(d)).status).toBe(200);
    const bulk = await request(a.page, sessionsPath, 'DELETE');
    expect(bulk).toEqual({ status: 200, json: { revoked: 1, current_session_preserved: true } });
    await Promise.all([b.page.reload(), c.page.reload(), d.page.reload()]);
    expect(await Promise.all([authStatus(b.page), authStatus(c.page), authStatus(d.page)])).toEqual([401, 401, 401]);
    expect(await authStatus(a.page)).toBe(200);
    expect(m.sessions.size).toBe(1);
  });
});
