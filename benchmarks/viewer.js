'use strict';

const unsafeMetadataText = /[\x00-\x1f\x7f-\x9f\u2028\u2029\p{Cf}]/u;

function openFence(line) {
  const match = /^ {0,3}(`{3,}|~{3,})(.*)$/.exec(line);
  if (!match || (match[1][0] === '`' && match[2].includes('`'))) return null;
  return match[1];
}

function closesFence(line, fence) {
  const match = /^ {0,3}(`{3,}|~{3,})[ \t]*$/.exec(line);
  return !!match && match[1][0] === fence[0] && match[1].length >= fence.length;
}

function fenceContent(line, indent) {
  let count = 0;
  while (count < indent && line[count] === ' ') count++;
  return line.slice(count);
}

function measuredBenchmark(line) {
  const match = /^(Benchmark\S+)\s+(\d+)\s+([+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?)\s+(\S+)/.exec(line);
  return match && /[1-9]/.test(match[2]) ? match : null;
}

function hasDuplicateKeys(json) {
  const stack = [];
  for (let i = 0; i < json.length; i++) {
    const char = json[i];
    if (char === '"') {
      const start = i++;
      while (i < json.length && json[i] !== '"') {
        if (json[i] === '\\') i++;
        i++;
      }
      let next = i + 1;
      while (/\s/.test(json[next] || '') && next < json.length) next++;
      if (json[next] === ':' && stack.length && stack[stack.length - 1]) {
        const key = JSON.parse(json.slice(start, i + 1));
        const keys = stack[stack.length - 1];
        if (keys.has(key)) return true;
        keys.add(key);
        if (['version', 'logical_cpus', 'ram_mib'].includes(key)) {
          const token = /^\s*([^\s,}\]]+)/.exec(json.slice(next + 1));
          if (token && /^[-\d]/.test(token[1]) && !/^(?:0|[1-9]\d*)$/.test(token[1])) return true;
        }
      }
    } else if (char === '{') stack.push(new Set());
    else if (char === '[') stack.push(null);
    else if (char === '}' || char === ']') stack.pop();
  }
  return false;
}

function machineMetadata(lines) {
  const candidates = [];
  for (const line of lines.slice(1)) {
    if (/^###\s/.test(line) || openFence(line)) break;
    if (line.startsWith('Machine-v1:')) candidates.push(line);
  }
  if (candidates.length !== 1 || candidates[0].length > 4096) return null;
  try {
    let json = candidates[0].slice('Machine-v1:'.length).trim();
    if (json.startsWith('`') && json.endsWith('`')) {
      json = json.slice(1, -1);
      if (json.includes('`')) return null;
    }
    const value = JSON.parse(json);
    if (hasDuplicateKeys(json)) return null;
    const object = v => v && typeof v === 'object' && !Array.isArray(v);
    const str = (v, max = 256) => {
      if (typeof v !== 'string' || !v || v !== v.trim() || unsafeMetadataText.test(v)) return false;
      try { return encodeURIComponent(v).replace(/%[\da-f]{2}/gi, 'x').length <= max; } catch (_) { return false; }
    };
    const nullable = (v, max) => v === null || str(v, max);
    const number = (v, max = Number.MAX_SAFE_INTEGER) => Number.isSafeInteger(v) && v > 0 && v <= max;
    const optionalNumber = (v, max) => v === null || number(v, max);
    const uint = (v, max, zero = false) => /^\d{1,20}$/.test(v) && BigInt(v) <= max && (zero || BigInt(v) > 0n);
    const signed = (v, min, max) => typeof v === 'string' && v.length <= 11 && /^[+-]?\d+$/.test(v) && BigInt(v) >= min && BigInt(v) <= max;
    const cpuMax = v => {
      if (v === null) return true;
      if (typeof v !== 'string') return false;
      const parts = v.split(' ');
      return parts.length === 2 && (parts[0] === 'max' || uint(parts[0], 18446744073709551615n)) && uint(parts[1], 18446744073709551615n);
    };
    const memoryMax = v => v === null || (typeof v === 'string' && (v === 'max' || v === '0' || uint(v, 18446744073709551615n)));
    const memLimit = v => {
      if (v === null || v === 'off') return true;
      if (typeof v !== 'string' || v.length > 22) return false;
      const match = /^(\d+)(KiB|MiB|GiB|TiB|B)?$/.exec(v);
      if (!match) return false;
      const factors = { B: 1n, KiB: 1024n, MiB: 1048576n, GiB: 1073741824n, TiB: 1099511627776n };
      return BigInt(match[1]) * (factors[match[2]] || 1n) <= 9223372036854775807n;
    };
    if (!object(value) || value.version !== 1 || !object(value.runtime) || !object(value.cgroup_v2) ||
        !object(value.operator_reported_host) || !object(value.inherited_go_settings)) return null;
    const r = value.runtime, c = value.cgroup_v2, h = value.operator_reported_host, g = value.inherited_go_settings;
    if (!str(r.go_version) || !str(r.os) || !str(r.arch) || !number(r.logical_cpus) || !nullable(r.cpu_model) ||
        !cpuMax(c.cpu_max) || !memoryMax(c.memory_max) || !nullable(h.cpu_model) || !optionalNumber(h.logical_cpus, 2 ** 20) ||
        !optionalNumber(h.ram_mib, 2 ** 40) || !nullable(h.os, 128) || !nullable(h.arch, 128) ||
        !(g.gomaxprocs === null || signed(g.gomaxprocs, 1n, 1048576n)) || !memLimit(g.gomemlimit) ||
        !(g.gogc === null || g.gogc === 'off' || signed(g.gogc, -2147483648n, 2147483647n))) return null;
    return value;
  } catch (_) { return null; }
}

function transcriptMetadata(lines) {
  const found = { goos: undefined, goarch: undefined, cpu: undefined };
  let fence = null, indent = 0, pending = null, header = null, verbose = null;
  const merge = (target, key, value) => {
    if (value === undefined) return;
    if (target[key] === undefined) target[key] = value;
    else if (target[key] !== value) target[key] = null;
  };
  for (const rawLine of lines) {
    if (fence === null) {
      fence = openFence(rawLine);
      if (fence) { indent = rawLine.length - rawLine.trimStart().length; pending = {}; header = null; verbose = null; }
      continue;
    }
    if (closesFence(rawLine, fence)) {
      for (const key of Object.keys(found)) merge(found, key, pending[key]);
      fence = null;
      continue;
    }
    const line = fenceContent(rawLine, indent);
    const match = /^(goos|goarch|pkg|cpu): (.{1,256})$/.exec(line);
    if (match && !unsafeMetadataText.test(match[2])) {
      const [, key, value] = match;
      if (key === 'goos') { header = { goos: value }; verbose = null; }
      else if (key === 'goarch' && header && header.goos && !header.goarch) header.goarch = value;
      else if (key === 'pkg' && header && header.goarch && !header.pkg) header.pkg = value;
      else if (key === 'cpu' && header && header.pkg && !header.cpu) header.cpu = value;
      else header = null;
    } else if (/^Benchmark\S+\s*$/.test(line) && header && header.pkg && (!verbose || line.trim().startsWith(verbose + '/'))) {
      verbose = line.trim();
    } else if (header && header.pkg && measuredBenchmark(line)) {
      const name = measuredBenchmark(line)[1];
      if (!verbose || name === verbose || name.replace(/-\d+$/, '') === verbose) {
        for (const key of Object.keys(found)) merge(pending, key, header[key]);
      }
      verbose = null;
    } else { header = null; verbose = null; }
  }
  return Object.fromEntries(Object.entries(found).map(([key, value]) => [key, value === undefined ? null : value]));
}

function parseHistory(text, source) {
  const lines = text.split(/\r?\n/);
  const runs = [];
  let current = null;
  let fence = null;
  for (const line of lines) {
    if (fence !== null) {
      if (current) current.lines.push(line);
      if (closesFence(line, fence)) fence = null;
      continue;
    }
    const opening = openFence(line);
    if (opening) {
      fence = opening;
      if (current) { current.lines.push(line); current.hasOutput = true; }
      continue;
    }
    const heading = /^##\s+(\S.*)$/.exec(line);
    if (heading) {
      current = { type: 'micro', title: heading[1], source, lines: [line], metrics: [] };
      runs.push(current);
      continue;
    }
    if (!current) continue;
    current.lines.push(line);
    if (line.startsWith('Command: ')) {
      current.command = line.slice(9).replace(/^`|`$/g, '');
    } else if (line.startsWith('Status: ')) {
      current.status = line.slice(8);
    }
  }
  for (const run of runs) {
    run.raw = run.lines.join('\n');
    run.machine = machineMetadata(run.lines);
    run.incomplete = !run.command || !run.status || !run.hasOutput || (run === current && fence !== null);
    let outputFence = null;
    let outputIndent = 0;
    let packageName = '';
    let section = null;
    const sections = {};
    let hasSections = false;
    for (const line of run.lines) {
      const opening = outputFence === null && openFence(line);
      if (opening) { outputFence = opening; outputIndent = line.length - line.trimStart().length; packageName = ''; if (section) { section.transcriptLines.push(line); section.hasOutput = true; section.closed = false; section.hasCompletion = false; section.hasBenchmark = false; } continue; }
      if (outputFence !== null && closesFence(line, outputFence)) { outputFence = null; if (section) { section.transcriptLines.push(line); section.closed = true; } continue; }
      if (outputFence === null) {
        const heading = /^###\s+(\S.*)$/.exec(line);
        if (heading) {
          section = null;
          if (/^(?:2|4) CPUs$/.test(heading[1])) {
            hasSections = true;
            const previous = sections[heading[1]];
            section = { title: heading[1], metrics: [], transcriptLines: [], duplicate: !!previous };
            sections[heading[1]] = section;
          }
        } else if (section && line.startsWith('Status: ')) {
          if (section.status) section.duplicate = true;
          section.status = line.slice(8);
        }
        continue;
      }
      if (section) section.transcriptLines.push(line);
      const content = fenceContent(line, outputIndent);
      if (section && content === 'BENCH_WORKER_COMPLETE') section.hasCompletion = true;
      if (content.startsWith('pkg: ')) packageName = content.slice(5);
      if (/^Benchmark\S+\s+\d+\s+/.test(content)) {
        const metric = { label: `${packageName ? packageName + ' / ' : ''}${content.trim().split(/\s+/)[0]}`, value: content.trim().split(/\s+/).slice(2).join(' ') };
        run.metrics.push(metric);
        if (section) {
          section.metrics.push(metric);
          if (measuredBenchmark(content)) section.hasBenchmark = true;
        }
      }
    }
    if (hasSections) {
      run.sections = ['2 CPUs', '4 CPUs'].map(title => {
        const part = sections[title] || { title, metrics: [] };
        part.transcript = transcriptMetadata(part.transcriptLines || []);
        delete part.transcriptLines;
        part.incomplete = !part.status || !part.hasOutput || !part.closed || part.duplicate || !/^(?:success|failed)(?: \(exit \d+\))?$/i.test(part.status) ||
          (/^success/i.test(part.status) && (!part.hasBenchmark || !part.hasCompletion));
        return part;
      });
      run.incomplete = run.sections.some(part => part.incomplete);
      run.status = run.sections.some(part => /fail/i.test(part.status || '') || /\(exit [1-9]\d*\)/i.test(part.status || '')) ? 'Failed' : run.incomplete ? 'Incomplete' : 'Success';
      run.metrics = [];
    } else run.transcript = transcriptMetadata(run.lines);
    delete run.lines;
  }
  return runs.reverse();
}

function parseLoad(text, source) {
  const lines = text.split(/\r?\n/);
  const headers = lines.filter(line => /^== results \(run .+, .+\) ==$/.test(line));
  if (headers.length !== 1 || lines.find(line => line.trim()) !== headers[0]) return null;
  const header = headers[0];
  const metrics = [];
  for (const line of lines) {
    const columns = line.trim().split(/\s{2,}/);
    if (columns.length >= 2 && !line.startsWith('==')) {
      metrics.push({ label: columns[0], value: columns[1], status: columns[2] || '' });
    }
  }
  const checks = ['k6 thresholds', 'lost-event check', 'no restart / OOM kill (app)'].map(name => metrics.find(metric => metric.label === name));
  const incomplete = checks.some(check => !check || !/^(?:pass|FAIL(?: \(exit \d+\))?)$/i.test(check.value)) || !metrics.some(metric => metric.label === 'requests');
  const failed = checks.some(check => check && /^FAIL/i.test(check.value));
  const status = failed ? 'Failed' : incomplete ? 'Incomplete' : 'Checks passed';
  return { type: 'load', title: header.replace(/^== results \(|\) ==$/g, ''), source, raw: text, metrics, incomplete, status };
}

function element(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function renderRun(run) {
  const card = element('article', 'run-card');
  const head = element('div', 'run-head');
  const title = element('div');
  title.append(element('h3', '', run.title));
  if (run.type === 'micro') {
    const cpu = run.machine && run.machine.runtime.cpu_model;
    const oldCPU = run.transcript && run.transcript.cpu;
    title.append(element('p', 'cpu', cpu ? `CPU: ${cpu} (runtime observation)` : oldCPU ? `CPU: ${oldCPU} (Go transcript)` : 'CPU: Unknown'));
  }
  title.append(element('p', 'source', run.source));
  const state = run.incomplete && run.status && /fail/i.test(run.status) ? `${run.status} · incomplete` : run.incomplete ? 'Incomplete' : run.status || 'Unknown';
  const badge = element('span', 'status', state);
  if (run.incomplete || /fail/i.test(state)) badge.classList.add('warning');
  head.append(title, badge);
  card.append(head);
  if (run.command) card.append(element('p', 'command', run.command));
  if (run.incomplete) card.append(element('p', 'notice', 'This result is incomplete; displayed values may be partial.'));
  if (run.type === 'micro') {
    const specs = element('div', 'specs');
    const display = value => value === null || value === undefined ? 'Unknown' : String(value);
    const add = (label, values) => specs.append(element('p', '', `${label}: ${values.map(([name, value]) => `${name} ${display(value)}`).join(' · ')}`));
    const m = run.machine;
    add('Runtime observations', [['Go', m?.runtime.go_version], ['OS', m?.runtime.os], ['arch', m?.runtime.arch], ['logical CPUs', m?.runtime.logical_cpus]]);
    if (run.transcript) add('Go transcript', [['CPU', run.transcript.cpu], ['OS', run.transcript.goos], ['arch', run.transcript.goarch]]);
    add('Operator-reported host', [['CPU', m?.operator_reported_host.cpu_model], ['logical CPUs', m?.operator_reported_host.logical_cpus], ['RAM MiB', m?.operator_reported_host.ram_mib], ['OS', m?.operator_reported_host.os], ['arch', m?.operator_reported_host.arch]]);
    add('Inherited Go settings', [['GOMAXPROCS', m?.inherited_go_settings.gomaxprocs], ['GOMEMLIMIT', m?.inherited_go_settings.gomemlimit], ['GOGC', m?.inherited_go_settings.gogc]]);
    add('cgroup v2 observations (not verified effective caps)', [['cpu.max', m?.cgroup_v2.cpu_max], ['memory.max', m?.cgroup_v2.memory_max]]);
    card.append(specs);
  }
  function renderMetrics(target, metrics, title) {
  if (metrics.length) {
    const table = element('table', 'metrics');
    const caption = element('caption', 'visually-hidden', `Metrics for ${title}`);
    const body = element('tbody');
    for (const metric of metrics) {
      const row = element('tr');
      const label = element('th', '', metric.label);
      label.scope = 'row';
      row.append(label, element('td', '', metric.value), element('td', 'metric-status', metric.status || ''));
      body.append(row);
    }
    table.append(caption, body);
    const wrapper = element('div', 'table-wrap');
    wrapper.setAttribute('role', 'region');
    wrapper.setAttribute('aria-label', `Metrics for ${title}`);
    wrapper.tabIndex = 0;
    wrapper.append(table);
    target.append(wrapper);
  } else target.append(element('p', 'notice', 'No metrics could be parsed. Inspect the raw output below.'));
  }
  if (run.sections) {
    for (const part of run.sections) {
      const section = element('section');
      section.append(element('h4', '', part.title));
      if (part.transcript) section.append(element('p', 'cpu', `Go transcript: CPU ${part.transcript.cpu || 'Unknown'} · OS ${part.transcript.goos || 'Unknown'} · arch ${part.transcript.goarch || 'Unknown'}`));
      const state = part.incomplete && part.status ? `${part.status} · incomplete` : part.incomplete ? 'Incomplete' : part.status;
      const badge = element('span', 'status', state);
      if (part.incomplete || /fail/i.test(state) || /\(exit [1-9]\d*\)/i.test(state)) badge.classList.add('warning');
      section.append(badge);
      renderMetrics(section, part.metrics, `${run.title} — ${part.title}`);
      card.append(section);
    }
  } else renderMetrics(card, run.metrics, run.title);
  const details = element('details', 'raw');
  const raw = element('pre', '', run.raw);
  raw.tabIndex = 0;
  raw.setAttribute('role', 'region');
  raw.setAttribute('aria-label', `Raw output for ${run.title}`);
  details.append(element('summary', '', 'View raw output'), raw);
  card.append(details);
  return card;
}

function renderRuns(target, runs, empty) {
  target.replaceChildren();
  if (!runs.length) target.append(element('div', 'empty', empty));
  for (const run of runs) target.append(renderRun(run));
}

function loadArchive(index) {
  if (index === undefined) return { micro: [], entries: [], message: 'Benchmark archive index is missing or could not be loaded.' };
  if (!Array.isArray(index) || !index.every(entry => entry && typeof entry.name === 'string' && typeof entry.markdown === 'string')) {
    return { micro: [], entries: [], message: 'Benchmark archive index is invalid.' };
  }
  const seen = new Set();
  const entries = index.filter(entry => {
    const key = JSON.stringify([entry.name, entry.markdown]);
    if (seen.has(key)) return false;
    seen.add(key);
    return true;
  }).sort((a, b) => a.name < b.name ? 1 : a.name > b.name ? -1 : 0);
  const micro = entries.flatMap(entry => parseHistory(entry.markdown, entry.name));
  return { micro, entries, message: entries.length ? `Loaded ${micro.length} archived microbenchmark runs.` : 'Benchmark archive is empty.' };
}

async function loadFiles(files, archiveEntries = []) {
  const micro = [], load = [], errors = [];
  const seen = new Set(archiveEntries.map(entry => JSON.stringify([entry.name, entry.markdown])));
  const fileLimit = 16 * 1024 * 1024, batchLimit = 64 * 1024 * 1024;
  let batchSize = 0;
  for (const file of files) {
    if (typeof file.size === 'number') {
      if (!Number.isSafeInteger(file.size) || file.size < 0 || file.size > fileLimit) {
        errors.push(`${file.name}: file exceeds size limit or has invalid size`);
        continue;
      }
      if (batchSize + file.size > batchLimit) {
        errors.push(`${file.name}: batch size limit exceeded`);
        continue;
      }
      batchSize += file.size;
    }
    try {
      const text = await file.text();
      const key = JSON.stringify([file.name, text]);
      if (seen.has(key)) continue;
      seen.add(key);
      const result = parseLoad(text, file.name);
      if (result) load.push(result);
      else {
        const history = parseHistory(text, file.name);
        if (history.length) micro.push(...history);
        else errors.push(`${file.name}: no recognizable runs`);
      }
    } catch (error) {
      errors.push(`${file.name}: could not read file`);
    }
  }
  return { micro, load, errors };
}

if (typeof document !== 'undefined') {
  const input = document.getElementById('files');
  const archive = loadArchive(window.BENCHMARK_RUNS);
  document.getElementById('archive-message').textContent = archive.message;
  const microTarget = document.getElementById('micro-runs');
  const microCount = document.getElementById('micro-count');
  function showMicro(imported) {
    const runs = [...archive.micro, ...imported];
    renderRuns(microTarget, runs, 'No archived or imported microbenchmark runs.');
    microCount.textContent = `${runs.length} ${runs.length === 1 ? 'RUN' : 'RUNS'}`;
  }
  showMicro([]);
  let generation = 0;
  input.addEventListener('change', async () => {
    const current = ++generation;
    const files = Array.from(input.files);
    input.value = '';
    const { micro, load, errors } = await loadFiles(files, archive.entries);
    if (current !== generation) return;
    showMicro(micro);
    renderRuns(document.getElementById('load-runs'), load, 'No load-test runs loaded.');
    document.getElementById('load-count').textContent = `${load.length} ${load.length === 1 ? 'RUN' : 'RUNS'}`;
    document.getElementById('message').textContent = files.length ? `Loaded ${micro.length} microbenchmark and ${load.length} load-test runs.${errors.length ? ' ' + errors.join('; ') : ''}` : 'No files selected yet.';
  });
}

if (typeof module !== 'undefined') module.exports = { parseHistory, parseLoad, renderRun, loadArchive, loadFiles };
