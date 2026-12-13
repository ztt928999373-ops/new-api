import assert from 'node:assert/strict';
import {readFileSync, mkdtempSync, rmSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
const load = name => Bun.YAML.parse(readFileSync(`.github/workflows/${name}`, 'utf8'));
const workflow = load('v1-d2-ghcr.yml');
const {qualification, publish, verify} = workflow.jobs;
assert.deepEqual(Object.keys(workflow.on), ['workflow_dispatch']);
assert.match(qualification.if, /refs\/heads\/product\/v1/);
for (const job of [qualification, publish, verify]) assert.match(job.if, /github\.run_attempt == '1'/);
assert.equal(publish.environment.name, 'd2-ghcr-release');
assert.equal(publish.needs, 'qualification');
assert.equal(publish.permissions.packages, 'write');
assert.equal(qualification.permissions.packages, undefined);
assert.equal(workflow.permissions.packages, undefined);
assert.equal(verify.permissions.packages, 'read');
assert.deepEqual(verify.needs, ['qualification', 'publish']);
const build = './.github/actions/d2-oci-build';
assert.equal(qualification.steps.filter(s => s.uses === build).length, 1);
assert.ok(publish.steps.every(s => !s.uses?.includes('buildx') && !/docker buildx build/.test(s.run ?? '')));
assert.match(publish.steps.find(s => s.id === 'push').run, /transfer-release-oci\.sh copy ghcr/);
assert.match(verify.steps.find(s => s.id === 'readback').run, /transfer-release-oci\.sh readback ghcr/);
const transfer = readFileSync('deploy/d2/transfer-release-oci.sh', 'utf8');
assert.match(transfer, /docker:\/\/ghcr\.io\/ztt928999373-ops\/suanjie-api@\$manifest/);
assert.match(transfer, /skopeo copy --preserve-digests --retry-times 0/);
for (const name of ['ci.yml', 'v1-d2-check.yml', 'v1-security.yml']) {
  assert.deepEqual(load(name).on.push.branches, ['product/v1']);
}
const check = load('v1-d2-check.yml');
assert.equal(check.permissions.packages, undefined);
assert.ok(check.jobs.test.steps.some(s => s.uses === build));
const report = verify.steps.find(s => s.name === '记录 Registry 验收状态');
assert.equal(report.if, 'always()');
const scratch = mkdtempSync(join(tmpdir(), 'd2-report-'));
try {
  for (const [push, read, state] of [
    ['success', 'success', 'REGISTRY_VERIFIED'],
    ['success', 'failure', 'AWAITING_REGISTRY_VERIFICATION'],
    ['failure', 'success', 'REGISTRY_VERIFIED'],
    ['failure', 'failure', 'UNKNOWN'],
    ['cancelled', 'skipped', 'UNKNOWN'],
    ['', 'failure', 'UNKNOWN'],
    ['success', '', 'AWAITING_REGISTRY_VERIFICATION'],
  ]) {
    const summary = join(scratch, 'summary');
    const result = Bun.spawnSync([process.env.D2_TEST_BASH || 'bash', '-ec', report.run], {env: {
      ...process.env, GITHUB_STEP_SUMMARY: summary, RELEASE_SHA: 'a'.repeat(40),
      OCI_MANIFEST: `sha256:${'b'.repeat(64)}`, TRANSFER_OUTCOME: push, READBACK_OUTCOME: read,
    }});
    assert.equal(result.exitCode, read === 'success' ? 0 : 1, result.stderr.toString());
    assert.ok(readFileSync(summary, 'utf8').includes(`## D2 发布状态 ${state}\n`));
    rmSync(summary);
  }
} finally {
  rmSync(scratch, {recursive: true, force: true});
}
console.log('D2 工作流审批、权限、单次构建、Digest 传输及 7 个实际状态汇报用例通过。');
