import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {createRequire} from 'node:module';
const load = name => Bun.YAML.parse(readFileSync(`.github/workflows/${name}`, 'utf8'));
const workflow = load('v1-d2-ghcr.yml');
assert.deepEqual(Object.keys(workflow.on), ['workflow_dispatch']);
assert.equal(workflow.jobs.publish.environment.name, 'd2-ghcr-release');
assert.equal(workflow.jobs.publish.needs, 'qualification');
assert.equal(workflow.jobs.publish.permissions.packages, 'write');
assert.equal(workflow.jobs.qualification.permissions.packages, undefined);
assert.equal(workflow.permissions.packages, undefined);
const steps = workflow.jobs.publish.steps;
const push = steps.find(step => step.id === 'push');
const d2Check = load('v1-d2-check.yml');
const localBuild = 'bash .github/automation/ghcr-build-local.sh';
const preflight = steps.findIndex(step => step.run?.trim() === localBuild);
assert.ok(preflight >= 0 && preflight < steps.indexOf(push));
assert.equal(steps[preflight].id, 'artifact');
assert.equal(steps[preflight]['continue-on-error'], undefined);
assert.equal(workflow.jobs.publish.env.D2_LOCAL_EVIDENCE, undefined);
assert.equal(steps[preflight].env.D2_LOCAL_EVIDENCE, '${{ runner.temp }}/d2-local');
assert.equal(d2Check.jobs.test.steps.find(step => step.run?.includes(localBuild)).env.D2_LOCAL_EVIDENCE, steps[preflight].env.D2_LOCAL_EVIDENCE);
assert.equal(steps[preflight].if, undefined);
assert.equal(push.if, undefined);
assert.match(workflow.jobs.publish.if, /github\.run_attempt == '1'/);
assert.match(workflow.jobs.qualification.if, /github\.run_attempt == '1'/);
assert.equal(steps.slice(0, steps.indexOf(push)).some(step => step.env?.GHCR_TOKEN || step.uses?.includes('login-action')), false);
assert.ok(steps.slice(preflight + 1, steps.indexOf(push)).some(step => step.with?.script?.includes('release.releaseGate')));
for (const [key, name] of [['ARCHIVE','archive'], ['MANIFEST','manifest'], ['CONFIG','config']]) {
  assert.equal(push.env[`D2_${key}_DIGEST`], '${{ steps.artifact.outputs.' + name + 'Digest }}');
}
assert.equal(push.run, 'python3 .github/automation/ghcr-oci-release.py publish "$D2_LOCAL_EVIDENCE" "$RELEASE_SHA"');
assert.equal(d2Check.jobs.test['runs-on'], workflow.jobs.publish['runs-on']);
const buildxAction = job => job.steps.find(step => step.uses?.startsWith('docker/setup-buildx-action@')).uses;
assert.equal(buildxAction(d2Check.jobs.test), buildxAction(workflow.jobs.publish));
const localScript = readFileSync('.github/automation/ghcr-build-local.sh', 'utf8');
assert.match(localScript, /type=oci,oci-mediatypes=true,compression=gzip/);
assert.match(localScript, /ghcr-oci-release\.py verify/);
assert.doesNotMatch(localScript, /--push|push=true|docker (?:login|push)/);
assert.equal(steps.find(step => step.name?.includes('始终记录')).if, 'always()');
assert.match(steps.find(step => step.name?.includes('始终记录')).with.script, /core\.setFailed/);
for (const name of ['ci.yml', 'v1-d2-check.yml', 'v1-security.yml']) {
  assert.deepEqual(load(name).on.push.branches, ['product/v1']);
}
assert.equal(load('v1-d2-check.yml').permissions.packages, undefined);
// Execute the actual final-report script without credentials, filesystem state
// or Registry access. This catches step-level failure swallowing, not just the
// publicationState helper's classification.
const requireLocal = createRequire(import.meta.url);
const release = requireLocal('./ghcr-release.cjs');
const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
const report = new AsyncFunction('require', 'process', 'core', 'context', steps.find(step => step.name?.includes('始终记录')).with.script);
const manifest = 'sha256:' + '1'.repeat(64);
const config = 'sha256:' + '2'.repeat(64);
for (const [attempted, outcome, remote, state, failed] of [
  [false, 'skipped', false, '未执行推送', false],
  [false, 'failure', false, '未执行推送', true],
  [true, 'success', false, '推送命令成功但 Digest 未验证', true],
  [true, 'failure', false, '推送状态未知', true],
  [true, 'cancelled', false, '推送状态未知', true],
  [true, 'success', true, 'Registry 已验证发布', false],
  [true, 'failure', true, 'Registry 已验证发布', true],
  [true, 'success', 'bad-marker', '推送命令成功但 Digest 未验证', true],
]) {
  let summary = '', didFail = false, verifyCalls = 0;
  const mockRequire = name => name === 'node:fs'
    ? {existsSync: () => attempted, readFileSync: () => remote === 'bad-marker' ? config : manifest}
    : {...release, async verifyRemoteDigest(args) {
        verifyCalls++;
        assert.equal(args.digest, manifest);
        assert.equal(args.configDigest, config);
        if (!remote) throw Error('synthetic registry verification failure');
        return `mock@${manifest}`;
      }};
  await report(mockRequire, {env: {RELEASE_SHA: 'a'.repeat(40), PUSH_OUTCOME: outcome,
    D2_MANIFEST_DIGEST: manifest, D2_CONFIG_DIGEST: config, RUNNER_TEMP: '/test'}}, {
    summary: {addRaw(s) {summary += s;return this;}, async write() {}},
    setFailed() {didFail = true;},
  }, {actor: 'synthetic'});
  assert.ok(summary.includes(state));
  assert.equal(didFail, failed);
  assert.equal(verifyCalls, Number(attempted && remote !== 'bad-marker'));
}
console.log('D2 workflow structure and 8 executed publication status cases passed.');
