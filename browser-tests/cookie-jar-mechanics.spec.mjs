import { test, expect } from '@playwright/test';
import { randomUUID } from 'node:crypto';

test('Chromium sends both host-only and parent-domain same-name cookies', async ({ page, context }) => {
  const origin = 'https://tenant.example.test';
  const hostOnlyValue = 'host-only-' + randomUUID();
  const parentDomainValue = 'parent-domain-' + randomUUID();

  await context.addCookies([
    {
      name: 'zillbill_session',
      value: parentDomainValue,
      domain: '.example.test',
      path: '/',
      httpOnly: true,
      secure: true,
      sameSite: 'Lax'
    },
    {
      name: 'zillbill_session',
      value: hostOnlyValue,
      url: origin,
      path: '/',
      httpOnly: true,
      secure: true,
      sameSite: 'Lax'
    }
  ]);

  const stored = (await context.cookies(origin)).filter(cookie => cookie.name === 'zillbill_session');
  expect(stored).toHaveLength(2);
  expect(new Set(stored.map(cookie => cookie.value)).size).toBe(2);
  expect(stored.some(cookie => cookie.domain === 'tenant.example.test')).toBeTruthy();
  expect(stored.some(cookie => cookie.domain === '.example.test')).toBeTruthy();

  let receivedCookieHeader = '';
  await page.route('https://tenant.example.test/**', async route => {
    if (new URL(route.request().url()).pathname === '/probe') {
      receivedCookieHeader = (await route.request().allHeaders()).cookie ?? '';
      await route.fulfill({
        status: receivedCookieHeader.includes(hostOnlyValue) && receivedCookieHeader.includes(parentDomainValue) ? 200 : 400,
        contentType: 'application/json',
        body: JSON.stringify({ authenticated: receivedCookieHeader.includes(parentDomainValue) })
      });
      return;
    }
    await route.fulfill({ status: 200, contentType: 'text/html', body: '<!doctype html><title>cookie fixture</title>' });
  });

  await page.goto(origin + '/');
  const response = await page.evaluate(async () => {
    const result = await fetch('/probe', { credentials: 'include' });
    return { status: result.status, body: await result.json() };
  });
  expect(response.status).toBe(200);
  expect(response.body.authenticated).toBe(true);
  expect(receivedCookieHeader).toContain(hostOnlyValue);
  expect(receivedCookieHeader).toContain(parentDomainValue);
});
