'use strict';

const net = require('node:net');
const { spawn } = require('node:child_process');
const assert = require('node:assert/strict');
const delay = ms => new Promise(resolve => setTimeout(resolve, ms));
const executable = process.env.OFFLINE_BROWSER_EXECUTABLE || '/ms-playwright/firefox-1509/firefox/firefox';
// Firefox writes non-fatal startup warnings on successful checks. Retain a
// bounded diagnostic tail for failures instead of forwarding it unconditionally.
const diagnostics = [];
let diagnosticBytes = 0;
function captureDiagnostic(stream) {
  stream.on('data', chunk => {
    const tail = chunk.subarray(Math.max(0, chunk.length - 64 * 1024));
    diagnostics.push(tail);
    diagnosticBytes += tail.length;
    while (diagnosticBytes > 64 * 1024) {
      diagnosticBytes -= diagnostics.shift().length;
    }
  });
}
const browser = spawn(executable, ['--headless', '--marionette', '--no-remote'], {
  stdio: ['ignore', 'pipe', 'pipe'], detached: true,
});
captureDiagnostic(browser.stdout);
captureDiagnostic(browser.stderr);
let socket, stopping = false, failure, interruption;
let rejectFailure;
const failed = new Promise((_, reject) => { rejectFailure = reject; });
failed.catch(() => {});
function fail(error) {
  if (!failure && !stopping) { failure = error; rejectFailure(error); }
}
const deadline = setTimeout(() => fail(new Error('Browser smoke check timed out after 30 seconds')), 30000);
for (const signal of ['SIGINT', 'SIGTERM']) process.on(signal, () => {
  interruption ||= new Error(`Interrupted by ${signal}`);
  fail(interruption);
});
const closed = new Promise(resolve => {
  browser.on('error', error => {
    fail(new Error(`Firefox spawn failed: path=${executable} code=${error.code || 'unknown'} architecture=${process.arch}: ${error.message}`));
  });
  browser.on('exit', (code, signal) => {
    fail(new Error(`Firefox exited unexpectedly: path=${executable} code=${code} signal=${signal} architecture=${process.arch}`));
  });
  browser.on('close', resolve);
});
const guarded = promise => Promise.race([promise, failed]);

async function main() {
  for (let i = 0; i < 100; i++) {
    const candidate = net.createConnection(2828, '127.0.0.1');
    candidate.on('error', () => {});
    try {
      await guarded(new Promise((resolve, reject) => { candidate.once('connect', resolve); candidate.once('error', reject); }));
      socket = candidate;
      break;
    } catch (error) {
      candidate.destroy();
      if (failure) throw failure;
      await guarded(delay(100));
    }
  }
  if (!socket) throw new Error('Firefox Marionette did not start');
  let buffer = Buffer.alloc(0), id = 0;
  const waiting = [], messages = [];
  socket.on('error', error => fail(new Error(`Marionette socket error: ${error.message}`)));
  socket.on('end', () => fail(new Error('Marionette socket ended unexpectedly')));
  socket.on('close', () => fail(new Error('Marionette socket closed unexpectedly')));
  socket.on('data', data => {
    try {
      buffer = Buffer.concat([buffer, data]);
      while (true) {
        const colon = buffer.indexOf(':');
        if (colon < 0) break;
        const length = Number(buffer.subarray(0, colon).toString());
        if (!Number.isSafeInteger(length) || length < 0 || length > 16 * 1024 * 1024) throw new Error('Invalid Marionette frame length');
        if (buffer.length - colon - 1 < length) break;
        const body = buffer.subarray(colon + 1, colon + 1 + length);
        buffer = buffer.subarray(colon + 1 + length);
        const message = JSON.parse(body.toString());
        const next = waiting.shift();
        if (next) next(message); else messages.push(message);
      }
    } catch (error) { fail(error); }
  });
  const receive = () => guarded(messages.length ? Promise.resolve(messages.shift()) : new Promise(resolve => waiting.push(resolve)));
  const hello = await receive();
  assert.equal(hello.marionetteProtocol, 3);
  async function command(name, params = {}) {
    const request = JSON.stringify([0, ++id, name, params]);
    const response = receive();
    socket.write(`${Buffer.byteLength(request)}:${request}`);
    const [, responseId, error, result] = await response;
    assert.equal(responseId, id);
    if (error) throw new Error(`${name}: ${JSON.stringify(error)}`);
    return result;
  }
  const evaluate = async script => (await command('WebDriver:ExecuteScript', { script, args: [] })).value;
  await command('WebDriver:NewSession', { capabilities: { alwaysMatch: {} } });
  await command('WebDriver:Navigate', { url: 'file:///viewer/index.html' });
  const before = await evaluate("return { url: location.href, archive: document.querySelector('#archive-message').textContent, cards: Array.from(document.querySelectorAll('#micro-runs .run-card'), card => card.outerHTML) };");
  assert.equal(before.url, 'file:///viewer/index.html');
  const archiveMatch = /^Loaded ([1-9]\d*) archived microbenchmark runs\.$/.exec(before.archive);
  assert.ok(archiveMatch, 'archive message must report loaded runs');
  assert.equal(before.cards.length, Number(archiveMatch[1]), 'archive card count must match reported runs');
  const found = await command('WebDriver:FindElement', { using: 'css selector', value: '#files' });
  const element = found.value['element-6066-11e4-a52e-4f735466cecf'];
  await command('WebDriver:ElementSendKeys', { id: element, text: '/fixture/results.txt', value: Array.from('/fixture/results.txt') });
  let after;
  for (let i = 0; i < 50; i++) {
    after = await evaluate("const cards = document.querySelectorAll('#load-runs .run-card'); const card = cards[0]; return { message: document.querySelector('#message').textContent, count: document.querySelector('#load-count').textContent, cardCount: cards.length, heading: card?.querySelector('h3')?.textContent, status: card?.querySelector('.status')?.textContent, rows: card ? Array.from(card.querySelectorAll('table.metrics tr'), row => Array.from(row.querySelectorAll('th,td'), cell => cell.textContent)) : [], archive: Array.from(document.querySelectorAll('#micro-runs .run-card'), card => card.outerHTML) };");
    if (after.count === '1 RUN') break;
    await guarded(delay(100));
  }
  assert.equal(after.message, 'Loaded 0 microbenchmark and 1 load-test runs.');
  assert.equal(after.count, '1 RUN');
  assert.equal(after.cardCount, 1, 'exactly one imported load card must be rendered');
  assert.equal(after.heading, 'run offline-smoke, 1m');
  assert.equal(after.status, 'Checks passed');
  assert.ok(after.rows.some(row => row[0] === 'requests' && row[1] === '123'), 'parsed requests row missing');
  assert.deepEqual(after.archive, before.cards);
  await command('WebDriver:DeleteSession');
  return before.cards.length;
}

async function teardown() {
  stopping = true;
  if (socket) socket.destroy();
  if (browser.pid) {
    try { process.kill(-browser.pid, 'SIGTERM'); } catch (error) { if (error.code !== 'ESRCH') throw error; }
    await Promise.race([closed, delay(2000)]);
    try { process.kill(-browser.pid, 'SIGKILL'); } catch (error) { if (error.code !== 'ESRCH') throw error; }
    const exited = await Promise.race([closed.then(() => true), delay(2000).then(() => false)]);
    if (!exited) {
      console.error('Firefox did not exit after SIGKILL');
      process.exit(1);
    }
  } else {
    await closed;
  }
}

(async () => {
  let cards, error;
  try { cards = await guarded(main()); } catch (cause) { error = cause; }
  error ||= failure;
  try { await teardown(); } catch (cause) { error ||= cause; }
  error ||= interruption;
  clearTimeout(deadline);
  if (error) {
    if (diagnostics.length) console.error('Firefox diagnostics (last 64 KiB):\n' + Buffer.concat(diagnostics).toString());
    console.error(error);
    process.exitCode = 1;
  }
  else console.log(`PASS file:// archive (${cards} cards) and real load-file import; archive retained`);
})();
