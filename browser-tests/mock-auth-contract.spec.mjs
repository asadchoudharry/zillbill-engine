import { test, expect } from '@playwright/test';
import { randomUUID } from 'node:crypto';
import { request, currentSession, assertFreshSession, assertRejectedLogin,
  assertContinuity, assertCookiePolicy, assertAuthenticatedView, assertAuthMe,
  assertUnauthenticated, assertSessionCookiesCleared, assertLogout } from './auth-contract.mjs';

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
  const epoch = Date.now();
  const view = session => ({ authenticated: true, email, name: 'Synthetic fixture',
    master_admin: false, expires_at: new Date(epoch + session.expires * 1000).toISOString() });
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
      if (unavailable === 'lookup') return status(route, 503, {
        error: path === logoutPath ? 'Could not log out. Please retry.' : 'Session service unavailable. Please retry.'
      });
      const active = sessions.get(token);
      if (active && active.expires <= now) sessions.delete(token);
      if (url.origin === outside) return status(route, token ? 400 : 401, { authenticated: false });
      if (path === loginPath && method === 'POST') {
        const body = req.postDataJSON();
        if (body.email !== email || body.password !== password) {
          return status(route, 401, { error: 'Email or password is incorrect.' });
        }
        const issued = randomUUID();
        const session = { id: randomUUID(), expires: now + 100 };
        sessions.set(issued, session);
        return status(route, 200, view(session), cookie(issued) + '; Max-Age=100');
      }
      if (path === logoutPath && method === 'POST') {
        if (unavailable === 'delete') return status(route, 503, { error: 'Could not log out. Please retry.' });
        sessions.delete(token);
        return status(route, 200, { authenticated: false }, clear);
      }
      if (path === '/api/v1/auth/me' && method === 'GET') {
        return sessions.has(token) ? status(route, 200, view(sessions.get(token))) :
          status(route, 401, { authenticated: false });
      }
      if (!sessions.has(token)) return status(route, 401, { error: 'Login required' });
      if (path === sessionsPath && method === 'GET') {
        return status(route, 200, { sessions: [...sessions].filter(([, s]) => s.expires > now)
          .map(([key, s]) => ({ id: s.id, current: key === token })) });
      }
      if (path === changePath && method === 'POST') {
        const body = req.postDataJSON();
        if (body.current_password !== password) return status(route, 401, { error: 'current password is incorrect' });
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
        if (!selected) return status(route, 404, { error: 'Active session not found.' });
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
    await exercise({ client, login, credentials, sessions, email,
      fail: enabled => { unavailable = enabled; },
      advance: amount => { now += amount; } });
  } finally {
    await Promise.all(contexts.map(context => context.close()));
  }
}

test('B01 mock fresh login establishes one effective session', async ({ browser }) => {
  await withModel(browser, async m => {
    const c = await m.client();
    assertAuthenticatedView(await m.login(c), m.email);
    await assertFreshSession(c, left, domain, m.email);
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
    assertAuthenticatedView(await m.login(c), m.email);
    const id = await assertFreshSession(c, left, domain, m.email);
    await assertContinuity(c, id, left, m.email);
    expect(m.sessions.size).toBe(1);
  });
});

test('B08 mock password change preserves current and rejects old credentials', async ({ browser }) => {
  await withModel(browser, async m => {
    const current = await m.client(), other = await m.client();
    const old = m.credentials();
    assertAuthenticatedView(await m.login(current, old), m.email);
    assertAuthenticatedView(await m.login(other, old), m.email);
    const id = await currentSession(current.page);
    const beforeCookie = (await current.context.cookies(left)).find(x => x.name === name)?.value;
    const newPassword = 'NewSynthetic-' + randomUUID();
    // The backend maps a wrong current password to 401, not 400; no session
    // or password mutation is permitted on that rejected change.
    const rejected = await request(current.page, changePath, 'POST', {
      current_password: 'wrong-current', new_password: newPassword
    });
    expect(rejected).toEqual({ status: 401, json: { error: 'current password is incorrect' } });
    await assertAuthMe(current.page, m.email);
    await assertAuthMe(other.page, m.email);
    expect(m.sessions.size).toBe(2);
    const result = await request(current.page, changePath, 'POST', {
      current_password: old.password, new_password: newPassword
    });
    expect(result).toEqual({ status: 200, json: { ok: true, other_sessions_revoked: 1 } });
    await assertAuthMe(current.page, m.email);
    expect(await currentSession(current.page) === id).toBe(true);
    expect((await current.context.cookies(left)).find(x => x.name === name)?.value === beforeCookie).toBe(true);
    await assertUnauthenticated(other.page);
    expect(m.sessions.size).toBe(1);
    const fresh = await m.client();
    await assertRejectedLogin(fresh, left, await m.login(fresh, old));
    assertAuthenticatedView(await m.login(fresh, { email: old.email, password: newPassword }), m.email);
    await assertAuthMe(fresh.page, m.email);
    expect(m.sessions.size).toBe(2);
  });
});

test('B09 mock unavailable logout retains cookie and session until successful retry', async ({ browser }) => {
  await withModel(browser, async m => {
    const c = await m.client();
    assertAuthenticatedView(await m.login(c), m.email);
    const id = await assertFreshSession(c, left, domain, m.email);
    const before = await c.context.cookies(left);
    const storedBefore = [...m.sessions.entries()];
    for (const mode of ['lookup', 'delete']) {
      m.fail(mode);
      const failed = await request(c.page, logoutPath, 'POST');
      expect(failed).toEqual({ status: 503, json: { error: 'Could not log out. Please retry.' } });
      if (mode === 'lookup') {
        expect(await request(c.page, '/api/v1/auth/me')).toEqual({
          status: 503, json: { error: 'Session service unavailable. Please retry.' }
        });
      } else {
        await assertAuthMe(c.page, m.email);
      }
      expect([...m.sessions.entries()]).toEqual(storedBefore);
      expect(await c.context.cookies(left)).toEqual(before);
      m.fail(false);
      await assertAuthMe(c.page, m.email);
      expect(await currentSession(c.page) === id).toBe(true);
    }
    await assertLogout(c, left, await request(c.page, logoutPath, 'POST'));
    expect(m.sessions.size).toBe(0);
  });
});

test('B10 mock sibling origins share authenticated domain session and logout', async ({ browser }) => {
  await withModel(browser, async m => {
    const c = await m.client();
    assertAuthenticatedView(await m.login(c), m.email);
    const id = await assertFreshSession(c, left, domain, m.email);
    const sibling = await c.context.newPage(), unrelated = await c.context.newPage();
    await sibling.goto(right + '/');
    await unrelated.goto(outside + '/');
    await assertAuthMe(sibling, m.email);
    expect(await currentSession(sibling) === id).toBe(true);
    await assertCookiePolicy(c.context, right, domain);
    await assertUnauthenticated(unrelated);
    expect((await c.context.cookies(outside)).some(x => x.name === name)).toBe(false);
    await assertLogout({ page: sibling, context: c.context }, right,
      await request(sibling, logoutPath, 'POST'));
    await assertUnauthenticated(c.page);
    await assertSessionCookiesCleared(c.context, left);
    expect(m.sessions.size).toBe(0);
  });
});

test('B11 mock server expiry rejects old cookie and preserves fresh session', async ({ browser }) => {
  await withModel(browser, async m => {
    const old = await m.client(), fresh = await m.client();
    assertAuthenticatedView(await m.login(old), m.email);
    const staleCookie = (await old.context.cookies(left)).find(x => x.name === name)?.value;
    expect(Boolean(staleCookie)).toBe(true);
    m.advance(90);
    assertAuthenticatedView(await m.login(fresh), m.email);
    const freshId = await currentSession(fresh.page);
    const freshBefore = await fresh.context.cookies(left);
    m.advance(10); // The backend rejects exactly at the expiry boundary.
    await assertUnauthenticated(old.page);
    await old.page.reload();
    await assertUnauthenticated(old.page);
    await assertAuthMe(fresh.page, m.email);
    // Server time is deliberately advanced independently of Chromium's clock.
    // Expiry rejection does not itself emit cookie clearing headers.
    expect((await old.context.cookies(left)).some(x => x.name === name && x.value === staleCookie)).toBe(true);
    expect(m.sessions.has(staleCookie)).toBe(false);
    expect(await fresh.context.cookies(left)).toEqual(freshBefore);
    expect(await currentSession(fresh.page) === freshId).toBe(true);
    expect(m.sessions.size).toBe(1);
  });
});

test('B12 mock concurrent logout and revocation cannot resurrect sessions', async ({ browser }) => {
  await withModel(browser, async m => {
    const [a, b, c] = await Promise.all([m.client(), m.client(), m.client()]);
    for (const result of await Promise.all([m.login(a), m.login(b), m.login(c)])) assertAuthenticatedView(result, m.email);
    const [aId, bId] = await Promise.all([currentSession(a.page), currentSession(b.page)]);
    const [revoked, logout] = await Promise.all([
      request(a.page, sessionsPath + '/' + encodeURIComponent(bId), 'DELETE'),
      request(c.page, logoutPath, 'POST')
    ]);
    expect(revoked).toEqual({ status: 200, json: { revoked: true, current_session_revoked: false } });
    await assertLogout(c, left, logout);
    await assertUnauthenticated(b.page);
    await assertAuthMe(a.page, m.email);
    // Logout is idempotent even after the session is absent.
    await assertLogout(c, left, await request(c.page, logoutPath, 'POST'));
    expect(await currentSession(a.page) === aId).toBe(true);
    const d = await m.client();
    assertAuthenticatedView(await m.login(d), m.email);
    const bulk = await request(a.page, sessionsPath, 'DELETE');
    expect(bulk).toEqual({ status: 200, json: { revoked: 1, current_session_preserved: true } });
    await Promise.all([b.page.reload(), c.page.reload(), d.page.reload()]);
    await Promise.all([b, c, d].map(x => assertUnauthenticated(x.page)));
    await assertAuthMe(a.page, m.email);
    expect(m.sessions.size).toBe(1);
  });
});
