// Verify the exact synthetic test set, not only the reporter's aggregate counts.
// No network, application credentials, browser session data or deployment access.
const expectedFilesByTitle = new Map([
  ['Chromium sends both host-only and parent-domain same-name cookies', 'cookie-jar-mechanics.spec.mjs'],
  ['B10 fixture isolates host-only cookies and shares parent-domain scope', 'cookie-lifecycle-fixtures.spec.mjs'],
  ['B11 fixture expires a short-lived cookie without touching a fresh context', 'cookie-lifecycle-fixtures.spec.mjs'],
  ['B12 fixture concurrent browser cookie clearing preserves an independent context', 'cookie-lifecycle-fixtures.spec.mjs']
]);

function reject() {
  // Do not echo untrusted report fields or potentially sensitive values.
  throw new Error('Synthetic browser fixture report is incomplete or unsuccessful');
}

export function assertIsolatedFixtureReport(report) {
  const stats = report?.stats;
  if (!stats || stats.expected !== expectedFilesByTitle.size ||
      stats.unexpected !== 0 || stats.flaky !== 0 || stats.skipped !== 0 ||
      !Array.isArray(report.suites) || !Array.isArray(report.errors) || report.errors.length !== 0) reject();

  const pending = [...report.suites];
  const seen = new Set();
  while (pending.length) {
    const suite = pending.pop();
    if (!suite || typeof suite !== 'object' || Array.isArray(suite) ||
        (suite.specs !== undefined && !Array.isArray(suite.specs)) ||
        (suite.suites !== undefined && !Array.isArray(suite.suites))) reject();
    for (const nested of suite.suites ?? []) pending.push(nested);
    for (const spec of suite.specs ?? []) {
      if (!spec || !expectedFilesByTitle.has(spec.title) ||
          spec.file !== expectedFilesByTitle.get(spec.title) ||
          seen.has(spec.title) || spec.ok !== true ||
          !Array.isArray(spec.tests) || spec.tests.length !== 1) reject();
      const [test] = spec.tests;
      if (!test || test.expectedStatus !== 'passed' || test.status !== 'expected' ||
          !Array.isArray(test.results) || test.results.length !== 1 ||
          test.results[0]?.status !== 'passed' || test.results[0].retry !== 0 ||
          !Array.isArray(test.results[0].errors) || test.results[0].errors.length !== 0 ||
          test.results[0].error != null) reject();
      seen.add(spec.title);
    }
  }
  if (seen.size !== expectedFilesByTitle.size) reject();
  return seen.size;
}
