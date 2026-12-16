import { test, expect } from '@playwright/test';
import { randomUUID } from 'node:crypto';

const baseURL = process.env.ZILLBILL_E2E_BASE_URL;
const email = process.env.ZILLBILL_E2E_EMAIL;
const password = process.env.ZILLBILL_E2E_PASSWORD;
const turnstileToken = process.env.ZILLBILL_E2E_TURNSTILE_TOKEN ?? '';
const appIntegrationEnabled = process.env.ZILLBILL_E2E_ENABLED === 'true';

test.describe('real Chromium session cookie lifecycle', () => {
  test.skip(!appIntegrationEnabled,
    'application integration disabled by ZILLBILL_E2E_ENABLED');

  test.beforeAll(() => {
    if (!baseURL || !email || !password) {
      throw new Error('ZILLBILL_E2E_ENABLED=true requires the base URL, email and password Actions secrets.');
    }
    const target = new URL(baseURL);
    const host = target.hostname.toLowerCase();
    if (target.protocol !== 'https:' || !host.startsWith('e2e-') || !host.endsWith('.zillbill.com') || host === 'zillbill.com') {
      throw new Error('ZILLBILL_E2E_BASE_URL must be an isolated HTTPS e2e-*.zillbill.com hostname.');
    }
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
