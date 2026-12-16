import { readFileSync } from 'node:fs';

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
const expectedTotal = 3;

if (tests.length !== expectedTotal) {
  throw new Error(`Expected exactly ${expectedTotal} browser tests; discovered ${tests.length}.`);
}
if (enabled && (passed !== expectedTotal || skipped !== 0)) {
  throw new Error(`E2E enabled requires all ${expectedTotal} tests passed with zero skips; passed=${passed}, skipped=${skipped}.`);
}
if (!enabled && (passed !== 1 || skipped !== 2)) {
  throw new Error(`E2E disabled requires mechanics PASS and exactly two app skips; passed=${passed}, skipped=${skipped}.`);
}
process.stdout.write(enabled
  ? 'Browser acceptance summary: 3 passed, 0 skipped.\n'
  : 'Browser mechanics summary: 1 passed, 2 owner-gated application tests skipped.\n');
