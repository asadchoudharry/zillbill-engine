import { test, expect } from '@playwright/test';

const baseURL = process.env.ZILLBILL_E2E_BASE_URL;
const email = process.env.ZILLBILL_E2E_EMAIL;
const password = process.env.ZILLBILL_E2E_PASSWORD;

test.describe('real Chromium session cookie lifecycle', () => {
  test.skip(!baseURL || !email || !password,
    'requires disposable ZILLBILL_E2E_BASE_URL / EMAIL / PASSWORD credentials');

  async function openEngine(page) {
    const response = await page.goto(new URL('/healthz', baseURL).toString());
    expect(response && response.ok()).toBeTruthy();
  }

  async function login(page, context) {
    const response = await page.evaluate(async ({ email, password }) => {
      const r = await fetch('/api/v1/auth/login', {
        method: 'POST',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ email, password })
      });
      return { status: r.status, body: await r.text() };
    }, { email, password });
    expect(response.status, response.body).toBe(200);
    const cookies = await context.cookies(baseURL);
    const session = cookies.find(c => c.name === 'zillbill_session' && c.domain.replace(/^\./, '') === new URL(baseURL).hostname);
    expect(session, 'login must establish the production domain session cookie').toBeTruthy();
    return session.value;
  }

  async function addHostOnlyDuplicate(context, value) {
    await context.addCookies([{
      name: 'zillbill_session',
      value,
      url: baseURL,
      path: '/',
      httpOnly: true,
      secure: new URL(baseURL).protocol === 'https:',
      sameSite: 'Lax'
    }]);
    const matching = (await context.cookies(baseURL)).filter(c => c.name === 'zillbill_session');
    expect(matching.length, 'browser must retain host-only and parent-domain cookies with the same name').toBe(2);
  }

  test('logout sends duplicate cookies and clears host-only plus parent-domain entries', async ({ page, context }) => {
    await openEngine(page);
    const value = await login(page, context);
    await addHostOnlyDuplicate(context, value);
    const logout = await page.evaluate(async () => {
      const r = await fetch('/api/v1/auth/logout', { method: 'POST', credentials: 'include' });
      return { status: r.status, body: await r.text() };
    });
    expect(logout.status, logout.body).toBe(200);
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
    await addHostOnlyDuplicate(context, value);
    const result = await page.evaluate(async id => {
      const r = await fetch('/api/v1/customer/sessions/' + encodeURIComponent(id), {
        method: 'DELETE', credentials: 'include'
      });
      return { status: r.status, body: await r.text() };
    }, current.id);
    expect(result.status, result.body).toBe(200);
    expect((await context.cookies(baseURL)).filter(c => c.name === 'zillbill_session')).toHaveLength(0);
    const me = await page.evaluate(async () => (await fetch('/api/v1/auth/me', { credentials: 'include' })).status);
    expect(me).toBe(401);
  });
});
