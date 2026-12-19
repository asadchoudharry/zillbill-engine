import { test, expect } from '@playwright/test';
import { randomUUID } from 'node:crypto';

const left = 'https://left.cookie-fixture.test';
const right = 'https://right.cookie-fixture.test';
const outside = 'https://outside.other-fixture.test';
const allowed = new Set([left, right, outside]);
const parentName = 'fixture_domain';
const hostName = 'fixture_host';
const parentDomain = '.cookie-fixture.test';

// Hermetic supporting evidence only. All requests are fulfilled or aborted;
// none can reach DNS, a deployed application, or a real account.
async function fixtureContext(browser) {
  const context = await browser.newContext({ serviceWorkers: 'block', ignoreHTTPSErrors: false });
  try {
    await context.route('**/*', async route => {
      const request = route.request();
      const url = new URL(request.url());
      if (!allowed.has(url.origin)) return route.abort();
      if (url.pathname === '/probe' && request.method() === 'GET') {
        const header = (await request.allHeaders()).cookie ?? '';
        const names = new Set(header.split(';').map(part => part.trim().split('=')[0]));
        return route.fulfill({
          status: 200, contentType: 'application/json',
          body: JSON.stringify({ parent: names.has(parentName), host: names.has(hostName) })
        });
      }
      if (url.pathname === '/clear-domain' && request.method() === 'POST' &&
          (url.origin === left || url.origin === right)) {
        return route.fulfill({
          status: 200, contentType: 'application/json',
          headers: { 'set-cookie': parentName + '=; Domain=' + parentDomain +
            '; Path=/; Max-Age=0; Secure; HttpOnly; SameSite=Lax' },
          body: '{}'
        });
      }
      if (url.pathname === '/' && request.isNavigationRequest()) {
        return route.fulfill({ status: 200, contentType: 'text/html',
          body: '<!doctype html><title>Hermetic cookie fixture</title>' });
      }
      return route.abort();
    });
    return context;
  } catch (error) {
    await context.close();
    throw error;
  }
}

async function open(context, origin) {
  const page = await context.newPage();
  const response = await page.goto(origin + '/');
  expect(response?.status()).toBe(200);
  return page;
}

function parentCookie(expires) {
  return {
    name: parentName, value: randomUUID(), domain: parentDomain, path: '/',
    httpOnly: true, secure: true, sameSite: 'Lax',
    ...(expires === undefined ? {} : { expires })
  };
}

async function probe(page) {
  return page.evaluate(async () => {
    const response = await fetch('/probe', { credentials: 'include', cache: 'no-store', redirect: 'error' });
    if (!response.ok) throw new Error('Synthetic fixture probe failed');
    return response.json();
  });
}

async function clearDomain(page) {
  const status = await page.evaluate(async () => (await fetch('/clear-domain', {
    method: 'POST', credentials: 'include', redirect: 'error'
  })).status);
  expect(status).toBe(200);
}

test('B10 fixture isolates host-only cookies and shares parent-domain scope', async ({ browser }) => {
  const context = await fixtureContext(browser);
  try {
    await context.addCookies([
      parentCookie(),
      { name: hostName, value: randomUUID(), url: left, httpOnly: true, secure: true, sameSite: 'Lax' }
    ]);
    const [a, b, c] = await Promise.all([open(context, left), open(context, right), open(context, outside)]);
    expect(await probe(a)).toEqual({ parent: true, host: true });
    expect(await probe(b)).toEqual({ parent: true, host: false });
    expect(await probe(c)).toEqual({ parent: false, host: false });
    const attributes = (await context.cookies(left)).find(cookie => cookie.name === parentName);
    expect(Boolean(attributes?.httpOnly && attributes?.secure &&
      attributes?.sameSite === 'Lax' && attributes?.path === '/' &&
      attributes?.domain === parentDomain)).toBe(true);
    // A response clearing the domain cookie must affect both sister origins.
    await clearDomain(b);
    expect(await probe(a)).toEqual({ parent: false, host: true });
    expect(await probe(b)).toEqual({ parent: false, host: false });
    expect(await probe(c)).toEqual({ parent: false, host: false });
  } finally {
    await context.close();
  }
});

test('B11 fixture expires a short-lived cookie without touching a fresh context', async ({ browser }) => {
  const contexts = [];
  try {
    const former = await fixtureContext(browser); contexts.push(former);
    const fresh = await fixtureContext(browser); contexts.push(fresh);
    const [oldPage, newPage] = await Promise.all([open(former, left), open(fresh, left)]);
    // Browser wall-clock expiry only; this is not a server TTL/cleanup test.
    const now = Math.floor(Date.now() / 1000);
    await Promise.all([former.addCookies([parentCookie(now + 5)]),
      fresh.addCookies([parentCookie(now + 120)])]);
    expect(await probe(oldPage)).toEqual({ parent: true, host: false });
    expect(await probe(newPage)).toEqual({ parent: true, host: false });
    await expect.poll(async () => (await probe(oldPage)).parent, {
      timeout: 12000, intervals: [200, 500, 1000]
    }).toBe(false);
    expect((await former.cookies(left)).some(cookie => cookie.name === parentName)).toBe(false);
    expect(await probe(newPage)).toEqual({ parent: true, host: false });
  } finally {
    await Promise.all(contexts.map(context => context.close()));
  }
});

test('B12 fixture concurrent browser cookie clearing preserves an independent context', async ({ browser }) => {
  const contexts = [];
  try {
    const first = await fixtureContext(browser); contexts.push(first);
    const second = await fixtureContext(browser); contexts.push(second);
    await Promise.all([first.addCookies([parentCookie()]), second.addCookies([parentCookie()])]);
    const [a, aTab, b] = await Promise.all([open(first, left), open(first, right), open(second, left)]);
    expect(await probe(a)).toEqual({ parent: true, host: false });
    expect(await probe(aTab)).toEqual({ parent: true, host: false });
    expect(await probe(b)).toEqual({ parent: true, host: false });
    // Parallel synthetic logout responses in one context are idempotent and
    // cannot mutate another context's independently issued cookie.
    const [, , independent] = await Promise.all([clearDomain(a), clearDomain(aTab), probe(b)]);
    expect(independent).toEqual({ parent: true, host: false });
    await Promise.all([a.reload(), aTab.reload(), b.reload()]);
    expect(await probe(a)).toEqual({ parent: false, host: false });
    expect(await probe(aTab)).toEqual({ parent: false, host: false });
    expect(await probe(b)).toEqual({ parent: true, host: false });
  } finally {
    await Promise.all(contexts.map(context => context.close()));
  }
});
