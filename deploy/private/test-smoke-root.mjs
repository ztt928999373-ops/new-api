import assert from 'node:assert/strict';
import { generateKeyPairSync } from 'node:crypto';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { verifyExistingRoot } from './smoke.mjs';

const smokePath = fileURLToPath(new URL('./smoke.mjs', import.meta.url));
const { publicKey } = generateKeyPairSync('rsa', { modulusLength: 2048 });
const credentials = { username: 'persist-root', password: 'synthetic-password-not-real' };

async function runCase(responses, expectedFailure) {
  const originalFetch = globalThis.fetch;
  const originalLog = console.log;
  let stage = '';
  let next = 0;
  globalThis.fetch = async url => {
    const response = responses[next++];
    assert.ok(response, `unexpected request to ${url}`);
    return Response.json(response.body, { status: response.status ?? 200 });
  };
  console.log = () => {};
  try {
    if (expectedFailure) {
      await assert.rejects(() => verifyExistingRoot(credentials, value => { stage = value; }));
      assert.equal(stage, expectedFailure);
    } else {
      await verifyExistingRoot(credentials, value => { stage = value; });
      assert.equal(next, responses.length);
    }
  } finally {
    globalThis.fetch = originalFetch;
    console.log = originalLog;
  }
}

const loginResponses = [
  { body: { success: true, data: { enabled: true, kid: 'synthetic-kid', public_key: publicKey.export({ type: 'spki', format: 'pem' }) } } },
  { body: { success: true, data: { access_token: 'synthetic-access-token' } } },
  { body: { success: true, data: { username: credentials.username, role: 100 } } },
];

await runCase([
  ...loginResponses,
  { body: { success: true, data: { register_enabled: false } } },
  { body: { success: false } },
  { body: { success: true, data: { payment_compliance_confirmed: false,
    enable_online_topup: false, enable_stripe_topup: false, enable_creem_topup: false,
    enable_waffo_topup: false, enable_waffo_pancake_topup: false } } },
]);

await runCase([
  loginResponses[0],
  { status: 401, body: { success: false } },
], 'ROOT_LOGIN_HTTP_STATUS');

await runCase([
  loginResponses[0], loginResponses[1],
  { body: { success: true, data: { username: 'other-user', role: 100 } } },
], 'ROOT_SELF_IDENTITY');

await runCase([
  ...loginResponses,
  { body: { success: true, data: { register_enabled: false } } },
  { body: { success: false } },
  { body: { success: true, data: { payment_compliance_confirmed: true,
    enable_online_topup: false, enable_stripe_topup: false, enable_creem_topup: false,
    enable_waffo_topup: false, enable_waffo_pancake_topup: false } } },
], 'RESTORED_PAYMENT_COMPLIANCE');

await runCase([
  ...loginResponses,
  { body: { success: true, data: { register_enabled: false } } },
  { body: { success: false } },
  { body: { success: true, data: { payment_compliance_confirmed: false,
    enable_online_topup: true, enable_stripe_topup: false, enable_creem_topup: false,
    enable_waffo_topup: false, enable_waffo_pancake_topup: false } } },
], 'RESTORED_TOPUP_CHANNELS_CLOSED');

const directory = await mkdtemp(join(tmpdir(), 'deploy-root-credentials-'));
try {
  const invalidJson = join(directory, 'invalid.json');
  await writeFile(invalidJson, '{invalid', { mode: 0o600 });
  for (const [path, stage] of [[join(directory, 'missing.json'), 'CREDENTIAL_FILE_READ'], [invalidJson, 'CREDENTIAL_JSON_PARSE']]) {
    const result = spawnSync(process.execPath, [smokePath, 'login-existing', path], { encoding: 'utf8' });
    assert.notEqual(result.status, 0);
    assert.match(result.stderr, new RegExp(`FAIL: ${stage}`));
    assert.doesNotMatch(`${result.stdout}${result.stderr}`, /synthetic-password-not-real/);
  }
} finally {
  await rm(directory, { recursive: true, force: true });
}

console.log('PERSISTENCE_ROOT_ACCEPTANCE_MOCKS=PASS credential-read credential-parse login-status identity payment-compliance topup-channel-state');
