import { mkdirSync, writeFileSync } from 'node:fs';

// Deliberately synthetic: no network, credentials, customer data, or app access.
mkdirSync('test-results', { recursive: true });
mkdirSync('playwright-report', { recursive: true });
const evidence = [
  'Zill Bill synthetic artifact-retention failure probe',
  'Purpose: prove the workflow upload step runs after an intentional failure.',
  'Fixture: synthetic-only; no application endpoint or secret accessed.',
  'Expected outcome: this step exits non-zero and the always() upload step still executes.',
].join('\n') + '\n';
writeFileSync('test-results/synthetic-failure-probe.txt', evidence, { mode: 0o600 });
writeFileSync('playwright-report/synthetic-failure-probe.txt', evidence, { mode: 0o600 });
process.stderr.write('Intentional synthetic failure probe: exiting 1 after writing artifact fixtures.\n');
process.exitCode = 1;
