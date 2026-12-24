const required = ['ZILLBILL_E2E_BASE_URL', 'ZILLBILL_E2E_EMAIL', 'ZILLBILL_E2E_PASSWORD',\n  'ZILLBILL_E2E_UI_EMAIL_SELECTOR', 'ZILLBILL_E2E_UI_PASSWORD_SELECTOR',\n  'ZILLBILL_E2E_UI_SUBMIT_SELECTOR', 'ZILLBILL_E2E_UI_AUTHENTICATED_SELECTOR',\n  'ZILLBILL_E2E_UI_IDENTITY_SELECTOR', 'ZILLBILL_E2E_UI_ERROR_SELECTOR',\n    'ZILLBILL_E2E_SIBLING_URL'];

export function validateEnvironment(env = process.env) {
  if (env.ZILLBILL_E2E_B10_ENABLED === 'true') {
    throw new Error('Deployed B10 acceptance is not implemented by the hermetic fixtures; do not enable ZILLBILL_E2E_B10_ENABLED until the isolated acceptance runner is verified.');
  }
  if (env.ZILLBILL_E2E_ENABLED !== 'true') return { enabled: false };
  for (const name of required) {
    if (!env[name]?.trim()) throw new Error('Missing required browser-test configuration: ' + name);
  }
  if (env.ZILLBILL_E2E_DISPOSABLE_ACCOUNT !== 'true') {
    throw new Error('Enabled browser tests require ZILLBILL_E2E_DISPOSABLE_ACCOUNT=true for an isolated disposable account.');
  }
  let target;
  try { target = new URL(env.ZILLBILL_E2E_BASE_URL); }
  catch { throw new Error('ZILLBILL_E2E_BASE_URL must be a valid HTTPS e2e-*.zillbill.com URL.'); }
  const host = target.hostname.toLowerCase();
  if (target.protocol !== 'https:' || !/^e2e-[a-z0-9-]+\.zillbill\.com$/.test(host) || target.username || target.password || target.port || target.pathname !== '/' || target.search || target.hash) {
    throw new Error('ZILLBILL_E2E_BASE_URL must use an isolated HTTPS e2e-*.zillbill.com hostname.');
  }
  let sibling;\n  try { sibling = new URL(env.ZILLBILL_E2E_SIBLING_URL); } catch { throw new Error('ZILLBILL_E2E_SIBLING_URL must be an HTTPS sibling tenant origin.'); }\n  if (sibling.protocol !== 'https:' || !/^e2e-[a-z0-9-]+\\.zillbill\\.com$/.test(sibling.hostname.toLowerCase()) || sibling.hostname === host || sibling.username || sibling.password || sibling.port || sibling.pathname !== '/' || sibling.search || sibling.hash) throw new Error('ZILLBILL_E2E_SIBLING_URL must be a distinct isolated HTTPS e2e-*.zillbill.com origin.');\n  return { enabled: true };
}

export function validateUiSelectors(env = process.env) {
  const required = ['ZILLBILL_E2E_UI_EMAIL_SELECTOR', 'ZILLBILL_E2E_UI_PASSWORD_SELECTOR',
    'ZILLBILL_E2E_UI_SUBMIT_SELECTOR', 'ZILLBILL_E2E_UI_AUTHENTICATED_SELECTOR',
    'ZILLBILL_E2E_UI_IDENTITY_SELECTOR', 'ZILLBILL_E2E_UI_ERROR_SELECTOR'];
  for (const name of required) {
    if (!env[name]?.trim()) throw new Error('Missing required browser-test UI selector: ' + name);
  }
}

if (process.argv[1] && new URL(import.meta.url).pathname === process.argv[1]) {
  try {
    const result = validateEnvironment();
    process.stdout.write(result.enabled ? 'Application browser-test configuration: enabled and valid.\n' : 'Application browser tests disabled; mechanics fixtures remain enabled.\n');
  } catch (error) {
    process.stderr.write(error.message + '\n');
    process.exitCode = 1;
  }
}
