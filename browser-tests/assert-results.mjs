import { readFileSync } from 'node:fs';
import { pathToFileURL } from 'node:url';

export const mechanicsTitles = [
  ['Chromium sends both host-only and parent-domain same-name cookies', 'cookie-jar-mechanics.spec.mjs'],
  ...[
    'B10 fixture isolates host-only cookies and shares parent-domain scope',
    'B11 fixture expires a short-lived cookie without touching a fresh context',
    'B12 fixture concurrent browser cookie clearing preserves an independent context'
  ].map(title => [title, 'cookie-lifecycle-fixtures.spec.mjs'])
];

export const mockTitles = [
  'B01 mock fresh login establishes one effective session',
  'B02 mock rejected login creates no session or identity disclosure',
  'B03 mock reload and second tab retain the same session',
  'B08 mock password change preserves current and rejects old credentials',
  'B09 mock storage failures roll back and each management retry commits',
  'B10 mock sibling origins share authenticated domain session and logout',
  'B11 mock expiry cleanup outage and stale snapshot preserve refreshed sessions',
  'B12 mock concurrent logout and revocation cannot resurrect sessions'
].map(title => [title, 'mock-auth-contract.spec.mjs']);

export const appTitles = [
  'B04 API logout clears host-only and parent-domain cookie scopes',
  'revoking the current managed session clears both cookie scopes',
  'B01 fresh login creates exactly one correctly scoped session',
  'B02 invalid login rejects without creating a session',
  'B03 session survives reload and second tab',
  'B06 individual revocation invalidates only the selected browser session',
  'B07 bulk revocation preserves the current browser and invalidates both other sessions',
  'B08 password change preserves current session and rejects old credentials'
].map(title => [title, 'session-cookie.spec.mjs']);

export const uiTitles = [
  'B01 real UI login establishes authenticated landing and one session',
  'B02 real UI invalid credentials show generic rejection and no authenticated identity',
  'B03 real UI session survives reload and a second tab',
  'B05 real UI duplicate cookie lookup remains deterministic',
  'B10 real UI sibling origin shares domain session and logout invalidates both origins',
  'B12 real UI concurrent independent sessions remain isolated through logout'
].map(title => [title, 'application-ui.spec.mjs']);

function reject() {
  throw new Error('Browser acceptance results are incomplete or inconsistent with expected scope.');
}

export function assertBrowserReport(report, mode) {
  if (!['enabled', 'disabled', 'mock-only'].includes(mode)) reject();
  const expected = new Map();
  const synthetic = mode === 'mock-only' ? mockTitles : [...mechanicsTitles, ...mockTitles];
  for (const [title, file] of synthetic) expected.set(title, { file, skipped: false });
  if (mode !== 'mock-only') {
    for (const [title, file] of [...appTitles, ...uiTitles]) {
      expected.set(title, { file, skipped: mode === 'disabled' });
    }
  }

  const skipped = [...expected.values()].filter(item => item.skipped).length;
  const passed = expected.size - skipped;
  const stats = report?.stats;
  if (!stats || stats.expected !== passed || stats.skipped !== skipped ||
      stats.flaky !== 0 || stats.unexpected !== 0 || !Array.isArray(report.errors) ||
      report.errors.length !== 0 || !Array.isArray(report.suites)) reject();

  const seen = new Set();
  const pending = [...report.suites];
  while (pending.length) {
    const suite = pending.pop();
    if (!suite || typeof suite !== 'object' || Array.isArray(suite) ||
        (suite.specs !== undefined && !Array.isArray(suite.specs)) ||
        (suite.suites !== undefined && !Array.isArray(suite.suites))) reject();
    pending.push(...(suite.suites ?? []));
    for (const spec of suite.specs ?? []) {
      const target = expected.get(spec?.title);
      if (!target || seen.has(spec.title) || spec.file !== target.file || spec.ok !== true ||
          !Array.isArray(spec.tests) || spec.tests.length !== 1) reject();
      const [test] = spec.tests;
      const status = target.skipped ? 'skipped' : 'passed';
      if (test?.status !== (target.skipped ? 'skipped' : 'expected') ||
          test.expectedStatus !== status || !Array.isArray(test.results) ||
          test.results.length !== 1 || test.results[0]?.status !== status ||
          test.results[0].retry !== 0 || !Array.isArray(test.results[0].errors) ||
          test.results[0].errors.length !== 0 || test.results[0].error != null) reject();
      seen.add(spec.title);
    }
  }
  if (seen.size !== expected.size) reject();
  return { passed, skipped };
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  if (process.env.ZILLBILL_E2E_B10_ENABLED === 'true') {
    throw new Error('Deployed B10 acceptance cannot be inferred from hermetic fixture results.');
  }
  const enabled = process.env.ZILLBILL_E2E_ENABLED === 'true';
  const report = JSON.parse(readFileSync('test-results/results.json', 'utf8'));
  const { passed, skipped } = assertBrowserReport(report, enabled ? 'enabled' : 'disabled');
  process.stdout.write('Browser suite summary: ' + passed + ' passed, ' + skipped +
    ' skipped; 4 mechanics fixtures, 8 mock contract fixtures, 8 API and 6 UI application scenarios. ' +
    'Full B01–B12 deployed acceptance requires independent evidence.\n');
}
