import { test, expect } from '@playwright/test';
import { randomUUID } from 'node:crypto';
import { validateEnvironment } from './validate-env.mjs';

const baseURL = process.env.ZILLBILL_E2E_BASE_URL;
const email = process.env.ZILLBILL_E2E_EMAIL;
const password = process.env.ZILLBILL_E2E_PASSWORD;
const turnstileToken = process.env.ZILLBILL_E2E_TURNSTILE_TOKEN ?? '';
const appIntegrationEnabled = process.env.ZILLBILL_E2E_ENABLED === 'true';

// Application credentials must not be captured in traces; mechanics remains traced.
test.use({ trace: 'off', ignoreHTTPSErrors: false });

test.describe('real Chromium session cookie lifecycle', () => {
  test.skip(!appIntegrationEnabled,
    'application integration disabled by ZILLBILL_E2E_ENABLED');

  test.beforeAll(() => {
    validateEnvironment();
  });

  async function openEngine(page) {
    const response = await page.goto(new URL('/', baseURL).toString());
    expect(response && response.ok()).toBeTruthy();
  }

  async function login(page, context) {
    const response = await page.evaluate(async ({ email, password, turnstileToken }) => {
      const r = await fetch('/api/v1/auth/login', {
        method: 'POST',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ email, password, ...(turnstileToken ? { turnstile_token: turnstileToken } : {}) })
      });
      return { status: r.status, body: await r.text() };
    }, { email, password, turnstileToken });
    expect(response.status, response.body).toBe(200);
    const cookies = await context.cookies(baseURL);
    const requestHost = new URL(baseURL).hostname.toLowerCase();
    const session = cookies.find(cookie => {
      if (cookie.name !== 'zillbill_session') return false;
      const cookieDomain = cookie.domain.replace(/^[.]/, '').toLowerCase();
      return requestHost === cookieDomain || requestHost.endsWith('.' + cookieDomain);
    });
    expect(session, 'login must establish the production domain session cookie').toBeTruthy();
    return session.value;
  }

  async function addHostOnlyDuplicate(context) {
    const staleHostOnlyValue = 'stale-host-only-' + randomUUID();
    await context.addCookies([{
      name: 'zillbill_session',
      value: staleHostOnlyValue,
      url: baseURL,
      httpOnly: true,
      secure: new URL(baseURL).protocol === 'https:',
      sameSite: 'Lax'
    }]);
    const matching = (await context.cookies(baseURL)).filter(c => c.name === 'zillbill_session');
    expect(matching.length, 'browser must retain host-only and parent-domain cookies with the same name').toBe(2);
    expect(new Set(matching.map(cookie => cookie.value)).size,
      'host-only and parent-domain cookies must have distinct values').toBe(2);
    return staleHostOnlyValue;
  }

  test('logout sends duplicate cookies and clears host-only plus parent-domain entries', async ({ page, context }) => {
    await openEngine(page);
    const value = await login(page, context);
    const staleHostOnlyValue = await addHostOnlyDuplicate(context);
    const beforeLogout = await page.evaluate(async () => (await fetch('/api/v1/auth/me', { credentials: 'include' })).status);
    expect(beforeLogout, 'valid parent-domain cookie must authenticate even alongside stale host-only duplicate').toBe(200);
    const logoutRequestPromise = page.waitForRequest(request =>
      new URL(request.url()).pathname === '/api/v1/auth/logout');
    const logout = await page.evaluate(async () => {
      const r = await fetch('/api/v1/auth/logout', { method: 'POST', credentials: 'include' });
      return { status: r.status, body: await r.text() };
    });
    const logoutRequest = await logoutRequestPromise;
    const logoutCookieHeader = (await logoutRequest.allHeaders()).cookie ?? '';
    expect(logout.status, logout.body).toBe(200);
    expect(logoutCookieHeader).toContain(staleHostOnlyValue);
    expect(logoutCookieHeader).toContain(value);
    expect((await context.cookies(baseURL)).filter(c => c.name === 'zillbill_session')).toHaveLength(0);
    const me = await page.evaluate(async () => (await fetch('/api/v1/auth/me', { credentials: 'include' })).status);
    expect(me).toBe(401);
  });

  test('revoking the current managed session clears both cookie scopes', async ({ page, context }) => {
    await openEngine(page);
    const value = await login(page, context);
    const listed = await page.evaluate(async () => {
      const r = await fetch('/api/v1/customer/sessions', { credentials: 'include' });
      return { status: r.status, body: await r.json() };
    });
    expect(listed.status).toBe(200);
    const sessions = listed.body.sessions ?? listed.body;
    const current = sessions.find(s => s.current);
    expect(current, 'session list must identify the current browser session').toBeTruthy();
    const staleHostOnlyValue = await addHostOnlyDuplicate(context);
    const beforeRevoke = await page.evaluate(async () => (await fetch('/api/v1/auth/me', { credentials: 'include' })).status);
    expect(beforeRevoke).toBe(200);
    const revokeRequestPromise = page.waitForRequest(request =>
      new URL(request.url()).pathname === '/api/v1/customer/sessions/' + encodeURIComponent(current.id));
    const result = await page.evaluate(async id => {
      const r = await fetch('/api/v1/customer/sessions/' + encodeURIComponent(id), {
        method: 'DELETE', credentials: 'include'
      });
      return { status: r.status, body: await r.text() };
    }, current.id);
    const revokeRequest = await revokeRequestPromise;
    const revokeCookieHeader = (await revokeRequest.allHeaders()).cookie ?? '';
    expect(result.status, result.body).toBe(200);
    expect(revokeCookieHeader).toContain(staleHostOnlyValue);
    expect(revokeCookieHeader).toContain(value);
    expect((await context.cookies(baseURL)).filter(c => c.name === 'zillbill_session')).toHaveLength(0);
    const me = await page.evaluate(async () => (await fetch('/api/v1/auth/me', { credentials: 'include' })).status);
    expect(me).toBe(401);
  });
});


// B06/B07 exercise only fresh sessions belonging to the dedicated disposable
// account. Never use these checks on production data or a live customer.
test.describe('independent managed-session lifecycle', () => {
  test.skip(!appIntegrationEnabled, 'application integration disabled by ZILLBILL_E2E_ENABLED');

  test.beforeAll(() => {
    validateEnvironment();
  });

  async function request(page, pathname, method = 'GET', body) {
    return page.evaluate(async ({ pathname, method, body }) => {
      const response = await fetch(pathname, {
        method, credentials: 'include', redirect: 'error', cache: 'no-store',
        ...(body === undefined ? {} : {
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(body)
        })
      });
      let json = null;
      if (response.headers.get('content-type')?.includes('application/json')) {
        json = await response.json();
      }
      return { status: response.status, json };
    }, { pathname, method, body });
  }

  async function authStatus(page) {
    return (await request(page, '/api/v1/auth/me')).status;
  }

  async function listSessions(page) {
    const result = await request(page, '/api/v1/customer/sessions');
    expect(result.status, 'managed-session list must succeed').toBe(200);
    expect(Array.isArray(result.json?.sessions)).toBe(true);
    return result.json.sessions;
  }

  async function currentId(page) {
    const current = (await listSessions(page)).filter(s => s.current === true);
    expect(current.length, 'exactly one current session').toBe(1);
    expect(typeof current[0].id === 'string' && current[0].id.length > 0).toBe(true);
    return current[0].id;
  }

  async function assertOwnedSessions(page, ids) {
    const sessions = await listSessions(page);
    const expected = new Set(ids);
    const actual = new Set(sessions.map(s => s.id));
    // Fail closed before any revocation if unexpected pre-existing sessions
    // exist. Do not print session identifiers in assertion failures.
    expect(expected.size === ids.length && actual.size === sessions.length &&
      actual.size === expected.size && [...actual].every(id => expected.has(id)),
    'disposable account must contain exactly the sessions created by this test').toBe(true);
  }

  async function withFreshSessions(browser, count, exercise) {
    const origin = new URL(baseURL).origin;
    const clients = [];
    try {
      for (let i = 0; i < count; i++) {
        const context = await browser.newContext({
          ignoreHTTPSErrors: false, serviceWorkers: 'block'
        });
        const client = { context, page: null };
        clients.push(client);
        const page = await context.newPage();
        client.page = page;
        // The document is a minimal browser fixture; authentication and
        // managed-session requests still go to the real disposable backend.
        // No application scripts or third-party origins are loaded.
        await context.route('**/*', async route => {
          const url = new URL(route.request().url());
          if (url.origin !== origin) return route.abort();
          if (url.pathname === '/' && route.request().isNavigationRequest()) {
            return route.fulfill({ status: 200, contentType: 'text/html',
              body: '<!doctype html><title>Disposable session acceptance fixture</title>' });
          }
          return route.continue();
        });
        await page.goto(origin + '/');
        const loggedIn = await request(page, '/api/v1/auth/login', 'POST', {
          email, password, ...(turnstileToken ? { turnstile_token: turnstileToken } : {})
        });
        expect(loggedIn.status, 'disposable login must succeed').toBe(200);
        expect(await authStatus(page)).toBe(200);
        client.id = await currentId(page);
      }
      const ids = clients.map(client => client.id);
      for (const client of clients) await assertOwnedSessions(client.page, ids);
      await exercise(clients);
    } finally {
      const cleanup = await Promise.allSettled(clients.map(async ({ context, page }) => {
        try {
          if (page) {
            const status = await authStatus(page);
            if (status === 200) {
              const result = await request(page, '/api/v1/auth/logout', 'POST');
              if (result.status !== 200) throw new Error('Disposable session logout failed');
            } else if (status !== 401) {
              throw new Error('Disposable session cleanup could not determine authentication state');
            }
          }
        } finally {
          await context.close();
        }
      }));
      expect(cleanup.every(result => result.status === 'fulfilled'),
        'all disposable browser contexts must close and authenticated sessions must log out').toBe(true);
    }
  }

  test('B06 individual revocation invalidates only the selected browser session', async ({ browser }) => {
    await withFreshSessions(browser, 2, async ([current, other]) => {
      const result = await request(current.page,
        '/api/v1/customer/sessions/' + encodeURIComponent(other.id), 'DELETE');
      expect(result.status).toBe(200);
      expect(result.json?.revoked === true && result.json?.current_session_revoked === false).toBe(true);
      expect(await authStatus(other.page)).toBe(401);
      expect(await authStatus(current.page)).toBe(200);
      await assertOwnedSessions(current.page, [current.id]);
      expect(await currentId(current.page) === current.id).toBe(true);
    });
  });

  test('B07 bulk revocation preserves the current browser and invalidates both other sessions', async ({ browser }) => {
    await withFreshSessions(browser, 3, async ([current, otherA, otherB]) => {
      const result = await request(current.page, '/api/v1/customer/sessions', 'DELETE');
      expect(result.status).toBe(200);
      expect(result.json?.revoked).toBe(2);
      expect(result.json?.current_session_preserved).toBe(true);
      expect(await authStatus(otherA.page)).toBe(401);
      expect(await authStatus(otherB.page)).toBe(401);
      expect(await authStatus(current.page)).toBe(200);
      await assertOwnedSessions(current.page, [current.id]);
      expect(await currentId(current.page) === current.id).toBe(true);
    });
  });
});
