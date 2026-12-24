const required = ['ZILLBILL_E2E_BASE_URL', 'ZILLBILL_E2E_API_URL', 'ZILLBILL_E2E_EMAIL', 'ZILLBILL_E2E_PASSWORD',
  'ZILLBILL_E2E_DEPLOYED_SHA', 'ZILLBILL_E2E_BUILD_ID', 'ZILLBILL_E2E_SCHEMA_VERSION'];

export function validateEnvironment(env = process.env) {
  if (env.ZILLBILL_E2E_B10_ENABLED === 'true') {
    throw new Error('The legacy B10 opt-in is not a deployed acceptance switch; use the owner-gated application suite.');
  }
  if (env.ZILLBILL_E2E_ENABLED !== 'true') {
    throw new Error('Authenticated acceptance requires ZILLBILL_E2E_ENABLED=true; disabled mode is NOT RUN.');
  }
  for (const name of required) {
    if (!env[name]?.trim()) throw new Error('Missing required browser-test configuration: ' + name);
  }
  if (env.ZILLBILL_E2E_DISPOSABLE_ACCOUNT !== 'true') {
    throw new Error('Enabled browser tests require ZILLBILL_E2E_DISPOSABLE_ACCOUNT=true for an isolated disposable account.');
  }
  const candidate = env.ZILLBILL_E2E_DISPATCH_CANDIDATE_SHA?.trim();
  if (!/^[a-f0-9]{40}$/i.test(candidate ?? '')) {
    throw new Error('ZILLBILL_E2E_DISPATCH_CANDIDATE_SHA must be a full commit SHA.');
  }
  if (env.ZILLBILL_E2E_DEPLOYED_SHA.trim().toLowerCase() !== candidate.toLowerCase()) {
    throw new Error('Deployed source SHA must exactly match the dispatched candidate SHA.');
  }
  const parseOrigin = (value, name) => {
    let url;
    try { url = new URL(value); } catch { throw new Error(name + ' must be a valid HTTPS e2e-*.zillbill.com URL.'); }
    const host = url.hostname.toLowerCase();
    if (url.protocol !== 'https:' || !/^e2e-[a-z0-9-]+\.zillbill\.com$/.test(host) ||
        url.username || url.password || url.port || url.pathname !== '/' || url.search || url.hash) {
      throw new Error(name + ' must use an isolated HTTPS e2e-*.zillbill.com origin.');
    }
    return host;
  };
  const host = parseOrigin(env.ZILLBILL_E2E_BASE_URL, 'ZILLBILL_E2E_BASE_URL');
  const sibling = parseOrigin(env.ZILLBILL_E2E_SIBLING_URL, 'ZILLBILL_E2E_SIBLING_URL');
  const api = parseOrigin(env.ZILLBILL_E2E_API_URL, 'ZILLBILL_E2E_API_URL');
  if (new Set([host, sibling, api]).size !== 3) throw new Error('App, API and sibling origins must be three distinct isolated e2e origins.');
  if (env.ZILLBILL_E2E_COOKIE_DOMAIN !== '.zillbill.com') {
    throw new Error('ZILLBILL_E2E_COOKIE_DOMAIN must equal the approved parent cookie domain .zillbill.com.');
  }
  return { enabled: true, candidateSha: candidate.toLowerCase(), appHost: host, apiHost: api, siblingHost: sibling };
}

export function validateUiSelectors(env = process.env) {
  const names = ['ZILLBILL_E2E_UI_EMAIL_SELECTOR', 'ZILLBILL_E2E_UI_PASSWORD_SELECTOR',
    'ZILLBILL_E2E_UI_SUBMIT_SELECTOR', 'ZILLBILL_E2E_UI_AUTHENTICATED_SELECTOR',
    'ZILLBILL_E2E_UI_IDENTITY_SELECTOR', 'ZILLBILL_E2E_UI_ERROR_SELECTOR'];
  for (const name of names) {
    if (!env[name]?.trim()) throw new Error('Missing required browser-test UI selector: ' + name);
  }
}

if (process.argv[1] && new URL(import.meta.url).pathname === process.argv[1]) {
  try {
    const result = validateEnvironment();
    validateUiSelectors();
    process.stdout.write('Authenticated application browser-test configuration: enabled and candidate-bound.\n');
  } catch (error) {
    process.stderr.write(error.message + '\n');
    process.exitCode = 1;
  }
}
