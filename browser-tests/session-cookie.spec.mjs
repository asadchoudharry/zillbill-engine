import { test, expect } from '@playwright/test';
import { randomUUID } from 'node:crypto';
import { validateEnvironment } from './validate-env.mjs';
import { request, authStatus, assertFreshSession, assertRejectedLogin, assertContinuity, assertAuthenticatedView, assertAuthMe, assertLogout } from './auth-contract.mjs';

const baseURL = process.env.ZILLBILL_E2E_BASE_URL;
const apiURL = process.env.ZILLBILL_E2E_API_URL;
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
    const response = await page.evaluate(async ({ email, password, turnstileToken, apiURL }) => {
      const r = await fetch(new URL('/api/v1/auth/login', apiURL).toString(), {
        method: 'POST',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ email, password, ...(turnstileToken ? { turnstile_token: turnstileToken } : {}) })
      });
      return { status: r.status };
    }, { email, password, turnstileToken, apiURL });
    expect(response.status, 'login must succeed').toBe(200);
    const cookies = await context.cookies(apiURL);
    const requestHost = new URL(baseURL).hostname.toLowerCase();
    const session = cookies.find(cookie => {
      if (cookie.name !== 'zillbill_session') return false;
      const cookieDomain = cookie.domain.replace(/^[.]/, '').toLowerCase();
      return requestHost === cookieDomain || requestHost.endsWith('.' + cookieDomain);
    });
    expect(Boolean(session), 'login must establish the production domain session cookie').toBe(true);
    return session.value;
  }

  async function addHostOnlyDuplicate(context) {
    const staleHostOnlyValue = 'stale-host-only-' + randomUUID();
    await context.addCookies([{
      name: 'zillbill_session',
      value: staleHostOnlyValue,
      url: apiURL,
      httpOnly: true,
      secure: new URL(baseURL).protocol === 'https:',
      sameSite: 'Lax'
    }]);
    const matching = (await context.cookies(apiURL)).filter(c => c.name === 'zillbill_session');
    expect(matching.length, 'browser must retain host-only and parent-domain cookies with the same name').toBe(2);
    expect(new Set(matching.map(cookie => cookie.value)).size,
      'host-only and parent-domain cookies must have distinct values').toBe(2);
    return staleHostOnlyValue;
  }

  test('B04 API logout clears host-only and parent-domain cookie scopes', async ({ page, context }) => {
    await openEngine(page);
    const value = await login(page, context);
    const staleHostOnlyValue = await addHostOnlyDuplicate(context);
    const beforeLogout = await page.evaluate(async apiURL => (await fetch(new URL('/api/v1/auth/me', apiURL).toString(), { credentials: 'include' })).status);
    expect(beforeLogout, 'valid parent-domain cookie must authenticate even alongside stale host-only duplicate').toBe(200);
    const logoutRequestPromise = page.waitForRequest(request =>
      new URL(request.url()).pathname === '/api/v1/auth/logout');
    const logout = await page.evaluate(async apiURL => {
      const r = await fetch(new URL('/api/v1/auth/logout', apiURL).toString(), { method: 'POST', credentials: 'include' });
      return { status: r.status };
    }, apiURL);
    const logoutRequest = await logoutRequestPromise;
    const logoutCookieHeader = (await logoutRequest.allHeaders()).cookie ?? '';
    expect(logout.status, 'logout must succeed').toBe(200);
    expect(logoutCookieHeader.split(';').some(part => part.trim() === 'zillbill_session=' + staleHostOnlyValue), 'expected session cookie must be sent').toBe(true);
    expect(logoutCookieHeader.split(';').some(part => part.trim() === 'zillbill_session=' + value), 'expected session cookie must be sent').toBe(true);
    expect((await context.cookies(apiURL)).filter(c => c.name === 'zillbill_session').length).toBe(0);
    const me = await page.evaluate(async apiURL => (await fetch(new URL('/api/v1/auth/me', apiURL).toString(), { credentials: 'include' })).status, apiURL);
    expect(me).toBe(401);
  });

  test('revoking the current managed session clears both cookie scopes', async ({ page, context }) => {
    await openEngine(page);
    const value = await login(page, context);
    const listed = await page.evaluate(async apiURL => {
      const r = await fetch(new URL('/api/v1/customer/sessions', apiURL).toString(), { credentials: 'include' });
      return { status: r.status, body: await r.json() };
    }, apiURL);
    expect(listed.status).toBe(200);
    const sessions = listed.body.sessions ?? listed.body;
    const current = sessions.find(s => s.current);
    expect(Boolean(current), 'session list must identify the current browser session').toBe(true);
    const staleHostOnlyValue = await addHostOnlyDuplicate(context);
    const beforeRevoke = await page.evaluate(async apiURL => (await fetch(new URL('/api/v1/auth/me', apiURL).toString(), { credentials: 'include' })).status, apiURL);
    expect(beforeRevoke).toBe(200);
    const revokeRequestPromise = page.waitForRequest(request =>
      new URL(request.url()).pathname === '/api/v1/customer/sessions/' + encodeURIComponent(current.id));
    const result = await page.evaluate(async ({ id, apiURL }) => {
      const r = await fetch(new URL('/api/v1/customer/sessions/' + encodeURIComponent(id), apiURL).toString(), {
        method: 'DELETE', credentials: 'include'
      });
      return { status: r.status };
    }, { id: current.id, apiURL });
    const revokeRequest = await revokeRequestPromise;
    const revokeCookieHeader = (await revokeRequest.allHeaders()).cookie ?? '';
    expect(result.status, 'revocation must succeed').toBe(200);
    expect(revokeCookieHeader.split(';').some(part => part.trim() === 'zillbill_session=' + staleHostOnlyValue), 'expected session cookie must be sent').toBe(true);
    expect(revokeCookieHeader.split(';').some(part => part.trim() === 'zillbill_session=' + value), 'expected session cookie must be sent').toBe(true);
    expect((await context.cookies(apiURL)).filter(c => c.name === 'zillbill_session').length).toBe(0);
    const me = await page.evaluate(async apiURL => (await fetch(new URL('/api/v1/auth/me', apiURL).toString(), { credentials: 'include' })).status, apiURL);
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

  async function openDisposablePage(context) {
    const origin = new URL(baseURL).origin;
    const apiOrigin = new URL(apiURL).origin;
    const allowedOrigins = new Set([origin, apiOrigin]);
    const page = await context.newPage();
    // The document is a minimal browser fixture. Only the owner-approved
    // disposable app and API origins are reachable; every other origin aborts.
    await context.route('**/*', async route => {
      const url = new URL(route.request().url());
      if (!allowedOrigins.has(url.origin)) return route.abort();
      if (url.pathname === '/' && route.request().isNavigationRequest()) {
        return route.fulfill({ status: 200, contentType: 'text/html',
          body: '<!doctype html><title>Disposable session acceptance fixture</title>' });
      }
      return route.continue();
    });
    await page.goto(origin + '/');
    return page;
  }

  async function withFreshSessions(browser, count, exercise) {
    const clients = [];
    try {
      for (let i = 0; i < count; i++) {
        const context = await browser.newContext({
          ignoreHTTPSErrors: false, serviceWorkers: 'block'
        });
        const client = { context, page: null };
        clients.push(client);
        const page = await openDisposablePage(context);
        client.page = page;
        const loggedIn = await request(page, '/api/v1/auth/login', 'POST', {
          email, password, ...(turnstileToken ? { turnstile_token: turnstileToken } : {})
        });
        assertAuthenticatedView(loggedIn, email);
        await assertAuthMe(page, email);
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
              await assertLogout({ page, context }, baseURL, result);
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

  test('B01 fresh login creates exactly one correctly scoped session', async ({ browser }) => {
    await withFreshSessions(browser, 1, async ([client]) => {
      expect(await assertFreshSession(client, baseURL, '.zillbill.com', email) === client.id).toBe(true);
    });
  });

  test('B02 invalid login rejects without creating a session', async ({ browser }) => {
    await withFreshSessions(browser, 1, async ([observer]) => {
      const context = await browser.newContext({ ignoreHTTPSErrors: false, serviceWorkers: 'block' });
      let page;
      try {
        page = await openDisposablePage(context);
        const result = await request(page, '/api/v1/auth/login', 'POST', {
          email, password: 'Invalid-' + randomUUID(), ...(turnstileToken ? { turnstile_token: turnstileToken } : {})
        });
        await assertRejectedLogin({ page, context }, baseURL, result);
        await assertAuthMe(observer.page, email);
        await assertOwnedSessions(observer.page, [observer.id]);
      } finally {
        try {
          if (page) {
            const status = await authStatus(page);
            if (status === 200) {
              const result = await request(page, '/api/v1/auth/logout', 'POST');
              await assertLogout({ page, context }, baseURL, result);
            } else {
              expect(status, 'invalid-login context must be unauthenticated before cleanup').toBe(401);
            }
          }
        } finally { await context.close(); }
      }
    });
  });

  test('B03 session survives reload and second tab', async ({ browser }) => {
    await withFreshSessions(browser, 1, async ([client]) => {
      await assertContinuity(client, client.id, new URL(baseURL).origin, email);
      await assertOwnedSessions(client.page, [client.id]);
    });
  });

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


  test('B08 password change preserves current session and rejects old credentials', async ({ browser }) => {
    await withFreshSessions(browser, 1, async ([primary]) => {
      const originalPassword = password;
      const changedPassword = 'ZbTest-' + randomUUID() + '9';
      let passwordChanged = false;
      let activePassword = originalPassword;
      const secondaryContexts = [];

      const closeDisposableContext = async (context, page) => {
        try {
          if (page && !page.isClosed()) {
            const status = await authStatus(page);
            if (status === 200) {
              const result = await request(page, '/api/v1/auth/logout', 'POST');
              await assertLogout({ page, context }, baseURL, result);
            } else {
              expect(status, 'secondary disposable context must be unauthenticated at cleanup').toBe(401);
              await assertSessionCookiesCleared(context, baseURL);
            }
          }
        } finally {
          await context.clearCookies();
          expect((await context.cookies()).filter(cookie => cookie.name === 'zillbill_session')).toHaveLength(0);
          await context.close();
        }
      };

      try {
        const changed = await request(primary.page, '/api/v1/customer/password/change', 'POST', {
          current_password: originalPassword,
          new_password: changedPassword
        });
        expect(changed.status).toBe(200);
        expect(changed.json?.ok).toBe(true);
        passwordChanged = true;
        activePassword = changedPassword;
        expect(await authStatus(primary.page)).toBe(200);
        await assertAuthMe(primary.page, email);
        expect(await currentId(primary.page)).toBe(primary.id);

        const oldContext = await browser.newContext({ ignoreHTTPSErrors: false, serviceWorkers: 'block' });
        secondaryContexts.push(oldContext);
        const oldPage = await openDisposablePage(oldContext);
        const oldLogin = await request(oldPage, '/api/v1/auth/login', 'POST', {
          email, password: originalPassword,
          ...(turnstileToken ? { turnstile_token: turnstileToken } : {})
        });
        await assertRejectedLogin({ page: oldPage, context: oldContext }, baseURL, oldLogin);
        await assertOwnedSessions(primary.page, [primary.id]);

        const newContext = await browser.newContext({ ignoreHTTPSErrors: false, serviceWorkers: 'block' });
        secondaryContexts.push(newContext);
        const newPage = await openDisposablePage(newContext);
        const newLogin = await request(newPage, '/api/v1/auth/login', 'POST', {
          email, password: changedPassword,
          ...(turnstileToken ? { turnstile_token: turnstileToken } : {})
        });
        assertAuthenticatedView(newLogin, email);
        await assertAuthMe(newPage, email);
        const newSession = await currentId(newPage);
        expect(newSession).not.toBe(primary.id);
        await assertOwnedSessions(primary.page, [primary.id, newSession]);
        const newLogout = await request(newPage, '/api/v1/auth/logout', 'POST');
        await assertLogout({ page: newPage, context: newContext }, baseURL, newLogout);
        await assertOwnedSessions(primary.page, [primary.id]);

        const restored = await request(primary.page, '/api/v1/customer/password/change', 'POST', {
          current_password: changedPassword,
          new_password: originalPassword
        });
        expect(restored.status).toBe(200);
        expect(restored.json?.ok).toBe(true);
        passwordChanged = false;
        activePassword = originalPassword;
        expect(await authStatus(primary.page)).toBe(200);
        await assertAuthMe(primary.page, email);
      } finally {
        let restoreError = null;
        if (passwordChanged) {
          try {
            const status = await authStatus(primary.page);
            if (status !== 200) throw new Error('B08 cleanup could not authenticate the primary session');
            const restored = await request(primary.page, '/api/v1/customer/password/change', 'POST', {
              current_password: activePassword,
              new_password: originalPassword
            });
            expect(restored.status, 'B08 cleanup must restore the disposable account password').toBe(200);
            passwordChanged = false;
          } catch (error) {
            restoreError = error;
          }
        }
        const cleanup = await Promise.allSettled(secondaryContexts.map(async context => {
          const page = context.pages()[0];
          await closeDisposableContext(context, page);
        }));
        const cleanupFailed = cleanup.some(result => result.status !== 'fulfilled');
        if (restoreError) {
          throw new Error('B08 password restoration failed; secondary contexts were still closed. Owner intervention required.');
        }
        expect(cleanupFailed, 'B08 secondary browser contexts and sessions must be cleaned up').toBe(false);
      }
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
