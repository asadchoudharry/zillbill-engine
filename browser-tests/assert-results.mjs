import { readFileSync } from 'node:fs';

if (process.env.ZILLBILL_E2E_B10_ENABLED === 'true') {
  throw new Error('Deployed B10 acceptance cannot be inferred from hermetic fixture results.');
}
const enabled = process.env.ZILLBILL_E2E_ENABLED === 'true';
const report = JSON.parse(readFileSync('test-results/results.json', 'utf8'));

function collect(suites, output = []) {
  for (const suite of suites ?? []) {
    for (const spec of suite.specs ?? []) {
      for (const test of spec.tests ?? []) {
        const results = test.results ?? [];
        const finalResult = results.at(-1);
        output.push({
          title: spec.title,
          status: finalResult?.status ?? (test.status === 'skipped' ? 'skipped' : 'unknown')
        });
      }
    }
    collect(suite.suites, output);
  }
  return output;
}

const tests = collect(report.suites);
const passed = tests.filter(test => test.status === 'passed').length;
const skipped = tests.filter(test => test.status === 'skipped').length;
const mechanicsTitles = [
  'Chromium sends both host-only and parent-domain same-name cookies',
  'B10 fixture isolates host-only cookies and shares parent-domain scope',
  'B11 fixture expires a short-lived cookie without touching a fresh context',
  'B12 fixture concurrent browser cookie clearing preserves an independent context'
];
const appTitles = [
  'logout sends duplicate cookies and clears host-only plus parent-domain entries',
  'revoking the current managed session clears both cookie scopes',
  'B06 individual revocation invalidates only the selected browser session',
  'B07 bulk revocation preserves the current browser and invalidates both other sessions'
];
const expectedTitles = [...mechanicsTitles, ...appTitles];
const expectedTotal = expectedTitles.length;
const distinctTitles = new Set(tests.map(test => test.title));
if (distinctTitles.size !== expectedTotal || expectedTitles.some(title => !distinctTitles.has(title))) {
  throw new Error('Browser acceptance result titles are missing, duplicated or unexpected.');
}

if (tests.length !== expectedTotal) {
  throw new Error(`Expected exactly ${expectedTotal} browser tests; discovered ${tests.length}.`);
}
if (enabled && (passed !== expectedTotal || skipped !== 0)) {
  throw new Error(`E2E enabled requires all ${expectedTotal} tests passed with zero skips; passed=${passed}, skipped=${skipped}.`);
}
if (!enabled && (passed !== mechanicsTitles.length || skipped !== appTitles.length ||
    tests.some(test => test.status !== (mechanicsTitles.includes(test.title) ? 'passed' : 'skipped')))) {
  throw new Error(`E2E disabled requires all mechanics fixtures PASS and exactly ${appTitles.length} app skips; passed=${passed}, skipped=${skipped}.`);
}
process.stdout.write(enabled
  ? 'Browser suite summary: 8 passed, 0 skipped (4 synthetic fixtures and 4 application scenarios; not full B01–B12 acceptance).\n'
  : 'Browser mechanics summary: 4 passed, 4 owner-gated application tests skipped; B10–B12 deployed acceptance NOT RUN.\n');
