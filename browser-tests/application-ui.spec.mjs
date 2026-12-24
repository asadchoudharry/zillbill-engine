import { test, expect } from '@playwright/test';
import { randomUUID } from 'node:crypto';
import { validateEnvironment, validateUiSelectors } from './validate-env.mjs';
import { request, authStatus, assertAuthenticatedView, assertAuthMe, assertLogout, assertSessionCookiesCleared } from './auth-contract.mjs';

const baseURL = process.env.ZILLBILL_E2E_BASE_URL;
const apiURL = process.env.ZILLBILL_E2E_API_URL;
const siblingURL = process.env.ZILLBILL_E2E_SIBLING_URL;
const email = process.env.ZILLBILL_E2E_EMAIL;
const password = process.env.ZILLBILL_E2E_PASSWORD;
const enabled = process.env.ZILLBILL_E2E_ENABLED === 'true';

// The engine repository does not own the customer-facing DOM. The owner supplies
// stable selectors from the deployed UI; no guessed CSS selectors or mock DOM.
const ui = {
  email: process.env.ZILLBILL_E2E_UI_EMAIL_SELECTOR,
  password: process.env.ZILLBILL_E2E_UI_PASSWORD_SELECTOR,
  submit: process.env.ZILLBILL_E2E_UI_SUBMIT_SELECTOR,
  authenticated: process.env.ZILLBILL_E2E_UI_AUTHENTICATED_SELECTOR,
  identity: process.env.ZILLBILL_E2E_UI_IDENTITY_SELECTOR,
  error: process.env.ZILLBILL_E2E_UI_ERROR_SELECTOR
};

test.use({ trace: 'off', ignoreHTTPSErrors: false });
test.describe('B01-B03 real authenticated application UI', () => {
  test.skip(!enabled, 'application integration disabled by ZILLBILL_E2E_ENABLED');

  test.beforeAll(() => { validateEnvironment(); validateUiSelectors(); });

  async function openApp(page) {
    const response = await page.goto(new URL('/', baseURL).toString());
    expect(response && response.ok(), 'application root must load over verified HTTPS').toBeTruthy();
  }

  async function loginThroughUI(page, userEmail, userPassword) {
    await page.locator(ui.email).fill(userEmail);
    await page.locator(ui.password).fill(userPassword);
    await page.locator(ui.submit).click();
  }

  async function expectAuthenticatedUI(page) {
    await expect(page.locator(ui.authenticated)).toBeVisible();
    await expect(page.locator(ui.identity)).toContainText(email, { ignoreCase: true });
    await assertAuthMe(page, email);
  }

  async function cleanup(page, context) {
    const status = await authStatus(page);
    if (status === 200) {
      const result = await request(page, '/api/v1/auth/logout', 'POST');
      await assertLogout({ page, context }, baseURL, result);
    } else {
      expect(status, 'cleanup must end unauthenticated').toBe(401);
      await assertSessionCookiesCleared(context, baseURL);
    }
  }

  test('B01 real UI login establishes authenticated landing and one session', async ({ page, context }) => {
    await openApp(page);
    try {
      await loginThroughUI(page, email, password);
      await expectAuthenticatedUI(page);
      const sessions = await request(page, '/api/v1/customer/sessions');
      expect(sessions.status).toBe(200);
      const rows = sessions.json?.sessions ?? [];
      expect(rows.filter(row => row.current === true)).toHaveLength(1);
      expect(rows.length).toBe(1);
      const cookie = (await context.cookies(baseURL)).filter(row => row.name === 'zillbill_session');
      expect(cookie).toHaveLength(1);
      expect(cookie[0].secure).toBe(true);
      expect(cookie[0].httpOnly).toBe(true);
      expect(cookie[0].sameSite).toBe('Lax');
    } finally {
      await cleanup(page, context);
    }
  });

  test('B02 real UI invalid credentials show generic rejection and no authenticated identity', async ({ page, context }) => {
    await openApp(page);
    try {
      const before = await request(page, '/api/v1/customer/sessions');
      expect(before.status).toBe(401);
      await loginThroughUI(page, email, 'Invalid-' + randomUUID());
      await expect(page.locator(ui.error)).toBeVisible();
      await expect(page.locator(ui.error)).not.toContainText(email, { ignoreCase: true });
      await expect(page.locator(ui.authenticated)).toHaveCount(0);
      expect(await authStatus(page)).toBe(401);
      expect((await context.cookies(baseURL)).filter(row => row.name === 'zillbill_session')).toHaveLength(0);
      const after = await request(page, '/api/v1/customer/sessions');
      expect(after.status).toBe(401);
    } finally {
      await cleanup(page, context);
    }
  });

  test('B05 real UI duplicate cookie lookup remains deterministic', async ({ page, context }) => {
    await openApp(page);
    try {
      await loginThroughUI(page, email, password);
      await expectAuthenticatedUI(page);
      const valid = (await context.cookies(baseURL)).find(row => row.name === 'zillbill_session');
      expect(valid).toBeTruthy();
      await context.addCookies([{ name: 'zillbill_session', value: 'synthetic-stale-' + randomUUID(),
        url: baseURL, httpOnly: true, secure: true, sameSite: 'Lax' }]);
      const duplicates = (await context.cookies(baseURL)).filter(row => row.name === 'zillbill_session');
      expect(duplicates).toHaveLength(2);
      const me = await request(page, '/api/v1/auth/me');
      assertAuthenticatedView(me, email);
      const cookieHeader = await page.evaluate(async apiURL => {
        const response = await fetch(new URL('/api/v1/auth/me', apiURL).toString(), { credentials: 'include' });
        return { status: response.status };
      }, apiURL);
      expect(cookieHeader.status).toBe(200);
    } finally {
      await cleanup(page, context);
    }
  });

  test('B10 real UI sibling origin shares domain session and logout invalidates both origins', async ({ browser }) => {
    const first = await browser.newContext({ ignoreHTTPSErrors: false, serviceWorkers: 'block' });
    const second = await browser.newContext({ ignoreHTTPSErrors: false, serviceWorkers: 'block' });
    try {
      const a = await first.newPage();
      const b = await second.newPage();
      const response = await a.goto(new URL('/', baseURL).toString());
      expect(response?.ok()).toBeTruthy();
      await loginThroughUI(a, email, password);
      await expectAuthenticatedUI(a);
      const cookie = (await first.cookies(baseURL)).find(row => row.name === 'zillbill_session');
      expect(cookie?.domain).toBe('.zillbill.com');
      await second.addCookies([cookie]);
      const sibling = await b.goto(new URL('/', siblingURL).toString());
      expect(sibling?.ok()).toBeTruthy();
      await assertAuthMe(b, email);
      const logout = await request(b, '/api/v1/auth/logout', 'POST');
      expect(logout.status).toBe(200);
      expect(await authStatus(b)).toBe(401);
      await first.addCookies(await second.cookies(siblingURL));
      expect(await authStatus(a)).toBe(401);
    } finally {
      try {
        for (const context of [first, second]) {
          const page = context.pages()[0];
          if (page && !page.isClosed()) {
            const status = await authStatus(page);
            if (status === 200) {
              const result = await request(page, '/api/v1/auth/logout', 'POST');
              expect(result.status).toBe(200, 'B10 cleanup logout must succeed');
              expect(await authStatus(page)).toBe(401, 'B10 cleanup must revoke the shared session');
            } else {
              expect(status).toBe(401, 'B10 cleanup must leave each origin unauthenticated');
            }
          }
          await context.clearCookies();
          expect((await context.cookies()).filter(cookie => cookie.name === 'zillbill_session')).toHaveLength(0);
        }
      } finally {
        await Promise.all([first.close(), second.close()]);
      }
    }
  });

  test('B12 real UI concurrent independent sessions remain isolated through logout', async ({ browser }) => {
    const contexts = await Promise.all([browser.newContext({ ignoreHTTPSErrors: false }), browser.newContext({ ignoreHTTPSErrors: false })]);
    let pages = [];
    try {
      pages = await Promise.all(contexts.map(context => context.newPage()));
      await Promise.all(pages.map(async page => {
        await openApp(page);
        await loginThroughUI(page, email, password);
        await expectAuthenticatedUI(page);
      }));
      const ids = await Promise.all(pages.map(async page => {
        const result = await request(page, '/api/v1/customer/sessions');
        expect(result.status).toBe(200);
        return (result.json?.sessions ?? []).find(row => row.current === true)?.id;
      }));
      expect(ids[0]).toBeTruthy();
      expect(ids[1]).toBeTruthy();
      expect(ids[0]).not.toBe(ids[1]);
      const logout = await request(pages[0], '/api/v1/auth/logout', 'POST');
      expect(logout.status).toBe(200);
      expect(await authStatus(pages[0])).toBe(401);
      expect(await authStatus(pages[1])).toBe(200);
      const surviving = await request(pages[1], '/api/v1/customer/sessions');
      expect((surviving.json?.sessions ?? []).some(row => row.id === ids[1] && row.current)).toBe(true);
      const finalLogout = await request(pages[1], '/api/v1/auth/logout', 'POST');
      expect(finalLogout.status).toBe(200);
      expect(await authStatus(pages[1])).toBe(401);
    } finally {
      try {
        for (const [index, context] of contexts.entries()) {
          const page = pages[index];
          if (page && !page.isClosed()) {
            const status = await authStatus(page);
            if (status === 200) {
              const result = await request(page, '/api/v1/auth/logout', 'POST');
              expect(result.status).toBe(200, 'B12 cleanup logout must succeed');
              expect(await authStatus(page)).toBe(401, 'B12 cleanup must invalidate its session');
            } else {
              expect(status).toBe(401, 'B12 cleanup must leave every context unauthenticated');
            }
          }
          await context.clearCookies();
          expect((await context.cookies()).filter(cookie => cookie.name === 'zillbill_session')).toHaveLength(0);
        }
      } finally {
        await Promise.all(contexts.map(context => context.close()));
      }
    }
  });

  test('B03 real UI session survives reload and a second tab', async ({ page, context }) => {
    await openApp(page);
    try {
      await loginThroughUI(page, email, password);
      await expectAuthenticatedUI(page);
      const before = await request(page, '/api/v1/customer/sessions');
      expect(before.status).toBe(200);
      const current = (before.json?.sessions ?? []).filter(row => row.current === true);
      expect(current).toHaveLength(1);
      await page.reload();
      await expectAuthenticatedUI(page);
      const second = await context.newPage();
      await openApp(second);
      await expectAuthenticatedUI(second);
      const after = await request(second, '/api/v1/customer/sessions');
      expect(after.status).toBe(200);
      expect((after.json?.sessions ?? []).filter(row => row.current === true).map(row => row.id))
        .toEqual(current.map(row => row.id));
      await second.close();
    } finally {
      await cleanup(page, context);
    }
  });
});
