const required = ['ZILLBILL_E2E_BASE_URL', 'ZILLBILL_E2E_EMAIL', 'ZILLBILL_E2E_PASSWORD'];

export function validateEnvironment(env = process.env) {
  if (env.ZILLBILL_E2E_ENABLED !== 'true') return { enabled: false };
  for (const name of required) {
    if (!env[name]?.trim()) throw new Error('Missing required browser-test configuration: ' + name);
  }
  let target;
  try { target = new URL(env.ZILLBILL_E2E_BASE_URL); }
  catch { throw new Error('ZILLBILL_E2E_BASE_URL must be a valid HTTPS e2e-*.zillbill.com URL.'); }
  const host = target.hostname.toLowerCase();
  if (target.protocol !== 'https:' || !host.startsWith('e2e-') || !host.endsWith('.zillbill.com') || host === 'zillbill.com') {
    throw new Error('ZILLBILL_E2E_BASE_URL must use an isolated HTTPS e2e-*.zillbill.com hostname.');
  }
  return { enabled: true };
}

if (process.argv[1] && new URL(import.meta.url).pathname === process.argv[1]) {
  try {
    const result = validateEnvironment();
    process.stdout.write(result.enabled ? 'Application browser-test configuration: enabled and valid.\n' : 'Application browser tests disabled; mechanics test remains enabled.\n');
  } catch (error) {
    process.stderr.write(error.message + '\n');
    process.exitCode = 1;
  }
}
