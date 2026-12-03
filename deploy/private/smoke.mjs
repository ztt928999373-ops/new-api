// Disposable fixture only, reachable solely on the internal Compose smoke network.
import { constants, publicEncrypt, randomBytes } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const model = 'gpt-4o-mini'; // Existing gateway price; no pricing mutation.
const upstreamKey = 'suanjie-synthetic-only-not-a-provider-key';
const message = 'Suanjie synthetic container smoke';
const answer = 'suanjie-local-fixture-ok';
const usage = { prompt_tokens: 12, completion_tokens: 8, total_tokens: 20 };

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
if (process.argv[2] === 'mock') {
  let count = 0;
  Bun.serve({ hostname: '0.0.0.0', port: 8080, maxRequestBodySize: 65536, async fetch(req) {
    const path = new URL(req.url).pathname;
    if (path === '/health' && req.method === 'GET') return Response.json({ count });
    if (path !== '/v1/chat/completions' || req.method !== 'POST') return new Response(null, { status: 404 });
    if (req.headers.get('authorization') !== `Bearer ${upstreamKey}`) return new Response(null, { status: 401 });
    const body = await req.json().catch(() => null);
    if (body?.model !== model || body.stream === true || body.messages?.[0]?.content !== message) {
      return new Response(null, { status: 400 });
    }
    count++;
    return Response.json({ id: 'chatcmpl-suanjie-smoke', object: 'chat.completion', created: 1700000000, model, usage,
      choices: [{ index: 0, finish_reason: 'stop', message: { role: 'assistant', content: answer } }] });
  } });
} else if (process.argv[2] === 'initialize-root') {
  try {
    await initializeRootCommand();
  } catch {
    console.error('FAIL: synthetic Root initialization; response bodies and raw errors are omitted.');
    process.exitCode = 1;
  }
} else if (process.argv[2] === 'login-existing') {
  let stage = 'CREDENTIAL_FILE_READ';
  try {
    const contents = await readFile(process.argv[3], 'utf8');
    console.log('PASS: CREDENTIAL_FILE_READ');
    stage = 'CREDENTIAL_JSON_PARSE';
    const credentials = JSON.parse(contents);
    console.log('PASS: CREDENTIAL_JSON_PARSE');
    await verifyExistingRoot(credentials, value => { stage = value; });
  } catch {
    console.error(`FAIL: ${stage}; credentials and response bodies are omitted.`);
    process.exitCode = 1;
  }
} else if (process.argv[2] === 'create-managed-bailian') {
  let stage = 'CREDENTIAL_FILE_READ';
  try {
    const credentials = JSON.parse(await readFile(process.argv[3], 'utf8'));
    const bearer = await loginRoot(credentials.username, credentials.password, value => { stage = value; });
    stage = 'MANAGED_BAILIAN_CHANNEL_CREATE';
    const result = await requestWithStatus('/api/channel/bailian-integration', {
      bearer,
      body: { name: 'r3-synthetic-bailian', model: 'qwen4-max', key: 'r3-synthetic-only-not-a-provider-key' },
    });
    requireCondition(result.status === 200 && result.body.success === true && Number.isSafeInteger(result.body.data?.id));
    requireCondition(!JSON.stringify(result.body).includes('r3-synthetic-only-not-a-provider-key'));
    stage = 'PERSISTENCE_TOKEN_CREATE';
    const token = await requestWithStatus('/api/token/', { bearer, body: {
      name: 'r3-persistence-token', group: 'default', expired_time: -1,
      remain_quota: 50000, unlimited_quota: false, model_limits_enabled: true, model_limits: 'qwen4-max',
    } });
    requireCondition(token.status === 200 && token.body.success === true);
    console.log('PASS: MANAGED_BAILIAN_CHANNEL_CREATED id=' + result.body.data.id);
    console.log('PASS: PERSISTENCE_API_TOKEN_CREATED (secret omitted)');
  } catch {
    console.error('FAIL: ' + stage + '; credentials and response bodies are omitted.');
    process.exitCode = 1;
  }
} else if (process.argv[2] === 'verify-r3-restored') {
  let stage = 'CREDENTIAL_FILE_READ';
  try {
    const credentials = JSON.parse(await readFile(process.argv[3], 'utf8'));
    const bearer = await loginRoot(credentials.username, credentials.password, value => { stage = value; });
    stage = 'RESTORED_API_TOKEN';
    const tokens = await request('/api/token/', { bearer });
    const token = tokens.data?.items?.find(item => item.name === 'r3-persistence-token');
    requireCondition(tokens.success === true && token?.remain_quota === 50000 && token.unlimited_quota === false);
    console.log('PASS: RESTORED_ADMIN_AND_API_TOKEN_BALANCE');
  } catch {
    console.error('FAIL: ' + stage + '; credentials and response bodies are omitted.');
    process.exitCode = 1;
  }
} else if (process.argv[2] === 'create-legacy-state') {
  let stage = 'CREDENTIAL_FILE_READ';
  try {
    const credentials = JSON.parse(await readFile(process.argv[3], 'utf8'));
    const bearer = await loginRoot(credentials.username, credentials.password, value => { stage = value; });
    stage = 'LEGACY_CHANNEL_CREATE';
    const channel = await request('/api/channel/', { bearer, body: { mode: 'single', channel: {
      name: 'r3-legacy-channel', type: 8, status: 2, group: 'default', models: model,
      base_url: 'http://127.0.0.1:9/v1', key: 'r3-legacy-synthetic-key-only',
    } } });
    requireCondition(channel.success === true);
    stage = 'LEGACY_API_TOKEN_CREATE';
    const token = await request('/api/token/', { bearer, body: {
      name: 'r3-legacy-token', group: 'default', expired_time: -1,
      remain_quota: 50000, unlimited_quota: false, model_limits_enabled: true, model_limits: model,
    } });
    requireCondition(token.success === true);
    console.log('PASS: LEGACY_SYNTHETIC_CHANNEL_AND_TOKEN_CREATED (key omitted)');
  } catch {
    console.error(`FAIL: ${stage}; credentials and response bodies are omitted.`);
    process.exitCode = 1;
  }
} else if (process.argv[2] === 'verify-r3-legacy-restored') {
  let stage = 'CREDENTIAL_FILE_READ';
  try {
    const credentials = JSON.parse(await readFile(process.argv[3], 'utf8'));
    const bearer = await loginRoot(credentials.username, credentials.password, value => { stage = value; });
    stage = 'LEGACY_API_TOKEN';
    const tokens = await request('/api/token/', { bearer });
    const token = tokens.data?.items?.find(item => item.name === 'r3-legacy-token');
    requireCondition(tokens.success === true && token?.remain_quota === 50000 && token.unlimited_quota === false);
    stage = 'LEGACY_CHANNEL';
    const channels = await request('/api/channel/search?keyword=r3-legacy-channel', { bearer });
    const channel = channels.data?.items?.find(item => item.name === 'r3-legacy-channel');
    requireCondition(channels.success === true && channel?.status === 2 && channel.models === model);
    console.log('PASS: LEGACY_ADMIN_TOKEN_BALANCE_AND_DISABLED_CHANNEL_RESTORED');
  } catch {
    console.error(`FAIL: ${stage}; credentials and response bodies are omitted.`);
    process.exitCode = 1;
  }
} else if (process.argv[2] === 'verify') {
  let stage = 'status';
  try {
    await verify(value => { stage = value; });
    console.log('PASS: status, fresh PostgreSQL setup, encrypted Root login, duplicate setup rejection, registration/payment closed, API key and one local model response');
  } catch {
    console.error(`FAIL: ${stage}; credentials, response bodies and raw errors are omitted.`);
    process.exitCode = 1;
  }
} else {
  process.exitCode = 2;
}
}

function requireCondition(condition) {
  if (!condition) throw new Error('Smoke contract failed.');
}

async function request(path, { body, bearer, accepted = [200] } = {}) {
  const result = await requestWithStatus(path, { body, bearer });
  requireCondition(accepted.includes(result.status));
  return result.body;
}

export async function requestWithStatus(path, { body, bearer } = {}) {
  const res = await fetch(`http://app:3000${path}`, {
    method: body === undefined ? 'GET' : 'POST',
    headers: { 'Content-Type': 'application/json', ...(bearer ? { Authorization: `Bearer ${bearer}` } : {}) },
    body: body === undefined ? undefined : JSON.stringify(body),
    redirect: 'error', signal: AbortSignal.timeout(15000),
  });
  return { status: res.status, body: await res.json() };
}

export async function loginRoot(username, password, setStage = () => {}, reportStage = console.log) {
  setStage('LOGIN_ENCRYPTION_KEY');
  const { data: key, success } = await request('/api/user/login/encryption-key');
  requireCondition(success === true && key?.enabled === true && typeof key.kid === 'string');
  reportStage('LOGIN_ENCRYPTION_KEY');
  setStage('PASSWORD_ENCRYPTION');
  const encrypted = publicEncrypt({ key: key.public_key, oaepHash: 'sha256', padding: constants.RSA_PKCS1_OAEP_PADDING }, Buffer.from(password));
  reportStage('PASSWORD_ENCRYPTION');
  setStage('ROOT_LOGIN_HTTP_STATUS');
  const loginResponse = await requestWithStatus('/api/user/login', { body: { username, password_encrypted: encrypted.toString('base64'), encryption_key_id: key.kid } });
  requireCondition(loginResponse.status === 200);
  reportStage(`ROOT_LOGIN_HTTP_STATUS=${loginResponse.status}`);
  setStage('ROOT_LOGIN_SUCCESS');
  const login = loginResponse.body;
  requireCondition(login.success === true && typeof login.data?.access_token === 'string' && login.data.access_token.length > 0);
  reportStage('ROOT_LOGIN_SUCCESS');
  setStage('ACCESS_TOKEN_ISSUED');
  const bearer = login.data.access_token;
  reportStage('ACCESS_TOKEN_ISSUED');
  setStage('ROOT_SELF_IDENTITY');
  const who = await request('/api/user/self', { bearer });
  requireCondition(who.success === true && who.data?.username === username && who.data?.role === 100);
  reportStage('ROOT_SELF_IDENTITY');
  return bearer;
}

export async function initializeRoot(reportStage = () => {}) {
  const health = await request('/api/status');
  const initial = await request('/api/setup');
  requireCondition(health.success === true && health.data.register_enabled === false &&
    initial.success === true && initial.data.status === false && initial.data.root_init === false && initial.data.database_type === 'postgres');
  const username = 'persist-root';
  const password = randomBytes(18).toString('hex');
  const setup = { username, password, confirmPassword: password, SelfUseModeEnabled: false, DemoSiteEnabled: false };
  requireCondition((await request('/api/setup', { body: setup })).success === true);
  requireCondition((await request('/api/setup', { body: setup })).success === false);
  await loginRoot(username, password, () => {}, stage => reportStage(stage));
  return { username, password };
}

export async function initializeRootCommand(writeStdout = value => console.log(value), writeDiagnostic = value => console.error(value)) {
  const credentials = await initializeRoot(stage => writeDiagnostic(`PASS: ${stage}`));
  writeStdout(JSON.stringify(credentials));
}

export async function verifyExistingRoot(credentials, setStage = () => {}) {
  requireCondition(typeof credentials?.username === 'string' && typeof credentials?.password === 'string');
  const bearer = await loginRoot(credentials.username, credentials.password, setStage);
  setStage('RESTORED_REGISTRATION_CLOSED');
  const health = await request('/api/status');
  requireCondition(health.success === true && health.data.register_enabled === false);
  console.log('PASS: RESTORED_REGISTRATION_CLOSED');
  setStage('RESTORED_REGISTRATION_REJECTED');
  const registration = await request('/api/user/register', { body: { username: 'restore-denied', password: 'synthetic-invalid-registration-password', email: 'restore-denied@example.invalid' } });
  requireCondition(registration.success === false);
  console.log('PASS: RESTORED_REGISTRATION_REJECTED=true');
  setStage('RESTORED_PAYMENT_COMPLIANCE');
  const topup = await requestWithStatus('/api/user/topup/info', { bearer });
  requireCondition(topup.status === 200);
  console.log('PASS: RESTORED_TOPUP_INFO_HTTP_STATUS=200');
  requireCondition(topup.body.success === true);
  requireCondition(topup.body.data?.payment_compliance_confirmed === false);
  console.log('PASS: RESTORED_PAYMENT_COMPLIANCE');
  setStage('RESTORED_TOPUP_CHANNELS_CLOSED');
  for (const name of ['online', 'stripe', 'creem', 'waffo', 'waffo_pancake']) {
    requireCondition(topup.body.data[`enable_${name}_topup`] === false);
  }
  console.log('PASS: RESTORED_TOPUP_CHANNELS_CLOSED');
}

async function mockCount() {
  const res = await fetch('http://127.0.0.1:8080/health', { redirect: 'error', signal: AbortSignal.timeout(5000) });
  requireCondition(res.ok);
  return (await res.json()).count;
}

async function verify(setStage) {
  const health = await request('/api/status');
  requireCondition(health.success === true && health.data.register_enabled === false);
  const initial = await request('/api/setup');
  requireCondition(initial.success === true && initial.data.status === false && initial.data.root_init === false);
  requireCondition(initial.data.database_type === 'postgres');
  requireCondition(await mockCount() === 0);

  setStage('fresh Root setup');
  const username = 'smoke-root';
  const password = randomBytes(18).toString('hex');
  const setup = { username, password, confirmPassword: password, SelfUseModeEnabled: false, DemoSiteEnabled: false };
  requireCondition((await request('/api/setup', { body: setup })).success === true);
  requireCondition((await request('/api/setup')).data?.status === true);
  requireCondition((await request('/api/setup', { body: setup })).success === false);

  setStage('encrypted Root login');
  const { data: key, success } = await request('/api/user/login/encryption-key');
  requireCondition(success === true && key?.enabled === true && typeof key.kid === 'string');
  const encrypted = publicEncrypt({ key: key.public_key, oaepHash: 'sha256', padding: constants.RSA_PKCS1_OAEP_PADDING }, Buffer.from(password));
  const login = await request('/api/user/login', { body: { username, password_encrypted: encrypted.toString('base64'), encryption_key_id: key.kid } });
  requireCondition(login.success === true && typeof login.data?.access_token === 'string' && login.data.access_token.length > 0);
  const bearer = login.data.access_token;
  const who = await request('/api/user/self', { bearer });
  requireCondition(who.success === true && who.data?.username === username && who.data?.role === 100);

  setStage('registration rejection');
  const registration = await request('/api/user/register', { body: { username: 'smoke-denied', password, email: 'smoke-denied@example.invalid' } });
  requireCondition(registration.success === false);
  console.log('PASS: REGISTRATION_REJECTED=true');
  setStage('registration status remains closed');
  const statusAfterRegistration = await request('/api/status');
  requireCondition(statusAfterRegistration.success === true && statusAfterRegistration.data?.register_enabled === false);
  console.log('PASS: REGISTRATION_ENABLED=false');

  setStage('top-up info HTTP status and payment flags');
  const topup = await requestWithStatus('/api/user/topup/info', { bearer });
  requireCondition(topup.status === 200);
  console.log(`PASS: TOPUP_INFO_HTTP_STATUS=${topup.status}`);
  requireCondition(topup.body.success === true);
  requireCondition(topup.body.data?.payment_compliance_confirmed === false);
  console.log('PASS: PAYMENT_COMPLIANCE_CONFIRMED=false');
  for (const name of ['online', 'stripe', 'creem', 'waffo', 'waffo_pancake']) {
    requireCondition(topup.body.data[`enable_${name}_topup`] === false);
    console.log(`PASS: TOPUP_CHANNEL_${name.toUpperCase()}_ENABLED=false`);
  }
  setStage('disabled top-up payment request rejection');
  const topupAmount = topup.body.data?.min_topup;
  requireCondition(Number.isSafeInteger(topupAmount) && topupAmount > 0);
  const topupAttempt = await requestWithStatus('/api/user/pay', {
    bearer,
    body: { amount: topupAmount, payment_method: 'suanjie-disabled-smoke-method' },
  });
  requireCondition(topupAttempt.status === 200 && topupAttempt.body?.message === 'error');
  console.log(`PASS: TOPUP_PAYMENT_HTTP_STATUS=${topupAttempt.status} REJECTED=true`);

  setStage('synthetic channel creation');
  const channel = await request('/api/channel/', { bearer, body: { mode: 'single', channel: {
    name: 'smoke-local-only', type: 8, status: 1, group: 'default', models: model, base_url: 'http://mock:8080/v1/chat/completions', key: upstreamKey,
  } } });
  requireCondition(channel.success === true);

  setStage('model key creation and retrieval');
  const name = 'smoke-model-key';
  requireCondition((await request('/api/token/', { bearer, body: {
    name, group: 'default', expired_time: -1, remain_quota: 100000, unlimited_quota: false, model_limits_enabled: true, model_limits: model,
  } })).success === true);
  const tokens = await request('/api/token/', { bearer });
  const matches = tokens.data?.items?.filter(item => item.name === name) ?? [];
  requireCondition(tokens.success === true && matches.length === 1 && Number.isSafeInteger(matches[0].id));
  const reveal = await request(`/api/token/${matches[0].id}/key`, { bearer, body: {} });
  requireCondition(reveal.success === true && typeof reveal.data?.key === 'string' && reveal.data.key.length > 16);
  const modelKey = reveal.data.key.startsWith('sk-') ? reveal.data.key : `sk-${reveal.data.key}`;
  console.log('PASS: API_KEY_CREATED=true');

  setStage('single model relay to isolated fixture');
  requireCondition(await mockCount() === 0);
  const completion = await request('/v1/chat/completions', { bearer: modelKey, body: {
    model, messages: [{ role: 'user', content: message }], stream: false,
  } });
  requireCondition(completion.object === 'chat.completion' && completion.choices?.[0]?.message?.content === answer &&
    Object.entries(usage).every(([field, value]) => completion.usage?.[field] === value));
  console.log('PASS: MOCK_TEXT_MODEL_CALL=true');
  requireCondition(await mockCount() === 1);
  console.log('PASS: MOCK_UPSTREAM_CALL_COUNT=1');
}
