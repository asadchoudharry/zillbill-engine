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
  const independentEmail = 'independent@example.invalid';
  const passwords = new Map([
    [email, 'Synthetic1-' + randomUUID()],
    [independentEmail, 'Independent1-' + randomUUID()]
  ]);
  const credentials = (identity = 'primary') => {
    const address = identity === 'independent' ? independentEmail : email;
    return { email: address, password: passwords.get(address) };
  };
  let unavailable = false;
  let now = 0;
  let expiryCleanupCheckpoint;
  const epoch = Date.now();
  const view = session => ({ authenticated: true, email: session.email, name: 'Synthetic fixture',
    master_admin: false, expires_at: new Date(epoch + session.expires * 1000).toISOString() });
  const status = (route, code, json, cookie) => route.fulfill({
    status: code, contentType: 'application/json', body: JSON.stringify(json),
    ...(cookie ? { headers: { 'set-cookie': cookie } } : {})
  });
  const cookie = (value, scoped = true) => name + '=' + value +
    (scoped ? '; Domain=' + domain : '') + '; Path=/; Secure; HttpOnly; SameSite=Lax';
  const clearHost = cookie('', false) + '; Max-Age=0';
  // Playwright accepts newline-joined Set-Cookie values as separate headers.
  const clear = clearHost + '\n' + cookie('') + '; Max-Age=0';
  const owned = (address, except) => [...sessions].filter(([key, session]) =>
    session.email === address && key !== except);
  const revokeOthers = (address, token) => {
    const selected = owned(address, token);
    for (const [key] of selected) sessions.delete(key);
    return selected.length;
  };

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
      const tokens = header.split(';').map(x => x.trim()).filter(x => x.startsWith(name + '='))
        .map(x => x.slice(name.length + 1)).filter(Boolean);
      if (url.origin === outside) return status(route, tokens.length ? 400 : 401, { authenticated: false });
      if (path === loginPath && method === 'POST') {
        const body = req.postDataJSON();
        const address = body.email.trim().toLowerCase();
        if (unavailable === 'login-attempt') {
          return status(route, 503, { error: 'Login service unavailable. Please retry.' });
        }
        if (!passwords.has(address) || body.password !== passwords.get(address)) {
          return status(route, 401, { error: 'Email or password is incorrect.' });
        }
        if (unavailable === 'login-issue') {
          return status(route, 503, { error: 'Session service unavailable. Please retry.' });
        }
        const issued = randomUUID();
        const session = { id: randomUUID(), email: address, expires: now + 100 };
        sessions.set(issued, session);
        return status(route, 200, view(session), clearHost + '\n' + cookie(issued) + '; Max-Age=100');
      }
      // auth.go: sessionFromRequestResult iterates all cookies in request
      // order, ignoring missing/expired tokens but failing closed on a store error.
      const lookupUnavailable = () => status(route, 503, {
        error: path === logoutPath ? 'Could not log out. Please retry.' : 'Session service unavailable. Please retry.'
      });
      let token;
      for (const candidate of tokens) {
        if (unavailable === 'lookup') return lookupUnavailable();
        const active = sessions.get(candidate);
        if (active && active.expires <= now) {
          // ownauth.go: expired-session cleanup is a durable write. A storage
          // failure retains the row and stops lookup before the next cookie.
          if (unavailable === 'expiry-cleanup') return lookupUnavailable();
          const observedExpiry = active.expires;
          if (expiryCleanupCheckpoint) {
            const checkpoint = expiryCleanupCheckpoint;
            expiryCleanupCheckpoint = undefined;
            await checkpoint(candidate, observedExpiry);
          }
          // Match the expiry snapshot, as both durable backends do. Even if
          // refresh won, this lookup observed expiry and must skip this token.
          if (sessions.get(candidate)?.expires === observedExpiry) sessions.delete(candidate);
          continue;
        }
        if (sessions.has(candidate)) { token = candidate; break; }
      }
      if (path === logoutPath && method === 'POST') {
        if (unavailable === 'delete') return status(route, 503, { error: 'Could not log out. Please retry.' });
        // Revoke every presented token, including a different identity's
        // legacy host-only token; delete failure above must change nothing.
        for (const candidate of tokens) sessions.delete(candidate);
        return status(route, 200, { authenticated: false }, clear);
      }
      if (path === '/api/v1/auth/me' && method === 'GET') {
        return sessions.has(token) ? status(route, 200, view(sessions.get(token))) :
          status(route, 401, { authenticated: false });
      }
      if (!sessions.has(token)) return status(route, 401, { error: 'Login required' });
      const address = sessions.get(token).email;
      if (path === sessionsPath && method === 'GET') {
        return status(route, 200, { sessions: owned(address).filter(([, s]) => s.expires > now)
          .map(([key, s]) => ({ id: s.id, current: key === token })) });
      }
      if (path === changePath && method === 'POST') {
        const body = req.postDataJSON();
        const next = body.new_password;
        if (typeof next !== 'string' || Buffer.byteLength(next) < 10 || Buffer.byteLength(next) > 256 ||
            !/\p{Lu}/u.test(next) || !/\p{Ll}/u.test(next) || !/\p{Nd}/u.test(next)) {
          return status(route, 400, { error: 'password must be 10 to 256 characters with upper, lower and a number' });
        }
        if (body.current_password !== passwords.get(address)) return status(route, 401, { error: 'current password is incorrect' });
        if (unavailable === 'manage-write') {
          return status(route, 503, { error: 'Account management service unavailable. Please retry.' });
        }
        passwords.set(address, next);
        const count = revokeOthers(address, token);
        return status(route, 200, { ok: true, other_sessions_revoked: count });
      }
      if (path === sessionsPath && method === 'DELETE') {
        if (unavailable === 'manage-write') {
          return status(route, 503, { error: 'Account management service unavailable. Please retry.' });
        }
        const count = revokeOthers(address, token);
        return status(route, 200, { revoked: count, current_session_preserved: true });
      }
      if (path.startsWith(sessionsPath + '/') && method === 'DELETE') {
        const id = decodeURIComponent(path.slice(sessionsPath.length + 1));
        const selected = owned(address).find(([, s]) => s.id === id);
        if (!selected) return status(route, 404, { error: 'Active session not found.' });
        if (unavailable === 'manage-write') {
          return status(route, 503, { error: 'Account management service unavailable. Please retry.' });
        }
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
      advance: amount => { now += amount; },
      beforeExpiryCleanup: checkpoint => { expiryCleanupCheckpoint = checkpoint; } });
  } finally {
    await Promise.all(contexts.map(context => context.close()));
  }
}

test('B01 mock fresh login establishes one effective session', async ({ browser }) => {
  await withModel(browser, async m => {
    const c = await m.client();
    // Legacy host-only cookie must be expired by login, not shadow the new domain cookie.
    await c.context.addCookies([{ name, value: 'stale-' + randomUUID(), url: left,
      secure: true, httpOnly: true, sameSite: 'Lax' }]);
    expect((await c.context.cookies(left)).filter(x => x.name === name)).toHaveLength(1);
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
    const current = await m.client(), other = await m.client(), independent = await m.client();
    const old = m.credentials();
    const independentCredentials = m.credentials('independent');
    assertAuthenticatedView(await m.login(independent, independentCredentials), independentCredentials.email);
    const independentId = await currentSession(independent.page);
    const independentCookies = await independent.context.cookies(left);
    assertAuthenticatedView(await m.login(current, old), m.email);
    assertAuthenticatedView(await m.login(other, old), m.email);
    const id = await currentSession(current.page);
    const beforeCookie = (await current.context.cookies(left)).find(x => x.name === name)?.value;
    const storedBefore = structuredClone([...m.sessions.entries()]);
    const newPassword = 'NewSynthetic1-' + randomUUID();
    // The backend maps a wrong current password to 401, not 400; no session
    // or password mutation is permitted on that rejected change.
    const rejected = await request(current.page, changePath, 'POST', {
      current_password: 'wrong-current', new_password: newPassword
    });
    expect(rejected).toEqual({ status: 401, json: { error: 'current password is incorrect' } });
    await assertAuthMe(current.page, m.email);
    await assertAuthMe(other.page, m.email);
    expect([...m.sessions.entries()]).toEqual(storedBefore);
    expect(m.credentials()).toEqual(old);
    const weak = await request(current.page, changePath, 'POST', {
      current_password: old.password, new_password: 'weak'
    });
    expect(weak).toEqual({ status: 400, json: { error: 'password must be 10 to 256 characters with upper, lower and a number' } });
    await assertAuthMe(other.page, m.email);
    expect([...m.sessions.entries()]).toEqual(storedBefore);
    expect(m.credentials()).toEqual(old);
    const result = await request(current.page, changePath, 'POST', {
      current_password: old.password, new_password: newPassword
    });
    expect(result).toEqual({ status: 200, json: { ok: true, other_sessions_revoked: 1 } });
    await assertAuthMe(current.page, m.email);
    expect(await currentSession(current.page) === id).toBe(true);
    expect((await current.context.cookies(left)).find(x => x.name === name)?.value === beforeCookie).toBe(true);
    await assertUnauthenticated(other.page);
    expect(m.sessions.size).toBe(2);
    await assertAuthMe(independent.page, independentCredentials.email);
    expect(await currentSession(independent.page)).toBe(independentId);
    expect(await independent.context.cookies(left)).toEqual(independentCookies);
    const fresh = await m.client();
    await assertRejectedLogin(fresh, left, await m.login(fresh, old));
    assertAuthenticatedView(await m.login(fresh, { email: old.email, password: newPassword }), m.email);
    await assertAuthMe(fresh.page, m.email);
    const independentFresh = await m.client();
    assertAuthenticatedView(await m.login(independentFresh, independentCredentials), independentCredentials.email);
    expect(m.sessions.size).toBe(4);
  });
});

// Unlike fetch's response.headers, Playwright's intercepted response can
// observe Set-Cookie. Checking the jar alone would miss a redundant clear
// header on a context with no cookie.
async function assertUnavailableWithoutCookie(client, path, method, error, body) {
  const before = await client.context.cookies(left);
  const response = client.page.waitForResponse(r =>
    new URL(r.url()).pathname === path && r.request().method() === method);
  const [result, observed] = await Promise.all([
    request(client.page, path, method, body), response
  ]);
  expect(result).toEqual({ status: 503, json: { error } });
  expect((await observed.headersArray()).some(h => h.name.toLowerCase() === 'set-cookie'),
    'failed durable operation must not emit Set-Cookie').toBe(false);
  expect(await client.context.cookies(left)).toEqual(before);
}

test('B09 mock storage failures roll back and each management retry commits', async ({ browser }) => {
  // The real login handler distinguishes credential-store failure from
  // session issuance failure. Neither may issue or clear cookies.
  await withModel(browser, async m => {
    const existing = await m.client(), fresh = await m.client();
    const credentials = m.credentials();
    assertAuthenticatedView(await m.login(existing), m.email);
    const id = await assertFreshSession(existing, left, domain, m.email);
    const storedBefore = structuredClone([...m.sessions.entries()]);
    for (const [mode, body, error] of [
      ['login-attempt', { ...credentials, password: 'wrong' }, 'Login service unavailable. Please retry.'],
      ['login-attempt', credentials, 'Login service unavailable. Please retry.'],
      ['login-issue', credentials, 'Session service unavailable. Please retry.']
    ]) {
      m.fail(mode);
      await assertUnavailableWithoutCookie(fresh, loginPath, 'POST', error, body);
      await assertUnavailableWithoutCookie(existing, loginPath, 'POST', error, body);
      expect([...m.sessions.entries()]).toEqual(storedBefore);
      await assertUnauthenticated(fresh.page);
      await assertAuthMe(existing.page, m.email);
      expect(await currentSession(existing.page)).toBe(id);
      m.fail(false);
    }
    assertAuthenticatedView(await m.login(fresh), m.email);
    const newId = await currentSession(fresh.page);
    expect(newId !== id).toBe(true);
    expect(m.sessions.size).toBe(2);
  });

  // The account-management routes share their service-unavailable mapping,
  // but a failed current-session revoke must also retain both cookie scopes.
  await withModel(browser, async m => {
    const current = await m.client(), sibling = await m.client(), foreign = await m.client();
    const credentials = m.credentials(), foreignCredentials = m.credentials('independent');
    assertAuthenticatedView(await m.login(current), m.email);
    assertAuthenticatedView(await m.login(sibling), m.email);
    assertAuthenticatedView(await m.login(foreign, foreignCredentials), foreignCredentials.email);
    const id = await currentSession(current.page), otherId = await currentSession(sibling.page);
    const foreignId = await currentSession(foreign.page);
    await current.context.addCookies([{ name, value: 'stale-' + randomUUID(), url: left,
      secure: true, httpOnly: true, sameSite: 'Lax' }]);
    const snapshot = structuredClone([...m.sessions.entries()]);
    const cookies = await Promise.all([current, sibling, foreign].map(c => c.context.cookies(left)));
    expect(cookies[0].filter(c => c.name === name)).toHaveLength(2);
    const next = 'Changed1-' + randomUUID();
    const change = { current_password: credentials.password, new_password: next };
    const serviceError = 'Account management service unavailable. Please retry.';
    m.fail('manage-write');
    for (const [path, method, body] of [
      [sessionsPath + '/' + encodeURIComponent(otherId), 'DELETE'],
      [sessionsPath, 'DELETE'],
      [changePath, 'POST', change],
      [sessionsPath + '/' + encodeURIComponent(id), 'DELETE']
    ]) {
      await assertUnavailableWithoutCookie(current, path, method, serviceError, body);
      expect([...m.sessions.entries()]).toEqual(snapshot);
      expect(m.credentials()).toEqual(credentials);
      expect(m.credentials('independent')).toEqual(foreignCredentials);
      expect(await Promise.all([current, sibling, foreign].map(c => c.context.cookies(left)))).toEqual(cookies);
      await assertAuthMe(current.page, m.email);
      await assertAuthMe(sibling.page, m.email);
      await assertAuthMe(foreign.page, foreignCredentials.email);
    }
    m.fail(false);
    // Retry the failed self-revocation: clear both scopes, revoke only this
    // token, and preserve the sibling and unrelated account.
    const selfRevoke = await request(current.page, sessionsPath + '/' + encodeURIComponent(id), 'DELETE');
    expect(selfRevoke).toEqual({ status: 200, json: { revoked: true, current_session_revoked: true } });
    await assertSessionCookiesCleared(current.context, left);
    await assertUnauthenticated(current.page);
    await assertAuthMe(sibling.page, m.email);
    expect(await currentSession(sibling.page)).toBe(otherId);
    await assertAuthMe(foreign.page, foreignCredentials.email);
    expect(await currentSession(foreign.page)).toBe(foreignId);
    expect(m.sessions.size).toBe(2);
  });

  // Each failed non-self operation needs its own recovery proof. A 200 alone
  // is insufficient: the exact requested mutation must commit after retry.
  for (const operation of ['password', 'bulk', 'individual']) {
    await withModel(browser, async m => {
      const [current, first, second, foreign] = await Promise.all(
        Array.from({ length: 4 }, () => m.client()));
      const credentials = m.credentials(), foreignCredentials = m.credentials('independent');
      for (const c of [current, first, second]) assertAuthenticatedView(await m.login(c), m.email);
      assertAuthenticatedView(await m.login(foreign, foreignCredentials), foreignCredentials.email);
      const [id, firstId, secondId, foreignId] = await Promise.all(
        [current, first, second, foreign].map(c => currentSession(c.page)));
      const cookiesBefore = await Promise.all([current, first, second, foreign].map(c => c.context.cookies(left)));
      const storedBefore = structuredClone([...m.sessions.entries()]);
      const next = 'Changed1-' + randomUUID();
      const path = operation === 'password' ? changePath : operation === 'bulk' ? sessionsPath :
        sessionsPath + '/' + encodeURIComponent(firstId);
      const method = operation === 'password' ? 'POST' : 'DELETE';
      const body = operation === 'password' ? { current_password: credentials.password, new_password: next } : undefined;
      const expected = operation === 'password' ? { ok: true, other_sessions_revoked: 2 } :
        operation === 'bulk' ? { revoked: 2, current_session_preserved: true } :
          { revoked: true, current_session_revoked: false };
      m.fail('manage-write');
      await assertUnavailableWithoutCookie(current, path, method,
        'Account management service unavailable. Please retry.', body);
      expect([...m.sessions.entries()]).toEqual(storedBefore);
      expect(m.credentials()).toEqual(credentials);
      expect(m.credentials('independent')).toEqual(foreignCredentials);
      for (const c of [current, first, second]) await assertAuthMe(c.page, m.email);
      await assertAuthMe(foreign.page, foreignCredentials.email);
      expect(await Promise.all([current, first, second, foreign].map(c => c.context.cookies(left)))).toEqual(cookiesBefore);

      m.fail(false);
      const response = current.page.waitForResponse(r =>
        new URL(r.url()).pathname === path && r.request().method() === method);
      const [result, observed] = await Promise.all([request(current.page, path, method, body), response]);
      expect(result).toEqual({ status: 200, json: expected });
      expect((await observed.headersArray()).some(h => h.name.toLowerCase() === 'set-cookie')).toBe(false);
      const revokedIds = operation === 'individual' ? [firstId] : [firstId, secondId];
      expect([...m.sessions.entries()]).toEqual(storedBefore.filter(([, row]) => !revokedIds.includes(row.id)));
      expect(await Promise.all([current, first, second, foreign].map(c => c.context.cookies(left)))).toEqual(cookiesBefore);
      await assertAuthMe(current.page, m.email);
      expect(await currentSession(current.page)).toBe(id);
      await first.page.reload();
      await assertUnauthenticated(first.page);
      await second.page.reload();
      if (operation === 'individual') {
        await assertAuthMe(second.page, m.email);
        expect(await currentSession(second.page)).toBe(secondId);
      } else {
        await assertUnauthenticated(second.page);
      }
      await assertAuthMe(foreign.page, foreignCredentials.email);
      expect(await currentSession(foreign.page)).toBe(foreignId);
      expect(m.credentials('independent')).toEqual(foreignCredentials);
      if (operation === 'password') {
        const fresh = await m.client();
        await assertRejectedLogin(fresh, left, await m.login(fresh, credentials));
        assertAuthenticatedView(await m.login(fresh, { email: credentials.email, password: next }), m.email);
        await assertAuthMe(fresh.page, m.email);
      } else {
        expect(m.credentials()).toEqual(credentials);
      }
      const foreignFresh = await m.client();
      assertAuthenticatedView(await m.login(foreignFresh, foreignCredentials), foreignCredentials.email);
    });
  }

  await withModel(browser, async m => {
    const c = await m.client();
    assertAuthenticatedView(await m.login(c), m.email);
    const id = await assertFreshSession(c, left, domain, m.email);
    const parent = (await c.context.cookies(left)).find(x => x.name === name);
    // Seed the stale host-only cookie first so it precedes the valid domain
    // cookie in the request. Backend lookup must skip it.
    await c.context.clearCookies();
    const stale = 'stale-' + randomUUID();
    await c.context.addCookies([{ name, value: stale, url: left,
      secure: true, httpOnly: true, sameSite: 'Lax' }]);
    await c.context.addCookies([parent]);
    const lookupRequest = c.page.waitForRequest(req => new URL(req.url()).pathname === '/api/v1/auth/me');
    await assertAuthMe(c.page, m.email);
    const lookupTokens = ((await (await lookupRequest).allHeaders()).cookie ?? '').split(';')
      .map(x => x.trim()).filter(x => x.startsWith(name + '='));
    expect(lookupTokens.length === 2 && lookupTokens[0] === name + '=' + stale &&
      lookupTokens[1] === name + '=' + parent.value, 'stale cookie must precede the valid domain token').toBe(true);
    expect(await currentSession(c.page)).toBe(id);

    // A second *valid* token in the same browser must be revoked too, even
    // if it belongs to a different synthetic identity. Keep an independent
    // context as an observer of that token and one unpresented session.
    const second = await m.client(), independent = await m.client();
    const credentials = m.credentials('independent');
    assertAuthenticatedView(await m.login(second, credentials), credentials.email);
    assertAuthenticatedView(await m.login(independent, credentials), credentials.email);
    const secondCookie = (await second.context.cookies(left)).find(x => x.name === name);
    await c.context.clearCookies();
    // Valid original must be first; second token is a legacy host-only cookie.
    await c.context.addCookies([parent]);
    await c.context.addCookies([{ name, value: secondCookie.value, url: left,
      secure: true, httpOnly: true, sameSite: 'Lax' }]);
    await assertAuthMe(c.page, m.email);
    const before = await c.context.cookies(left);
    expect(before.filter(x => x.name === name)).toHaveLength(2);
    const storedBefore = structuredClone([...m.sessions.entries()]);
    for (const mode of ['lookup', 'delete']) {
      m.fail(mode);
      await assertUnavailableWithoutCookie(c, logoutPath, 'POST', 'Could not log out. Please retry.');
      if (mode === 'lookup') {
        await assertUnavailableWithoutCookie(c, '/api/v1/auth/me', 'GET', 'Session service unavailable. Please retry.');
      } else {
        await assertAuthMe(c.page, m.email);
      }
      expect([...m.sessions.entries()]).toEqual(storedBefore);
      expect(await c.context.cookies(left)).toEqual(before);
      m.fail(false);
      await assertAuthMe(c.page, m.email);
      expect(await currentSession(c.page) === id).toBe(true);
      await assertAuthMe(second.page, credentials.email);
      await assertAuthMe(independent.page, credentials.email);
    }
    const logoutRequest = c.page.waitForRequest(req => new URL(req.url()).pathname === logoutPath);
    await assertLogout(c, left, await request(c.page, logoutPath, 'POST'));
    const sent = ((await (await logoutRequest).allHeaders()).cookie ?? '').split(';').map(x => x.trim());
    expect(sent.includes(name + '=' + parent.value) && sent.includes(name + '=' + secondCookie.value)).toBe(true);
    await assertUnauthenticated(second.page);
    const replay = await m.client();
    await replay.context.addCookies([parent]);
    await assertUnauthenticated(replay.page);
    await assertAuthMe(independent.page, credentials.email);
    expect(m.sessions.size).toBe(1);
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

test('B11 mock expiry cleanup outage and stale snapshot preserve refreshed sessions', async ({ browser }) => {
  await withModel(browser, async m => {
    const old = await m.client(), fresh = await m.client(), mixed = await m.client();
    assertAuthenticatedView(await m.login(old), m.email);
    const oldId = await currentSession(old.page);
    const oldBefore = await old.context.cookies(left);
    const staleCookie = oldBefore.find(x => x.name === name)?.value;
    expect(Boolean(staleCookie)).toBe(true);
    m.advance(90);
    assertAuthenticatedView(await m.login(fresh), m.email);
    const freshId = await currentSession(fresh.page);
    const freshBefore = await fresh.context.cookies(left);
    const domainCookie = freshBefore.find(x => x.name === name);
    // Reproduce a legacy host-only session followed by a valid domain token.
    // A failed expired-row cleanup must not be hidden by fallback to the latter.
    await mixed.context.addCookies([{ name, value: staleCookie, url: left,
      secure: true, httpOnly: true, sameSite: 'Lax' }]);
    await mixed.context.addCookies([domainCookie]);
    const mixedBefore = await mixed.context.cookies(left);
    expect(mixedBefore.filter(x => x.name === name)).toHaveLength(2);

    m.advance(10); // The backend rejects exactly at the expiry boundary.
    const storedBefore = structuredClone([...m.sessions.entries()]);
    const unavailable = 'Session service unavailable. Please retry.';
    m.fail('expiry-cleanup');
    await assertUnavailableWithoutCookie(old, '/api/v1/auth/me', 'GET', unavailable);
    const lookup = mixed.page.waitForRequest(r => new URL(r.url()).pathname === '/api/v1/auth/me');
    await assertUnavailableWithoutCookie(mixed, '/api/v1/auth/me', 'GET', unavailable);
    const header = ((await (await lookup).allHeaders()).cookie ?? '').split(';')
      .map(x => x.trim()).filter(x => x.startsWith(name + '='));
    expect(header.length === 2 && header[0] === name + '=' + staleCookie &&
      header[1] === name + '=' + domainCookie.value,
    'expired cookie must precede the valid domain token').toBe(true);
    // Managed-session authorization and logout must also fail closed. Neither
    // may fall through to the valid domain token or mutate either browser cookie.
    await assertUnavailableWithoutCookie(mixed, sessionsPath, 'GET', unavailable);
    await assertUnavailableWithoutCookie(mixed, logoutPath, 'POST', 'Could not log out. Please retry.');
    expect([...m.sessions.entries()]).toEqual(storedBefore);
    await assertAuthMe(fresh.page, m.email);
    const listed = await request(fresh.page, sessionsPath);
    expect(listed.status).toBe(200);
    expect(listed.json.sessions).toEqual([{ id: freshId, current: true }]);
    expect(listed.json.sessions.some(s => s.id === oldId)).toBe(false);
    expect(await fresh.context.cookies(left)).toEqual(freshBefore);

    // Recovery: the expired row is removed, and only then may lookup fall
    // through to the fresh token. No cookie-clearing response is sent.
    m.fail(false);
    const recoveredResponse = mixed.page.waitForResponse(r =>
      new URL(r.url()).pathname === '/api/v1/auth/me' && r.request().method() === 'GET');
    await assertAuthMe(mixed.page, m.email);
    expect((await (await recoveredResponse).headersArray()).some(h => h.name.toLowerCase() === 'set-cookie')).toBe(false);
    expect(await currentSession(mixed.page)).toBe(freshId);
    expect(await mixed.context.cookies(left)).toEqual(mixedBefore);
    expect(m.sessions.has(staleCookie)).toBe(false);

    // The old token on its own is still rejected; reload cannot resurrect it.
    await assertUnauthenticated(old.page);
    await old.page.reload();
    await assertUnauthenticated(old.page);
    await assertAuthMe(fresh.page, m.email);
    expect(await old.context.cookies(left)).toEqual(oldBefore);
    expect(await fresh.context.cookies(left)).toEqual(freshBefore);
    expect(await currentSession(fresh.page)).toBe(freshId);
    expect([...m.sessions.entries()]).toEqual(storedBefore.filter(([key]) => key !== staleCookie));
  });

  // Observe an expired row, then pause cleanup while a same-token refresh wins.
  // This is model-only storage control, not a deployed refresh endpoint.
  await withModel(browser, async m => {
    const old = await m.client(), observer = await m.client(right), fresh = await m.client();
    assertAuthenticatedView(await m.login(old), m.email);
    const oldId = await currentSession(old.page);
    const oldCookies = await old.context.cookies(left);
    const oldCookie = oldCookies.find(c => c.name === name);
    expect(Boolean(oldCookie)).toBe(true);
    await observer.context.addCookies([oldCookie]);
    const observerCookies = await observer.context.cookies(right);
    m.advance(90);
    assertAuthenticatedView(await m.login(fresh), m.email);
    const freshId = await currentSession(fresh.page);
    const freshCookies = await fresh.context.cookies(left);
    m.advance(10);
    const observedRow = structuredClone(m.sessions.get(oldCookie.value));
    let reached, resume;
    const observed = new Promise(resolve => { reached = resolve; });
    const release = new Promise(resolve => { resume = resolve; });
    m.beforeExpiryCleanup(async (candidate, expiry) => {
      reached({ candidate, expiry });
      await release;
    });
    const response = old.page.waitForResponse(r =>
      new URL(r.url()).pathname === '/api/v1/auth/me' && r.request().method() === 'GET');
    const staleRequest = request(old.page, '/api/v1/auth/me');
    const refreshed = { ...observedRow, expires: observedRow.expires + 100 };
    try {
      const snapshot = await Promise.race([observed, staleRequest.then(() => {
        throw new Error('expected stale expiry cleanup checkpoint before response');
      })]);
      expect(snapshot.candidate === oldCookie.value).toBe(true);
      expect(snapshot.expiry).toBe(observedRow.expires);
      m.sessions.set(oldCookie.value, refreshed);
      await assertAuthMe(observer.page, m.email);
      expect(await currentSession(observer.page)).toBe(oldId);
      await assertAuthMe(fresh.page, m.email);
    } finally {
      resume();
      await staleRequest;
    }
    // The original request saw an expired snapshot, so it is rejected even
    // though its stale cleanup must not delete the newly refreshed row.
    expect(await staleRequest).toEqual({ status: 401, json: { authenticated: false } });
    expect((await (await response).headersArray()).some(h => h.name.toLowerCase() === 'set-cookie')).toBe(false);
    expect(m.sessions.get(oldCookie.value)).toEqual(refreshed);
    expect(m.sessions.size).toBe(2);
    await assertAuthMe(old.page, m.email);
    await assertAuthMe(observer.page, m.email);
    await assertAuthMe(fresh.page, m.email);
    expect(await currentSession(old.page)).toBe(oldId);
    expect(await currentSession(fresh.page)).toBe(freshId);
    expect(await old.context.cookies(left)).toEqual(oldCookies);
    expect(await observer.context.cookies(right)).toEqual(observerCookies);
    expect(await fresh.context.cookies(left)).toEqual(freshCookies);
  });
});

test('B12 mock concurrent logout and revocation cannot resurrect sessions', async ({ browser }) => {
  await withModel(browser, async m => {
    const [a, b, c] = await Promise.all([m.client(), m.client(), m.client()]);
    for (const result of await Promise.all([m.login(a), m.login(b), m.login(c)])) assertAuthenticatedView(result, m.email);
    const [aId, bId] = await Promise.all([currentSession(a.page), currentSession(b.page)]);
    const foreign = await m.client();
    const foreignCredentials = m.credentials('independent');
    assertAuthenticatedView(await m.login(foreign, foreignCredentials), foreignCredentials.email);
    const foreignId = await currentSession(foreign.page);
    const foreignCookies = await foreign.context.cookies(left);
    // The actual backend scopes lookup and revocation to the authenticated email.
    const forbidden = await request(a.page, sessionsPath + '/' + encodeURIComponent(foreignId), 'DELETE');
    expect(forbidden).toEqual({ status: 404, json: { error: 'Active session not found.' } });
    const list = await request(a.page, sessionsPath);
    expect(list.status).toBe(200);
    expect(list.json.sessions.some(s => s.id === foreignId)).toBe(false);
    await assertAuthMe(foreign.page, foreignCredentials.email);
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
    await assertAuthMe(foreign.page, foreignCredentials.email);
    expect(await currentSession(foreign.page)).toBe(foreignId);
    expect(await foreign.context.cookies(left)).toEqual(foreignCookies);
    expect(m.sessions.size).toBe(2);
  });
});
