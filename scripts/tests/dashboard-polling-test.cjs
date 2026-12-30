const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');
const { setImmediate: flush } = require('node:timers/promises');
const { runInNewContext } = require('node:vm');

const html = readFileSync(join(__dirname, '../../proxy/dashboard/dashboard.html'), 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];

function dashboard(t, hidden = false) {
  t.mock.timers.enable({ apis: ['Date', 'setInterval', 'setTimeout'], now: 100000 });
  const calls = [], elements = new Map();
  const document = Object.assign(new EventTarget(), {
    hidden,
    createElement: () => ({}),
    getElementById(id) {
      if (!elements.has(id)) elements.set(id, Object.assign(new EventTarget(), { value: '' }));
      return elements.get(id);
    },
  });
  function visibility(hidden) {
    document.hidden = hidden;
    document.dispatchEvent(new Event('visibilitychange'));
  }
  function fetch(url, options) {
    return new Promise((resolve, reject) => {
      const respond = data => resolve({ ok: true, json: () => data });
      calls.push({ url, options, respond, reject });
    });
  }
  const context = {
    document, window: new EventTarget(), fetch, AbortController, Date,
    setInterval, clearInterval, setTimeout, clearTimeout,
    uPlot: class { setData() {} },
  };
  runInNewContext(script, context);
  return { context, calls, visibility, el: document.getElementById, tick: ms => t.mock.timers.tick(ms) };
}

test('hidden tabs pause; resuming supersedes old polls but not manual insights', async t => {
  const { calls, visibility, el, tick } = dashboard(t, true);
  tick(60000);
  assert.equal(calls.length, 0);
  visibility(false);
  assert.equal(calls[0].url, '/stats.json');
  calls[0].respond({ inflight: 1, insights_enabled: true });
  await flush();
  el('insightBtn').dispatchEvent(new Event('click'));
  assert.equal(calls[1].url, '/dashboard/insight');
  tick(1000);
  visibility(true);
  assert.equal(calls[2].options.signal.aborted, true);
  assert.ok(!calls[1].options.signal?.aborted);
  tick(60000);
  assert.equal(calls.length, 3);
  visibility(false);
  calls[3].respond({ inflight: 3 });
  calls[1].respond({ insight: 'ready' });
  await flush();
  assert.match(el('aiInsight').innerHTML, /ready/);
  tick(1000);
  calls[2].respond({ inflight: 2 });
  await flush();
  assert.equal(el('inflight').textContent, '3');
  tick(3500);
  assert.equal(calls.length, 5);
  assert.equal(el('dot').className, 'dot stale');
  calls[4].respond({ inflight: 4 });
  await flush();
  assert.equal(el('dot').className, 'dot live');
});

test('a dropped request and a stalled body both allow retries', async t => {
  const { calls, el, tick } = dashboard(t);
  calls[0].reject(Error('offline'));
  await flush();
  assert.equal(el('dot').className, 'dot stale');
  tick(1000);
  let finish;
  calls[1].respond(new Promise(resolve => { finish = resolve; }));
  await flush();
  tick(9900);
  assert.equal(calls.length, 2);
  tick(1100);
  assert.equal(calls[1].options.signal.aborted, true);
  assert.equal(calls.length, 3);
  calls[2].respond({ inflight: 5 });
  await flush();
  finish({ inflight: 1 });
  await flush();
  assert.equal(el('inflight').textContent, '5');
  assert.equal(el('dot').className, 'dot live');
});

test('compact numbers never round up into a four-digit unit', t => {
  const { context } = dashboard(t, true);
  const cases = [
    [0, '0'], [999, '999'], [999.7, '1.0k'], [1000, '1.0k'], [999949, '999.9k'], [999950, '1.0M'],
    [999949999, '999.9M'], [999950000, '1.0B'], [2.5e9, '2.5B'],
  ];
  for (const [value, want] of cases) assert.equal(context.fmt(value), want, String(value));
});

test('the status indicator names its state', async t => {
  const { calls, el, tick } = dashboard(t);
  calls[0].respond({ inflight: 0 });
  await flush();
  assert.equal(el('dot').title, 'Live');
  tick(1000);
  calls[1].reject(new Error('refused'));
  await flush();
  assert.equal(el('dot').title, 'Connection lost');
});
