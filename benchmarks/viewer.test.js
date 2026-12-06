'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const { parseHistory, parseLoad, renderRun, loadArchive, loadFiles } = require('./viewer.js');

test('history keeps fenced headings in output and returns newest runs first', () => {
  const text = [
    'ignored preamble', '## first', 'Command: `go test`', 'Status: success (exit 0)',
    '````', 'pkg: example/pkg', '## not a run', 'BenchmarkFirst-8  10  12 ns/op', '````',
    '## second', 'Command: `go test -bench .`', 'Status: failed (exit 1)',
    '```', 'BenchmarkSecond-8  2  4 ns/op', '```'
  ].join('\n');
  const runs = parseHistory(text, 'history.md');
  assert.deepEqual(runs.map(r => r.title), ['second', 'first']);
  assert.equal(runs[0].status, 'failed (exit 1)');
  assert.equal(runs[0].command, 'go test -bench .');
  assert.equal(runs[0].incomplete, false);
  assert.equal(runs[1].source, 'history.md');
  assert.equal(runs[1].incomplete, false);
  assert.match(runs[1].raw, /## not a run/);
  assert.deepEqual(runs[1].metrics, [{ label: 'example/pkg / BenchmarkFirst-8', value: '12 ns/op' }]);
});

test('history marks missing fields and unclosed output incomplete', () => {
  const runs = parseHistory('## missing\nStatus: success\n## open\nCommand: `go test`\nStatus: failed\n```\npartial', 'broken');
  assert.deepEqual(runs.map(r => [r.title, r.incomplete]), [['open', true], ['missing', true]]);
  assert.deepEqual(parseHistory('not a history\n```\noutput', 'bad'), []);
});

test('history excludes metrics after an indented closing fence', () => {
  const text = ['## run', 'Command: `go test`', 'Status: success', '```',
    'BenchmarkInside-8  5  10 ns/op', '  ```', 'BenchmarkOutside-8  5  20 ns/op'].join('\n');
  const [run] = parseHistory(text, 'history');
  assert.deepEqual(run.metrics.map(metric => metric.label), ['BenchmarkInside-8']);
});

test('history accepts shorter backtick lines inside a longer output fence', () => {
  const text = ['## run', 'Command: `go test`', 'Status: success', '````', '```',
    'pkg: example/pkg', 'BenchmarkAfter-8  5  10 ns/op', '````'].join('\n');
  const [run] = parseHistory(text, 'history');
  assert.equal(run.incomplete, false);
  assert.deepEqual(run.metrics, [{ label: 'example/pkg / BenchmarkAfter-8', value: '10 ns/op' }]);
});

test('dual CPU reports isolate fenced metrics and ignore fake headings', () => {
  const text = ['## 2026-01-01', '### 2 CPUs', 'Status: success (exit 0)', '````',
    'pkg: two', '### 4 CPUs', 'Status: failed', '## fake run', 'BenchmarkTwo-2  1  2 ns/op', 'BENCH_WORKER_COMPLETE', '````',
    '### 4 CPUs', 'Status: success (exit 0)', '```', 'BenchmarkFour-4  1  4 ns/op', 'BENCH_WORKER_COMPLETE', '```' ].join('\n');
  const runs = parseHistory(text, 'new.md');
  assert.equal(runs.length, 1);
  const [run] = runs;
  assert.equal(run.status, 'Success');
  assert.equal(run.incomplete, false);
  assert.deepEqual(run.sections.map(s => [s.title, s.metrics.map(m => m.label)]), [
    ['2 CPUs', ['two / BenchmarkTwo-2']], ['4 CPUs', ['BenchmarkFour-4']]
  ]);
  assert.equal(loadArchive([{ name: 'new.md', markdown: text }]).micro.length, 1);
});

test('dual CPU aggregate cannot pass failed, missing or incomplete sections', () => {
  const good = '### 2 CPUs\nStatus: success (exit 0)\n```\nPASS\n```\n';
  for (const [tail, status] of [
    ['### 4 CPUs\nStatus: failed (exit 1)\n```\nFAIL\n```', 'Failed'],
    ['', 'Incomplete'],
    ['### 4 CPUs\nStatus: success (exit 0)\n```\npartial', 'Incomplete'],
    ['### 4 CPUs\nStatus: unknown\n```\nPASS\n```', 'Incomplete'],
    ['### 4 CPUs\nStatus: success (exit 1)\n```\nFAIL\n```', 'Failed']
  ]) {
    const [run] = parseHistory('## report\n' + good + tail, 'x');
    assert.equal(run.status, status);
    if (status === 'Incomplete') assert.equal(run.incomplete, true);
  }
});

test('imported paired success requires benchmark rows and completion marker in each fenced output', async () => {
  const section = (cpu, output) => `### ${cpu} CPUs\nStatus: success (exit 0)\n\`\`\`\n${output}\n\`\`\`\n`;
  const complete = 'BenchmarkExample-2  1  10 ns/op\nBENCH_WORKER_COMPLETE';
  const cases = [
    ['', 'empty output'],
    ['BENCH_WORKER_COMPLETE', 'missing benchmark'],
    ['BenchmarkExample-4  1  10 ns/op', 'missing marker'],
    ['BenchmarkExample-4  0  10 ns/op\nBENCH_WORKER_COMPLETE', 'zero iterations']
  ];
  for (const [output, label] of cases) {
    const text = '## report\n' + section(2, complete) + section(4, output);
    const { micro } = await loadFiles([{ name: 'paired.md', text: async () => text }]);
    assert.equal(micro[0].status, 'Incomplete', label);
    assert.equal(micro[0].sections[1].incomplete, true, label);
  }
  const [delayed] = parseHistory('## report\n' + section(2, complete) + section(4, 'BenchmarkExample-4  1  10 ns/op\nBENCH_WORKER_COMPLETE\ndelayed stderr'), 'x');
  assert.equal(delayed.status, 'Success');
  const empty = '## report\n' + section(2, '') + section(4, '');
  const { micro } = await loadFiles([{ name: 'empty.md', text: async () => empty }]);
  assert.equal(micro[0].status, 'Incomplete');
  assert.deepEqual(micro[0].sections.map(part => part.incomplete), [true, true]);
  const [legacy] = parseHistory('## legacy\nCommand: `go test`\nStatus: success\n```\nPASS\n```', 'legacy.md');
  assert.equal(legacy.incomplete, false);
});

test('dual CPU rendering uses isolated sections and text only', () => {
  class Node {
    constructor(tag) { this.tag = tag; this.children = []; this.attributes = {}; this.classList = { add() {} }; }
    append(...children) { this.children.push(...children); }
    setAttribute(name, value) { this.attributes[name] = value; }
    set innerHTML(value) { throw new Error(`unexpected HTML parsing: ${value}`); }
  }
  const previous = global.document;
  global.document = { createElement: tag => new Node(tag) };
  try {
    const payload = '<img src=x onerror=alert(1)>';
    const [run] = parseHistory(`## ${payload}\n### 2 CPUs\nStatus: success\n\`\`\`\nBenchmarkTwo-2  1  ${payload}\n\`\`\`\n### 4 CPUs\nStatus: failed\n\`\`\`\nBenchmarkFour-4  1  4 ns/op\n\`\`\``, payload);
    const card = renderRun(run);
    const sections = card.children.filter(child => child.tag === 'section');
    assert.equal(sections.length, 2);
    const flatten = node => [node, ...node.children.flatMap(flatten)];
    const first = flatten(sections[0]), second = flatten(sections[1]);
    assert.ok(first.some(node => node.textContent === '2 CPUs'));
    assert.ok(second.some(node => node.textContent === '4 CPUs'));
    assert.ok(first.some(node => node.textContent === payload));
    assert.ok(first.some(node => node.textContent === 'BenchmarkTwo-2'));
    assert.ok(!second.some(node => node.textContent === 'BenchmarkTwo-2'));
    assert.ok(second.some(node => node.textContent === 'failed'));
    assert.ok(!flatten(card).some(node => node.tag === 'img'));
  } finally {
    if (previous === undefined) delete global.document;
    else global.document = previous;
  }
});

test('machine preamble is bounded, typed and independent of status', () => {
  const machine = { version: 1, runtime: { go_version: 'go1.25', os: 'linux', arch: 'amd64', logical_cpus: 8, cpu_model: '<img>' },
    cgroup_v2: { cpu_max: 'max 100000', memory_max: null }, operator_reported_host: { cpu_model: null, logical_cpus: null, ram_mib: null, os: null, arch: null },
    inherited_go_settings: { gomaxprocs: null, gomemlimit: null, gogc: null } };
  const line = `Machine-v1: ${JSON.stringify(machine)}`;
  const parse = preamble => parseHistory(`## run\n${preamble}\nCommand: go test\nStatus: success\n\`\`\`\nPASS\n\`\`\``, 'x')[0];
  assert.deepEqual(parse(line).machine, machine);
  class Node {
    constructor(tag) { this.tag = tag; this.children = []; this.classList = { add() {} }; }
    append(...children) { this.children.push(...children); }
    setAttribute() {}
    set innerHTML(value) { throw new Error(`unexpected HTML parsing: ${value}`); }
  }
  const previous = global.document;
  global.document = { createElement: tag => new Node(tag) };
  try {
    const flatten = node => [node, ...node.children.flatMap(flatten)];
    const nodes = flatten(renderRun(parse(line)));
    assert.ok(nodes.some(node => node.textContent === 'CPU: <img> (runtime observation)'));
    assert.ok(!nodes.some(node => node.tag === 'img'));
  } finally {
    if (previous === undefined) delete global.document;
    else global.document = previous;
  }
  for (const invalid of [line + '\n' + line, 'Machine-v1: {', line.replace('"version":1', '"version":2'),
    line.replace('"logical_cpus":8', '"logical_cpus":"8"'), line.replace('<img>', 'x'.repeat(257))]) {
    const run = parse(invalid);
    assert.equal(run.machine, null);
    assert.equal(run.status, 'success');
    assert.equal(run.incomplete, false);
  }
  assert.equal(parseHistory(`## run\nCommand: go test\nStatus: success\n\`\`\`\n${line}\n\`\`\``, 'x')[0].machine, null);
  assert.equal(parseHistory(`## run\n### 2 CPUs\n${line}`, 'x')[0].machine, null);
});

test('closed recognizable Go transcripts isolate and reject conflicting observations', () => {
  const block = cpu => `\`\`\`\ngoos: linux\ngoarch: amd64\npkg: example\ncpu: ${cpu}\nBenchmarkTest-2  1  2 ns/op\nBENCH_WORKER_COMPLETE\n\`\`\``;
  const [legacy] = parseHistory(`## old\nCommand: go test\nStatus: success\n${block('CPU A')}`, 'x');
  assert.equal(legacy.transcript.cpu, 'CPU A');
  const [conflict] = parseHistory(`## old\n${block('CPU A')}\n${block('CPU B')}`, 'x');
  assert.equal(conflict.transcript.cpu, null);
  assert.equal(conflict.transcript.goos, 'linux');
  const [spoof] = parseHistory('## x\n```\ncpu: fake\n```\n```\npkg: x\ncpu: unclosed\nBenchmarkX 1 2 ns/op', 'x');
  assert.equal(spoof.transcript.cpu, null);
  const [paired] = parseHistory(`## paired\n### 2 CPUs\nStatus: success\n${block('CPU A')}\n### 4 CPUs\nStatus: success\n${block('CPU B')}`, 'x');
  assert.deepEqual(paired.sections.map(part => part.transcript.cpu), ['CPU A', 'CPU B']);
  assert.equal(paired.status, 'Success');
});

test('inline machine JSON rejects duplicate escaped keys and unsafe format controls', () => {
  const machine = { version: 1, runtime: { go_version: 'go1', os: 'linux', arch: 'amd64', logical_cpus: 2, cpu_model: 'CPU`model' },
    cgroup_v2: { cpu_max: null, memory_max: null }, operator_reported_host: { cpu_model: null, logical_cpus: null, ram_mib: null, os: null, arch: null },
    inherited_go_settings: { gomaxprocs: null, gomemlimit: null, gogc: null } };
  const json = JSON.stringify(machine).replace('`', '\\u0060');
  const parse = value => parseHistory(`## run\nMachine-v1: ${value}\nStatus: success\nCommand: go test\n\`\`\`\nPASS\n\`\`\``, 'x')[0];
  assert.equal(parse('`' + json + '`').machine.runtime.cpu_model, 'CPU`model');
  assert.equal(parse(json).machine.runtime.cpu_model, 'CPU`model');
  const invalid = [json.replace('"version":1', '"version":1,"version":1'),
    json.replace('"os":"linux"', '"os":"linux","\\u006fs":"linux"'),
    json.replace('"cgroup_v2":{', '"extra":[{"x":1,"x":2}],"cgroup_v2":{'),
    json.replace('CPU\\u0060model', 'CPU\\u202emodel'), json.replace('CPU\\u0060model', 'CPU\\u2028model'),
    '`' + json.replace('\\u0060', '`') + '`'];
  for (const value of invalid) {
    const run = parse(value);
    assert.equal(run.machine, null, value);
    assert.equal(run.status, 'success');
    assert.equal(run.incomplete, false);
  }
});

test('legacy metadata requires a coherent package header before its benchmark', () => {
  const run = output => parseHistory(`## run\n\`\`\`\n${output}\n\`\`\``, 'x')[0].transcript;
  const benchmark = 'BenchmarkX-2  1  2 ns/op';
  assert.equal(run(`cpu: spoof\ngoos: linux\ngoarch: amd64\npkg: x\n${benchmark}`).cpu, null);
  assert.equal(run(`goos: linux\ngoarch: amd64\npkg: x\ncpu: spoof\nnoise\n${benchmark}`).cpu, null);
  assert.equal(run(`goos: linux\ngoarch: amd64\npkg: x\ncpu: bad\\u202e\n${benchmark}`.replace('\\u202e', '\u202e')).cpu, null);
  assert.equal(run(`goos: linux\ngoarch: amd64\npkg: x\ncpu: valid\n${benchmark}`).cpu, 'valid');
});

test('file limits reject known oversized files before reading and preserve size-less mocks', async () => {
  let reads = 0;
  const file = (name, size) => ({ name, size, text: async () => { reads++; return '## run'; } });
  const files = [file('large', 16 * 1024 * 1024 + 1), ...Array.from({ length: 5 }, (_, i) => file(String(i), 16 * 1024 * 1024)),
    { name: 'mock', text: async () => '## mock' }];
  const result = await loadFiles(files);
  assert.equal(reads, 4);
  assert.equal(result.errors.length, 2);
  assert.ok(result.micro.some(run => run.title === 'mock'));
});

test('machine fields follow writer numeric, text and setting boundaries', () => {
  const base = { version: 1, runtime: { go_version: 'go1', os: 'linux', arch: 'amd64', logical_cpus: 2, cpu_model: null },
    cgroup_v2: { cpu_max: 'max 100000', memory_max: '0' }, operator_reported_host: { cpu_model: null, logical_cpus: 1048576, ram_mib: 2 ** 40, os: null, arch: null },
    inherited_go_settings: { gomaxprocs: '+1048576', gomemlimit: '8388607TiB', gogc: '-2147483648' } };
  const parse = value => parseHistory(`## run\nMachine-v1: ${JSON.stringify(value)}\nCommand: go test\nStatus: success\n\`\`\`\nPASS\n\`\`\``, 'x')[0].machine;
  assert.ok(parse(base));
  for (const [group, key, value] of [
    ['cgroup_v2', 'cpu_max', '0 100'], ['cgroup_v2', 'cpu_max', 'max 0'], ['cgroup_v2', 'cpu_max', 'max  10'],
    ['cgroup_v2', 'cpu_max', '18446744073709551616 10'], ['cgroup_v2', 'memory_max', '00'],
    ['cgroup_v2', 'memory_max', '18446744073709551616'], ['operator_reported_host', 'logical_cpus', 1048577],
    ['operator_reported_host', 'ram_mib', 2 ** 40 + 1], ['operator_reported_host', 'os', 'é'.repeat(65)],
    ['operator_reported_host', 'cpu_model', '   '], ['inherited_go_settings', 'gomaxprocs', '0'],
    ['inherited_go_settings', 'gomaxprocs', '1048577'], ['inherited_go_settings', 'gogc', '2147483648'],
    ['inherited_go_settings', 'gogc', '1.5'], ['inherited_go_settings', 'gomemlimit', '9223372036854775808'],
    ['inherited_go_settings', 'gomemlimit', '8192PiB']
  ]) {
    const modified = structuredClone(base);
    modified[group][key] = value;
    assert.equal(parse(modified), null, `${group}.${key}: ${value}`);
  }
  for (const value of ['off', '0', '9223372036854775807', '8191PiB']) {
    const modified = structuredClone(base);
    modified.inherited_go_settings.gomemlimit = value;
    assert.equal(!!parse(modified), value !== '8191PiB', value);
  }
});

test('fences with info, tildes, indentation and longer closers isolate metadata and headings', () => {
  const machine = 'Machine-v1: {"version":1}';
  for (const [open, close] of [['```go', '  ````'], [' ~~~text', ' ~~~~'], ['  ````go', '   `````']]) {
    const text = `## run\nCommand: go test\nStatus: success\n${open}\n${machine}\n## fake\n### 2 CPUs\nStatus: failed\nBenchmarkX-2  1  2 ns/op\n${close}\n## next`;
    const runs = parseHistory(text, 'x');
    assert.deepEqual(runs.map(run => run.title), ['next', 'run']);
    assert.equal(runs[1].machine, null);
    assert.equal(runs[1].status, 'success');
    assert.equal(runs[1].incomplete, false);
    assert.equal(runs[1].metrics.length, 1);
  }
  assert.deepEqual(parseHistory('~~~md\n## fake\n~~~\n## real', 'x').map(run => run.title), ['real']);
});

test('verbose transcript metadata requires a matching positive measured benchmark in a closed fence', () => {
  const output = tail => parseHistory(`## run\n~~~go\ngoos: linux\ngoarch: amd64\npkg: x\ncpu: real\n${tail}\n~~~~`, 'x')[0].transcript;
  assert.equal(output('BenchmarkFoo\nBenchmarkFoo-2  1  2 ns/op').cpu, 'real');
  assert.equal(output('BenchmarkFoo\nBenchmarkFoo-2  0  2 ns/op').cpu, null);
  assert.equal(output('BenchmarkFoo\nBenchmarkOther-2  1  2 ns/op').cpu, null);
  assert.equal(output('BenchmarkFoo\nBenchmarkFoo-2  1  fake ns/op').cpu, null);
  assert.equal(parseHistory('## run\n```go\ngoos: linux\ngoarch: amd64\npkg: x\ncpu: real\nBenchmarkFoo\nBenchmarkFoo-2  1  2 ns/op', 'x')[0].transcript.cpu, null);
});

test('indented fences strip only opening indentation for parsing and preserve raw', () => {
  const part = (cpu, indent) => `### ${cpu} CPUs\nStatus: success\n${' '.repeat(indent)}~~~go\n${' '.repeat(indent)}goos: linux\n${' '.repeat(indent)}goarch: amd64\n${' '.repeat(indent)}pkg: example\n${' '.repeat(indent)}cpu: model\n${' '.repeat(indent)}BenchmarkX-${cpu}  1  -2.5 score/op\n${' '.repeat(indent)}BENCH_WORKER_COMPLETE\n${' '.repeat(indent)}~~~\n`;
  const text = '## run\n' + part(2, 2) + part(4, 3);
  const [run] = parseHistory(text, 'x');
  assert.equal(run.raw, text);
  assert.equal(run.status, 'Success');
  assert.deepEqual(run.sections.map(s => s.transcript.cpu), ['model', 'model']);
  assert.deepEqual(run.sections.map(s => s.metrics[0].value), ['-2.5 score/op', '-2.5 score/op']);
  assert.deepEqual(run.sections.map(s => s.metrics[0].label), ['example / BenchmarkX-2', 'example / BenchmarkX-4']);
});

test('verbose nested markers match measured children and reject unrelated markers', () => {
  const parse = lines => parseHistory(`## run\n\`\`\`\ngoos: linux\ngoarch: amd64\npkg: x\ncpu: actual\n${lines}\n\`\`\``, 'x')[0].transcript.cpu;
  assert.equal(parse('BenchmarkParent\nBenchmarkParent/child\nBenchmarkParent/child-8  1  -3 score/op'), 'actual');
  assert.equal(parse('BenchmarkParent\nBenchmarkOther/child\nBenchmarkOther/child-8  1  -3 score/op'), null);
  assert.equal(parse('BenchmarkParent\nBenchmarkParent/child\nBenchmarkParent/child-8  0  -3 score/op'), null);
});

test('machine numeric fields reject noncanonical JSON tokens before rounding', () => {
  const base = '{"version":1,"runtime":{"go_version":"go1","os":"linux","arch":"amd64","logical_cpus":2,"cpu_model":null},"cgroup_v2":{"cpu_max":null,"memory_max":null},"operator_reported_host":{"cpu_model":null,"logical_cpus":1,"ram_mib":1,"os":null,"arch":null},"inherited_go_settings":{"gomaxprocs":null,"gomemlimit":null,"gogc":null}}';
  const parse = json => parseHistory(`## run\nMachine-v1: ${json}\nCommand: go test\nStatus: success\n\`\`\`\nPASS\n\`\`\``, 'x')[0];
  assert.ok(parse(base).machine);
  for (const json of [base.replace('"version":1', '"version":1.0000000000000001'),
    base.replace('"version":1', '"version":1e0'), base.replace('"logical_cpus":2', '"logical_cpus":2.0000000000000001'),
    base.replace('"ram_mib":1', '"ram_mib":1.0000000000000001'), base.replace('"logical_cpus":1', '"logical_cpus":1e0')]) {
    const run = parse(json);
    assert.equal(run.machine, null, json);
    assert.equal(run.status, 'success');
  }
});

test('load results classify passed, failed and incomplete checks', () => {
  const header = '== results (run example, local) ==\n';
  const checks = 'k6 thresholds  pass\nlost-event check  pass\nno restart / OOM kill (app)  pass\nrequests  123  pass\n';
  const passed = parseLoad(header + checks, 'load.txt');
  assert.equal(passed.title, 'run example, local');
  assert.equal(passed.source, 'load.txt');
  assert.equal(passed.status, 'Checks passed');
  assert.equal(passed.incomplete, false);
  assert.deepEqual(passed.metrics.find(m => m.label === 'requests'), { label: 'requests', value: '123', status: 'pass' });
  assert.equal(parseLoad(header + checks.replace('lost-event check  pass', 'lost-event check  FAIL (exit 1)'), 'x').status, 'Failed');
  const incomplete = parseLoad(header + 'k6 thresholds  pass\n', 'x');
  assert.equal(incomplete.status, 'Incomplete');
  assert.equal(incomplete.incomplete, true);
  assert.equal(parseLoad(header + 'k6 thresholds  FAIL (exit 99)\n', 'x').status, 'Failed');
  assert.equal(parseLoad(header + checks + header + checks, 'x'), null);
  assert.equal(parseLoad('== results malformed ==\nk6 thresholds  pass', 'x'), null);
});

test('loadFiles isolates malformed and unreadable files', async () => {
  const files = [
    { name: 'history.md', text: async () => '## run\nCommand: `go test`\nStatus: success\n```\nPASS\n```' },
    { name: 'load.txt', text: async () => '== results (run x, local) ==\nk6 thresholds  pass' },
    { name: 'bad.txt', text: async () => 'garbage' },
    { name: 'unreadable.txt', text: async () => { throw new Error('private error'); } }
  ];
  const result = await loadFiles(files);
  assert.deepEqual(result.micro.map(r => r.title), ['run']);
  assert.equal(result.load.length, 1);
  assert.equal(result.load[0].incomplete, true);
  assert.deepEqual(result.errors, ['bad.txt: no recognizable runs', 'unreadable.txt: could not read file']);
});

test('archive distinguishes missing, invalid and empty indexes and sorts and deduplicates entries', () => {
  assert.match(loadArchive(undefined).message, /missing/);
  assert.match(loadArchive({}).message, /invalid/);
  assert.match(loadArchive([{ name: 'x' }]).message, /invalid/);
  assert.match(loadArchive([]).message, /empty/);
  const older = { name: '2024.md', markdown: '## older' };
  const newer = { name: '2025.md', markdown: '## newer' };
  const archive = loadArchive([older, newer, { ...older }, { name: '2024.md', markdown: '## different' }]);
  assert.deepEqual(archive.micro.map(run => run.title), ['newer', 'older', 'different']);
});

test('imports deduplicate exact archive and file entries without suppressing different content', async () => {
  const archive = [{ name: 'x.md', markdown: '## archived' }];
  const file = (name, text) => ({ name, text: async () => text });
  const result = await loadFiles([file('x.md', '## archived'), file('x.md', '## imported'),
    file('x.md', '## imported'), file('other.md', '## archived')], archive);
  assert.deepEqual(result.micro.map(run => run.title), ['imported', 'archived']);
});

test('page initializes archive and retains it when load files are imported', async () => {
  const vm = require('node:vm');
  const fs = require('node:fs');
  class Node {
    constructor(tag) { this.tag = tag; this.children = []; this.classList = { add() {} }; }
    append(...nodes) { this.children.push(...nodes); }
    replaceChildren(...nodes) { this.children = nodes; }
    setAttribute() {}
    addEventListener(type, handler) { this.handler = handler; }
    set innerHTML(value) { throw new Error(`unexpected HTML parsing: ${value}`); }
  }
  const ids = Object.fromEntries(['files', 'archive-message', 'micro-runs', 'micro-count', 'load-runs', 'load-count', 'message'].map(id => [id, new Node(id)]));
  const payload = '<img src=x onerror=alert(1)>';
  const context = { window: { BENCHMARK_RUNS: [{ name: payload, markdown: `## ${payload}` }] },
    document: { getElementById: id => ids[id], createElement: tag => new Node(tag) } };
  vm.runInNewContext(fs.readFileSync(require.resolve('./viewer.js'), 'utf8'), context);
  assert.equal(ids['micro-count'].textContent, '1 RUN');
  assert.equal(ids['micro-runs'].children[0].children[0].children[0].children[0].textContent, payload);
  ids.files.files = [{ name: 'load.txt', text: async () => '== results (run x, local) ==\nk6 thresholds  pass' }];
  await ids.files.handler();
  assert.equal(ids['micro-count'].textContent, '1 RUN');
  assert.equal(ids['load-count'].textContent, '1 RUN');
});

test('renderRun treats untrusted fields as text, not markup', () => {
  class Node {
    constructor(tag) { this.tag = tag; this.children = []; this.attributes = {}; this.classList = { add: name => { this.className += ` ${name}`; } }; }
    append(...children) { this.children.push(...children); }
    setAttribute(name, value) { this.attributes[name] = value; }
    set innerHTML(value) { throw new Error(`unexpected HTML parsing: ${value}`); }
  }
  const previous = global.document;
  global.document = { createElement: tag => new Node(tag) };
  try {
    const payload = '<img src=x onerror=alert(1)>';
    const card = renderRun({ title: payload, source: payload, status: 'failed', command: payload,
      raw: payload, incomplete: false, metrics: [{ label: payload, value: payload, status: payload }] });
    const all = [];
    const visit = node => { all.push(node); node.children.forEach(visit); };
    visit(card);
    assert.equal(all.filter(node => node.textContent === payload).length, 7);
    assert.ok(all.some(node => node.className === 'status warning'));
    assert.ok(all.some(node => node.tag === 'th' && node.scope === 'row'));
    assert.ok(all.some(node => node.attributes['aria-label'] === `Metrics for ${payload}`));
    assert.ok(!all.some(node => node.tag === 'img'));
    const incomplete = renderRun({ title: 'partial', source: 'x', raw: '', incomplete: true, metrics: [] });
    assert.ok(incomplete.children.some(node => node.textContent && /incomplete/.test(node.textContent)));
  } finally {
    if (previous === undefined) delete global.document;
    else global.document = previous;
  }
});
