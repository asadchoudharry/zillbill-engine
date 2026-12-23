import test from 'node:test';
import assert from 'node:assert/strict';
import { assertIsolatedFixtureReport } from './zillbill-isolated-fixture-report.mjs';

const titles = [
  ['Chromium sends both host-only and parent-domain same-name cookies', 'cookie-jar-mechanics.spec.mjs'],
  ['B10 fixture isolates host-only cookies and shares parent-domain scope', 'cookie-lifecycle-fixtures.spec.mjs'],
  ['B11 fixture expires a short-lived cookie without touching a fresh context', 'cookie-lifecycle-fixtures.spec.mjs'],
  ['B12 fixture concurrent browser cookie clearing preserves an independent context', 'cookie-lifecycle-fixtures.spec.mjs']
];

function validReport() {
  return {
    stats: { expected: 4, unexpected: 0, flaky: 0, skipped: 0 },
    errors: [],
    suites: [{ suites: [{ specs: titles.map(([title, file]) => ({
      title, file, ok: true,
      tests: [{ expectedStatus: 'passed', status: 'expected', results: [{ status: 'passed', retry: 0, errors: [] }] }]
    })) }] }]
  };
}

const specs = report => report.suites[0].suites[0].specs;
const expectedError = /^Synthetic browser fixture report is incomplete or unsuccessful$/;

test('only four exact passing synthetic fixture records satisfy the guard', () => {
  assert.equal(assertIsolatedFixtureReport(validReport()), 4);
});

const negativeCases = [
  ['aggregate-only false PASS', report => { report.suites = []; }],
  ['missing fixture', report => { specs(report).pop(); }],
  ['unexpected title', report => { specs(report)[0].title = 'other fixture'; }],
  ['wrong fixture file', report => { specs(report)[0].file = 'different.spec.mjs'; }],
  ['duplicate fixture', report => { specs(report)[1] = specs(report)[0]; }],
  ['extra duplicate result', report => { specs(report)[0].tests.push(specs(report)[0].tests[0]); }],
  ['failed actual result with passing aggregate', report => { specs(report)[0].tests[0].results[0].status = 'failed'; }],
  ['expected failure disguised as expected outcome', report => { specs(report)[0].tests[0].expectedStatus = 'failed'; }],
  ['unexpected overall status', report => { specs(report)[0].tests[0].status = 'unexpected'; }],
  ['incorrect spec status', report => { specs(report)[0].ok = false; }],
  ['retry despite final pass', report => { specs(report)[0].tests[0].results.unshift({ status: 'failed' }); }],
  ['nonzero retry index with only a passing result', report => { specs(report)[0].tests[0].results[0].retry = 1; }],
  ['missing retry index', report => { delete specs(report)[0].tests[0].results[0].retry; }],
  ['hidden result error list', report => { specs(report)[0].tests[0].results[0].errors = [{ message: 'synthetic' }]; }],
  ['hidden primary result error', report => { specs(report)[0].tests[0].results[0].error = { message: 'synthetic' }; }],
  ['missing result errors', report => { delete specs(report)[0].tests[0].results[0].errors; }],
  ['missing test result', report => { specs(report)[0].tests[0].results = []; }],
  ['skipped count', report => { report.stats.skipped = 1; }],
  ['flaky count', report => { report.stats.flaky = 1; }],
  ['unexpected count', report => { report.stats.unexpected = 1; }],
  ['report-level error', report => { report.errors.push({ message: 'synthetic error' }); }],
  ['malformed nested suite', report => { report.suites[0].suites = 'not an array'; }]
];

for (const [label, mutate] of negativeCases) {
  test('rejects ' + label, () => {
    const report = validReport();
    mutate(report);
    assert.throws(() => assertIsolatedFixtureReport(report), { message: expectedError });
  });
}
