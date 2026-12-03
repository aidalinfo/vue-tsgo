// Run with: node --test cli/bin/vue-go-tsc.test.js
const { test } = require('node:test');
const assert = require('node:assert');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const {
  parseCodegenArgs,
  resolveProjectConfig,
  withBuildDefaults,
  withCheckerDefaults,
  computeMemoryBudget,
  computeCodegenWorkers,
  computeGoMaxProcs,
  computeGoMemLimit,
  computeHardGoMemLimit,
  measureIdleCpus,
  resolveEnv,
  wantsBudget,
  formatBudget,
  registerInstance,
  cgroupMemoryLimit,
  cgroupCpuLimit,
  usableCpus,
  shouldSampleIdleCpus,
  GiB,
  LOW_MEMORY_BUDGET,
  DEFAULT_MEM_FRACTION,
  MIN_MEM_LIMIT,
  AVAILABLE_MEM_FRACTION,
} = require('./vue-go-tsc');

const machine = { cpus: 16, totalMem: 8 * GiB };

test('computeGoMaxProcs defaults to half of the cores when alone', () => {
  assert.strictEqual(computeGoMaxProcs(16), 8);
  assert.strictEqual(computeGoMaxProcs(16, 1), 8);
  assert.strictEqual(computeGoMaxProcs(4), 2);
});

test('computeGoMaxProcs shares the cores between concurrent runs', () => {
  assert.strictEqual(computeGoMaxProcs(16, 2), 8);
  assert.strictEqual(computeGoMaxProcs(16, 3), 5);
  assert.strictEqual(computeGoMaxProcs(16, 4), 4);
  assert.strictEqual(computeGoMaxProcs(16, 8), 2);
});

test('computeGoMaxProcs never goes below one core', () => {
  assert.strictEqual(computeGoMaxProcs(1), 1);
  assert.strictEqual(computeGoMaxProcs(2, 5), 1);
  assert.strictEqual(computeGoMaxProcs(16, 100), 1);
});

test('computeGoMaxProcs returns null for unknown core counts', () => {
  assert.strictEqual(computeGoMaxProcs(0), null);
  assert.strictEqual(computeGoMaxProcs(NaN), null);
});

test('computeGoMaxProcs takes only the idle cores when the machine is busy', () => {
  assert.strictEqual(computeGoMaxProcs(16, 1, 16), 8, 'an idle machine still caps at half');
  assert.strictEqual(computeGoMaxProcs(16, 1, 5.7), 5);
  assert.strictEqual(computeGoMaxProcs(16, 2, 12), 8);
  assert.strictEqual(computeGoMaxProcs(16, 3, 12), 5, 'fair share still applies');
});

test('computeGoMaxProcs keeps a minimum share on a saturated machine', () => {
  assert.strictEqual(computeGoMaxProcs(16, 1, 0), 2);
  assert.strictEqual(computeGoMaxProcs(4, 1, 0), 1);
  // The floor never exceeds the fair share.
  assert.strictEqual(computeGoMaxProcs(16, 16, 0), 1);
});

function cpuTimes(idle, busy) {
  return { times: { user: busy, nice: 0, sys: 0, idle, irq: 0 } };
}

test('measureIdleCpus converts the idle time delta into idle cores', () => {
  const before = [cpuTimes(0, 0), cpuTimes(0, 0)];
  // Core 0 fully idle, core 1 fully busy: one of two cores idle.
  const after = [cpuTimes(200, 0), cpuTimes(0, 200)];
  assert.strictEqual(measureIdleCpus(before, after, 2), 1);
  // Scaled to the cores usable by the process (CPU affinity).
  assert.strictEqual(measureIdleCpus(before, after, 8), 4);
});

test('measureIdleCpus returns undefined when nothing was measured', () => {
  const same = [cpuTimes(10, 10)];
  assert.strictEqual(measureIdleCpus(same, same, 1), undefined);
  assert.strictEqual(measureIdleCpus([], [], 4), undefined);
});

test('computeGoMemLimit defaults to half of total RAM when alone', () => {
  const total = 8 * GiB;
  const limit = computeGoMemLimit(total);
  assert.strictEqual(limit, Math.floor(total * DEFAULT_MEM_FRACTION)); // 4GiB
  assert.ok(limit < total, 'limit must stay below physical RAM');
  assert.strictEqual(computeGoMemLimit(16 * GiB), 8 * GiB);
  assert.strictEqual(computeGoMemLimit(4 * GiB), 2 * GiB);
});

test('computeGoMemLimit keeps concurrent runs below physical RAM combined', () => {
  const total = 16 * GiB;
  for (const n of [2, 3, 4, 6]) {
    const limit = computeGoMemLimit(total, n);
    assert.ok(limit * n < total, `${n} runs must not overcommit RAM`);
    assert.ok(limit <= computeGoMemLimit(total, n - 1), 'more runs never raise the limit');
  }
});

test('computeGoMemLimit never drops below the minimum ceiling', () => {
  assert.strictEqual(computeGoMemLimit(8 * GiB, 100), MIN_MEM_LIMIT);
  // On a tiny machine the floor itself is capped at half of RAM.
  assert.strictEqual(computeGoMemLimit(1 * GiB, 10), Math.floor(0.5 * GiB));
});

test('computeGoMemLimit leaves memory used by other programs alone', () => {
  const total = 16 * GiB;
  assert.strictEqual(computeGoMemLimit(total, 1, 16 * GiB), 8 * GiB, 'a free machine still caps at half');
  assert.strictEqual(computeGoMemLimit(total, 1, 5 * GiB), Math.floor(5 * GiB * AVAILABLE_MEM_FRACTION));
  assert.strictEqual(computeGoMemLimit(total, 1, 0), MIN_MEM_LIMIT, 'never below the minimum ceiling');
});

test('computeGoMemLimit returns null for unknown/implausible RAM', () => {
  assert.strictEqual(computeGoMemLimit(0), null);
  assert.strictEqual(computeGoMemLimit(-1), null);
  assert.strictEqual(computeGoMemLimit(NaN), null);
});

test('resolveEnv defaults GOMAXPROCS and GOMEMLIMIT (in bytes) when unset', () => {
  const env = resolveEnv({ PATH: '/usr/bin' }, machine);
  assert.strictEqual(env.GOMAXPROCS, '8');
  assert.strictEqual(env.GOMEMLIMIT, String(4 * GiB));
  assert.strictEqual(env.PATH, '/usr/bin', 'existing env is preserved');
});

test('resolveEnv scales down with concurrent runs', () => {
  const env = resolveEnv({}, { ...machine, instances: 4 });
  assert.strictEqual(env.GOMAXPROCS, '4');
  assert.strictEqual(env.GOMEMLIMIT, String(computeGoMemLimit(8 * GiB, 4)));
});

test('resolveEnv adapts to the free CPU and RAM', () => {
  const env = resolveEnv({}, { ...machine, idleCpus: 3.2, availableMem: 2 * GiB });
  assert.strictEqual(env.GOMAXPROCS, '3');
  assert.strictEqual(env.GOMEMLIMIT, String(Math.floor(2 * GiB * AVAILABLE_MEM_FRACTION)));
});

test('resolveEnv never overrides explicit GOMAXPROCS / GOMEMLIMIT', () => {
  const env = resolveEnv({ GOMAXPROCS: '12', GOMEMLIMIT: '6GiB' }, { ...machine, instances: 4 });
  assert.strictEqual(env.GOMAXPROCS, '12');
  assert.strictEqual(env.GOMEMLIMIT, '6GiB');
});

test('resolveEnv lowers GOGC unless GOGC or GOMEMLIMIT is set', () => {
  assert.strictEqual(resolveEnv({}, machine).GOGC, '50');
  assert.strictEqual(resolveEnv({ GOGC: '200' }, machine).GOGC, '200');
  assert.strictEqual('GOGC' in resolveEnv({ GOMEMLIMIT: '6GiB' }, machine), false, 'an explicit ceiling is the user\'s GC tuning');
});

test('resolveEnv leaves values unset when resources are unknown', () => {
  const env = resolveEnv({}, { cpus: 0, totalMem: 0 });
  assert.strictEqual('GOMAXPROCS' in env, false);
  assert.strictEqual('GOMEMLIMIT' in env, false);
});

function tempRegistry() {
  return fs.mkdtempSync(path.join(os.tmpdir(), 'vue-go-tsc-test-'));
}

test('registerInstance counts itself when alone and cleans up', () => {
  const dir = tempRegistry();
  const { instances, unregister } = registerInstance(dir);
  assert.strictEqual(instances, 1);
  assert.deepStrictEqual(fs.readdirSync(dir), [String(process.pid)]);
  unregister();
  assert.deepStrictEqual(fs.readdirSync(dir), []);
});

test('registerInstance counts other live runs', () => {
  const dir = tempRegistry();
  // The parent process is alive for the duration of the test.
  fs.writeFileSync(path.join(dir, String(process.ppid)), String(Date.now()));
  const { instances, unregister } = registerInstance(dir);
  assert.strictEqual(instances, 2);
  unregister();
});

test('registerInstance prunes dead and stale entries', () => {
  const dir = tempRegistry();
  const now = Date.now();
  // A PID that is not running, and a live PID whose entry is days old.
  fs.writeFileSync(path.join(dir, '2147483646'), String(now));
  fs.writeFileSync(path.join(dir, String(process.ppid)), String(now - 3 * 24 * 60 * 60 * 1000));
  fs.writeFileSync(path.join(dir, 'not-a-pid'), '');
  const { instances, unregister } = registerInstance(dir, process.pid, now);
  assert.strictEqual(instances, 1);
  assert.deepStrictEqual(fs.readdirSync(dir).sort(), ['not-a-pid', String(process.pid)].sort());
  unregister();
});

test('registerInstance degrades to alone when the registry is unusable', () => {
  const file = path.join(tempRegistry(), 'file');
  fs.writeFileSync(file, '');
  const { instances, unregister } = registerInstance(path.join(file, 'sub'));
  assert.strictEqual(instances, 1);
  unregister();
});

test('parseCodegenArgs defaults to the Volar codegen and strips the flag', () => {
  assert.deepStrictEqual(parseCodegenArgs(['--noEmit', '-p', 'tsconfig.json']), {
    codegen: 'volar',
    args: ['--noEmit', '-p', 'tsconfig.json'],
  });
  assert.deepStrictEqual(parseCodegenArgs(['--codegen=go', '--noEmit']), { codegen: 'go', args: ['--noEmit'] });
  assert.deepStrictEqual(parseCodegenArgs(['--noEmit', '--codegen', 'go']), { codegen: 'go', args: ['--noEmit'] });
});

test('parseCodegenArgs honors VUE_GO_TSC_CODEGEN, the flag wins', () => {
  assert.strictEqual(parseCodegenArgs([], { VUE_GO_TSC_CODEGEN: 'go' }).codegen, 'go');
  assert.strictEqual(parseCodegenArgs(['--codegen=volar'], { VUE_GO_TSC_CODEGEN: 'go' }).codegen, 'volar');
});

test('parseCodegenArgs rejects unknown modes', () => {
  assert.match(parseCodegenArgs(['--codegen=fast']).error, /invalid codegen mode "fast"/);
  assert.match(parseCodegenArgs(['--codegen']).error, /invalid codegen mode/);
});

test('resolveProjectConfig finds the checked tsconfig', () => {
  const isDir = (p) => !p.endsWith('.json');
  assert.strictEqual(resolveProjectConfig(['--noEmit'], '/app', isDir), '/app/tsconfig.json');
  assert.strictEqual(resolveProjectConfig(['-p', '.nuxt/tsconfig.shared.json'], '/app', isDir), '/app/.nuxt/tsconfig.shared.json');
  assert.strictEqual(resolveProjectConfig(['--project', 'sub'], '/app', isDir), '/app/sub/tsconfig.json');
  assert.strictEqual(resolveProjectConfig(['--project=/abs/tsconfig.json'], '/app', isDir), '/abs/tsconfig.json');
  assert.strictEqual(resolveProjectConfig(['-b', 'packages/a', '--noEmit'], '/app', isDir), '/app/packages/a/tsconfig.json');
  assert.strictEqual(resolveProjectConfig(['-b', '--noEmit'], '/app', isDir), '/app/tsconfig.json');
});

test('computeCodegenWorkers uses half the cores, capped at 2, and fits the free memory', () => {
  assert.strictEqual(computeCodegenWorkers(8, 32 * GiB), 2);
  assert.strictEqual(computeCodegenWorkers(4, 32 * GiB), 2);
  assert.strictEqual(computeCodegenWorkers(1, 32 * GiB), 1);
  assert.strictEqual(computeCodegenWorkers(8, 3 * GiB), 1, '1/8 of 3 GiB fits one 200 MB worker');
  assert.strictEqual(computeCodegenWorkers(8, 0), 2, 'unknown free memory: cores only');
});

test('resolveEnv wires the Volar codegen and reserves its memory', () => {
  const volar = { pluginEntry: '/pkg/volar/plugin.mjs', nodePath: '/usr/bin/node', tsconfig: '/app/tsconfig.json' };
  const env = resolveEnv({}, { ...machine, codegen: 'volar', volar, availableMem: 8 * GiB });
  assert.strictEqual(env.GOLAR_PLUGIN, 'vue');
  assert.strictEqual(env.GOLAR_PLUGIN_WORKERS, '2');
  assert.strictEqual(env.GOLAR_VUE_PLUGIN_ENTRY, volar.pluginEntry);
  assert.strictEqual(env.GOLAR_NODE, volar.nodePath);
  assert.strictEqual(env.GOLAR_VUE_TSCONFIG, volar.tsconfig);
  const goLimit = Number(resolveEnv({}, { ...machine, availableMem: 8 * GiB }).GOMEMLIMIT);
  assert.strictEqual(Number(env.GOMEMLIMIT), goLimit - 200 * 1024 ** 2 * 3, 'base + 2 workers reserved');
});

test('resolveEnv with the Go codegen never enables the plugin', () => {
  const env = resolveEnv({ GOLAR_PLUGIN: 'vue' }, { ...machine, codegen: 'go' });
  assert.strictEqual('GOLAR_PLUGIN' in env, false);
});

function fakeCgroupFs(files) {
  return (p) => {
    if (!(p in files)) {
      throw Object.assign(new Error(`ENOENT: ${p}`), { code: 'ENOENT' });
    }
    return files[p];
  };
}

test('cgroupMemoryLimit finds a v2 limit set on a parent cgroup', () => {
  const read = fakeCgroupFs({
    '/proc/self/cgroup': '0::/seve.slice/job-42/step\n',
    '/sys/fs/cgroup/seve.slice/job-42/step/memory.max': 'max\n',
    '/sys/fs/cgroup/seve.slice/job-42/step/memory.current': String(1 * GiB),
    '/sys/fs/cgroup/seve.slice/job-42/memory.max': String(8 * GiB),
    '/sys/fs/cgroup/seve.slice/job-42/memory.current': String(3 * GiB),
    '/sys/fs/cgroup/seve.slice/memory.max': String(15 * GiB),
    '/sys/fs/cgroup/memory.max': 'max',
  });
  assert.deepStrictEqual(cgroupMemoryLimit(read), { limit: 8 * GiB, usage: 3 * GiB });
});

test('cgroupMemoryLimit honors memory.high and cgroup v1', () => {
  const v2 = fakeCgroupFs({
    '/proc/self/cgroup': '0::/job\n',
    '/sys/fs/cgroup/job/memory.max': String(10 * GiB),
    '/sys/fs/cgroup/job/memory.high': String(8 * GiB),
  });
  assert.deepStrictEqual(cgroupMemoryLimit(v2), { limit: 8 * GiB, usage: undefined });
  const v1 = fakeCgroupFs({
    '/proc/self/cgroup': '12:cpu,cpuacct:/docker/abc\n4:memory:/docker/abc\n',
    '/sys/fs/cgroup/memory/docker/abc/memory.limit_in_bytes': String(6 * GiB),
    '/sys/fs/cgroup/memory/docker/abc/memory.usage_in_bytes': String(1 * GiB),
    '/sys/fs/cgroup/memory/memory.limit_in_bytes': '9223372036854771712',
  });
  assert.deepStrictEqual(cgroupMemoryLimit(v1), { limit: 6 * GiB, usage: 1 * GiB });
});

test('cgroupMemoryLimit is undefined without a limit or outside Linux', () => {
  assert.strictEqual(cgroupMemoryLimit(fakeCgroupFs({})), undefined);
  const unlimited = fakeCgroupFs({ '/proc/self/cgroup': '0::/\n', '/sys/fs/cgroup/memory.max': 'max\n' });
  assert.strictEqual(cgroupMemoryLimit(unlimited), undefined);
});

test('resolveEnv follows a hard cgroup limit instead of the free RAM', () => {
  const env = resolveEnv({}, { ...machine, totalMem: 10 * GiB, availableMem: 5 * GiB, hardLimit: 8 * GiB });
  assert.strictEqual(Number(env.GOMEMLIMIT), computeHardGoMemLimit(8 * GiB));
  assert.strictEqual(computeHardGoMemLimit(8 * GiB), Math.floor(8 * GiB * 0.9));
  assert.strictEqual(computeHardGoMemLimit(8 * GiB, 2), Math.floor(8 * GiB * 0.9 / 2));
  const volar = resolveEnv({ GOLAR_PLUGIN_WORKERS: '1' }, { ...machine, hardLimit: 8 * GiB, codegen: 'volar' });
  assert.strictEqual(Number(volar.GOMEMLIMIT), computeHardGoMemLimit(8 * GiB) - 200 * 1024 ** 2 * 2, 'Volar memory reserved');
  const explicit = resolveEnv({ GOMEMLIMIT: '5GiB' }, { ...machine, hardLimit: 8 * GiB });
  assert.strictEqual(explicit.GOMEMLIMIT, '5GiB');
  assert.strictEqual(computeHardGoMemLimit(undefined), null);
});

test('wantsBudget follows the tsc performance flags and VUE_GO_TSC_VERBOSE', () => {
  assert.strictEqual(wantsBudget(['--noEmit']), false);
  assert.strictEqual(wantsBudget(['--noEmit', '--extendedDiagnostics']), true);
  assert.strictEqual(wantsBudget(['--diagnostics']), true);
  assert.strictEqual(wantsBudget([], { VUE_GO_TSC_VERBOSE: '1' }), true);
  assert.strictEqual(wantsBudget([], { VUE_GO_TSC_VERBOSE: '0' }), false);
});

test('formatBudget reports the resolved budget and what it came from', () => {
  const resources = { cpus: 8, idleCpus: 0.4, instances: 2, totalMem: 8 * GiB, availableMem: 6 * GiB, hardLimit: 8 * GiB, codegen: 'volar' };
  const resolved = resolveEnv({}, resources);
  const line = formatBudget({}, resolved, resources);
  assert.strictEqual(
    line,
    `vue-go-tsc: GOMAXPROCS=1, GOMEMLIMIT=${(Number(resolved.GOMEMLIMIT) / GiB).toFixed(1)} GiB, GOGC=50, codegen=volar, workers=1, ` +
      'from 8 cores, 0.4 idle, 2 run(s), RAM 8.0 GiB (6.0 GiB available), cgroup limit 8.0 GiB'
  );
});

test('formatBudget marks explicit values and keeps their syntax', () => {
  const env = { GOMAXPROCS: '4', GOMEMLIMIT: '5GiB' };
  const resources = { cpus: 16, totalMem: 32 * GiB, codegen: 'go' };
  const line = formatBudget(env, resolveEnv(env, resources), resources);
  assert.ok(line.startsWith('vue-go-tsc: GOMAXPROCS=4 (set), GOMEMLIMIT=5GiB (set), GOGC=default, codegen=go, from 16 cores, 1 run(s)'), line);
  assert.ok(!line.includes('workers='), 'no workers without the Volar codegen');
  assert.ok(!line.includes('cgroup'), 'no cgroup limit reported when there is none');
});

test('cgroupCpuLimit finds the tightest quota on the cgroup or a parent (v2)', () => {
  const read = fakeCgroupFs({
    '/proc/self/cgroup': '0::/seve.slice/job-42/step\n',
    '/sys/fs/cgroup/seve.slice/job-42/step/cpu.max': 'max 100000\n',
    '/sys/fs/cgroup/seve.slice/job-42/cpu.max': '250000 100000\n',
    '/sys/fs/cgroup/seve.slice/cpu.max': '800000 100000\n',
  });
  assert.strictEqual(cgroupCpuLimit(read), 2.5);
});

test('cgroupCpuLimit reads cgroup v1 and ignores unlimited quotas', () => {
  const v1 = fakeCgroupFs({
    '/proc/self/cgroup': '12:cpu,cpuacct:/docker/abc\n4:memory:/docker/abc\n',
    '/sys/fs/cgroup/cpu,cpuacct/docker/abc/cpu.cfs_quota_us': '200000',
    '/sys/fs/cgroup/cpu,cpuacct/docker/abc/cpu.cfs_period_us': '100000',
    '/sys/fs/cgroup/cpu,cpuacct/cpu.cfs_quota_us': '-1',
    '/sys/fs/cgroup/cpu,cpuacct/cpu.cfs_period_us': '100000',
  });
  assert.strictEqual(cgroupCpuLimit(v1), 2);
  const unlimited = fakeCgroupFs({ '/proc/self/cgroup': '0::/\n', '/sys/fs/cgroup/cpu.max': 'max 100000\n' });
  assert.strictEqual(cgroupCpuLimit(unlimited), undefined);
  assert.strictEqual(cgroupCpuLimit(fakeCgroupFs({})), undefined);
});

test('usableCpus applies the CPU quota, rounded up', () => {
  assert.strictEqual(usableCpus(8, undefined), 8);
  assert.strictEqual(usableCpus(8, 2.5), 3);
  assert.strictEqual(usableCpus(8, 0.5), 1);
  assert.strictEqual(usableCpus(4, 16), 4);
});

test('shouldSampleIdleCpus samples only outside a CI job cgroup', () => {
  assert.strictEqual(shouldSampleIdleCpus({}), true, 'developer machine');
  assert.strictEqual(shouldSampleIdleCpus({}, { memoryLimit: 8 * GiB }), false, 'memory-limited job');
  assert.strictEqual(shouldSampleIdleCpus({}, { cpuQuota: 4 }), false, 'CPU-limited job');
  assert.strictEqual(shouldSampleIdleCpus({ GOMAXPROCS: '2' }), false, 'explicit GOMAXPROCS');
  // Without the sample, a job on an 8-core runner keeps half of the cores
  // instead of falling to one whenever another job is running.
  assert.strictEqual(computeGoMaxProcs(8, 1, undefined), 4);
});

test('withBuildDefaults builds one project at a time unless --builders is given', () => {
  assert.deepStrictEqual(withBuildDefaults(['-b', '--noEmit']), ['-b', '--noEmit', '--builders', '1']);
  assert.deepStrictEqual(withBuildDefaults(['--build', 'tsconfig.json']), ['--build', 'tsconfig.json', '--builders', '1']);
  assert.deepStrictEqual(withBuildDefaults(['-b', '--builders', '4']), ['-b', '--builders', '4']);
  assert.deepStrictEqual(withBuildDefaults(['--noEmit', '-p', 'tsconfig.json']), ['--noEmit', '-p', 'tsconfig.json']);
});

test('withCheckerDefaults uses 2 checkers under the low memory budget unless set', () => {
  const low = 8 * GiB;
  assert.ok(low < LOW_MEMORY_BUDGET);
  assert.deepStrictEqual(withCheckerDefaults(['--noEmit'], low), ['--noEmit', '--checkers', '2']);
  assert.deepStrictEqual(withCheckerDefaults(['--noEmit'], 16 * GiB), ['--noEmit']);
  assert.deepStrictEqual(withCheckerDefaults(['--noEmit'], undefined), ['--noEmit'], 'unknown budget: tsgo default');
  assert.deepStrictEqual(withCheckerDefaults(['--checkers', '4'], low), ['--checkers', '4']);
  assert.deepStrictEqual(withCheckerDefaults(['--singleThreaded'], low), ['--singleThreaded']);
  assert.deepStrictEqual(withCheckerDefaults(['--lsp', '--stdio'], low), ['--lsp', '--stdio']);
});

test('computeMemoryBudget shares the RAM and never exceeds what is available', () => {
  assert.strictEqual(computeMemoryBudget(16 * GiB), 16 * GiB);
  assert.strictEqual(computeMemoryBudget(16 * GiB, 2), 8 * GiB);
  assert.strictEqual(computeMemoryBudget(21 * GiB, 1, 4.5 * GiB), 4.5 * GiB, 'big cgroup, little free memory');
  assert.strictEqual(computeMemoryBudget(16 * GiB, 1, 0), 16 * GiB, 'unknown free memory');
  assert.strictEqual(computeMemoryBudget(0), undefined);
});

test('resolveEnv resolves a relative codegen cache directory', () => {
  const env = resolveEnv({ GOLAR_VUE_CACHE_DIR: 'node_modules/.cache/vue-codegen' }, { ...machine, codegen: 'volar' });
  assert.strictEqual(env.GOLAR_VUE_CACHE_DIR, path.resolve('node_modules/.cache/vue-codegen'));
});
