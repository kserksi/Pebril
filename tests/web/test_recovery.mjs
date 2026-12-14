import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const source = fs.readFileSync(new URL('../../internal/server/web/app.js', import.meta.url), 'utf8');
const settle = () => new Promise(resolve => setImmediate(resolve));
const file = (name, size = 12, lastModified = 100) => ({name, size, lastModified, contents: 'PRIVATE FILE CONTENTS'});
const owner = id => ({id, username: `owner-${id}`, used: 0, quota: 1000});
const storageKey = id => `pebril-upload-failures-${id}`;
const record = (name, key = name, id = null) => ({key, name, size: 12, lastModified: 100, id});
const response = (value, status = 200) => ({ok: status >= 200 && status < 300, status, json: async () => value});

class Element {
  constructor() { this.children = []; this.listeners = {}; this.files = []; this.disabled = false; this.value = ''; this._text = ''; }
  get textContent() { return this._text + this.children.map(child => typeof child === 'string' ? child : child.textContent).join(''); }
  set textContent(value) { this._text = String(value); this.children = []; }
  addEventListener(name, callback) { this.listeners[name] = callback; }
  append(...values) { this.children.push(...values); }
  replaceChildren(...values) { this._text = ''; this.children = values; }
  setAttribute(name, value) { this[name] = value; }
  removeAttribute(name) { delete this[name]; }
  reset() { this.value = ''; }
}

async function browser({saved = new Map(), user = owner(1), storageError = false} = {}) {
  const elements = new Map();
  const select = selector => {
    if (!elements.has(selector)) elements.set(selector, new Element());
    return elements.get(selector);
  };
  const state = {user, saved, writes: 0, sent: [], fetches: [], uploadReplies: [], clipboard: '', poll: async () => response({id: 'pending', state: 'queued'})};
  const timers = [];
  let now = Date.UTC(2029, 11, 31, 23, 59, 45);
  const document = Object.assign(new Element(), {hidden: false, querySelector: select, createElement: () => new Element()});
  const context = vm.createContext({
    AbortController, document,
    Date: class extends Date { static now() { return now; } },
    setInterval(callback) { state.heartbeat = callback; },
    setTimeout(callback, delay) {
      const timer = {callback, delay, at: now + delay};
      timers.push(timer);
      timers.sort((a, b) => a.at - b.at);
      return timer;
    },
    clearTimeout(timer) { const i = timers.indexOf(timer); if (i >= 0) timers.splice(i, 1); },
    URL, location: {href: 'https://example.invalid/'}, alert() {}, confirm: () => true,
    navigator: {clipboard: {async writeText(value) { state.clipboard = value; }}},
    localStorage: {
      getItem(key) { if (storageError) throw new Error('Storage denied'); return saved.get(key); },
      setItem(key, value) { if (storageError) throw new Error('Storage denied'); state.writes++; saved.set(key, value); }
    },
    FormData: class { append(key, value) { if (key === 'file') this.file = value; } },
    XMLHttpRequest: class {
      constructor() { this.upload = {}; this.headers = {}; }
      open(method, path) { this.method = method; this.path = path; }
      setRequestHeader(name, value) { this.headers[name] = value; }
      abort() { this.aborted = true; this.onabort?.(); }
      send(body) {
        state.sent.push({file: body.file, request: this});
        this.upload.onprogress({lengthComputable: true, loaded: body.file.size, total: body.file.size});
        const reply = state.uploadReplies.shift();
        assert(reply, `Unexpected upload: ${body.file.name}`);
        if (typeof reply === 'function') { reply(this); return; }
        queueMicrotask(() => {
          if (reply.network) { this.onerror(); return; }
          this.status = reply.status ?? 201;
          this.responseText = reply.raw ?? JSON.stringify(reply.body);
          this.onload();
        });
      }
    },
    async fetch(path, options = {}) {
      state.fetches.push({path, options});
      if (path.endsWith('/status')) return response({version: 'test', config_revision: 1, sqlite: true, native: {svg: true, gif: true}});
      if (path.endsWith('/account')) return response({initialized: true, user: state.user, csrf: state.csrf || 'PRIVATE CSRF TOKEN'});
      if (path.endsWith('/logout')) { if (state.logout) return state.logout(); state.user = null; return response({}); }
      if (path.includes('/images?')) return response({images: [], total: 0});
      if (path.includes('/uploads/')) return state.poll(path, options);
      throw new Error(`Unexpected fetch: ${path}`);
    }
  });
  vm.runInContext(source, context);
  await settle();
  return {
    state, context, select, timers,
    async upload(files, replies) {
      state.uploadReplies.push(...replies); select('#files').files = files;
      const pending = select('#upload').listeners.click(); await settle(); return {pending};
    },
    async tick(expected = 1000) {
      const timer = timers.shift(); assert(timer, 'Expected a scheduled wait');
      assert.equal(timer.delay, expected);
      now = timer.at;
      timer.callback(); await settle();
    },
    async advance(seconds) {
      const until = now + seconds * 1000;
      while (timers.length && timers[0].at <= until) {
        now = timers[0].at;
        while (timers[0]?.at === now) timers.shift().callback();
        await settle();
      }
      now = until;
    },
    async hidden(hidden) {
      document.hidden = hidden;
      document.listeners.visibilitychange();
      await settle();
    },
    async account(user) { state.user = user; await context.loadAccount(); await settle(); },
    records(id = state.user?.id) { return JSON.parse(saved.get(storageKey(id)) || '[]'); }
  };
}
const completed = (id, url = `/image/${id}`) => ({body: {id, state: 'completed', url}});
const names = rows => rows.map(row => row.children[0].textContent);
const retryControls = row => ({input: row.children[3].children[0].children[0], button: row.children[3].children[1], message: row.children[3].children[2]});

// Persistent metadata survives page closure, account switches and explicit logout.
const saved = new Map([[storageKey(1), JSON.stringify([record('old.png'), {...record('old.png', 'legacy-independent-record'), lastModified: 200}])], [storageKey(2), JSON.stringify([record('other.png')])]]);
let app = await browser({saved});
assert.deepEqual(names(app.select('#upload-history').children), ['old.png', 'old.png']);
await app.upload([file('new.png')], [{network: true}]);
assert.deepEqual(app.records().map(item => item.name), ['old.png', 'old.png', 'new.png']);
assert.deepEqual(names(app.select('#upload-results').children), ['new.png']);
const serialized = saved.get(storageKey(1));
assert(!serialized.includes('PRIVATE'), 'History must not persist file contents or credentials');
for (const item of app.records()) assert.deepEqual(Object.keys(item).sort(), ['id', 'key', 'lastModified', 'name', 'size']);
await app.account(owner(2));
assert.deepEqual(names(app.select('#upload-history').children), ['other.png']);
assert.equal(app.select('#upload-results').children.length, 0);
await app.account(owner(1));
assert.deepEqual(names(app.select('#upload-history').children), ['old.png', 'old.png', 'new.png']);
await app.select('#logout').listeners.click();
assert.equal(app.select('#upload-history').children.length, 0);
assert.deepEqual(app.records(1).map(item => item.name), ['old.png', 'old.png', 'new.png']);
app = await browser({saved});
assert.deepEqual(names(app.select('#upload-history').children), ['old.png', 'old.png', 'new.png']);

// Reupload requires the original metadata, starts a fresh request and removes only its associated entry.
const restored = app.select('#upload-history').children[0];
const controls = retryControls(restored);
for (const candidate of [undefined, file('different.png'), file('old.png', 13), file('old.png', 12, 101)]) {
  controls.input.files = candidate ? [candidate] : [];
  await controls.button.listeners.click();
  assert.equal(app.state.sent.length, 0);
  assert.match(controls.message.textContent, /same name, size and modification time/);
}
controls.input.files = [file('old.png')];
app.state.uploadReplies.push(request => {
  assert.equal(restored.children[2].value, 99, 'The new request reports its own transfer progress');
  assert.equal(request.method, 'POST'); assert.equal(request.path, '/api/v1/uploads');
  queueMicrotask(() => { request.status = 201; request.responseText = JSON.stringify({id: 'fresh', state: 'completed', url: '/image/fresh'}); request.onload(); });
});
await controls.button.listeners.click();
assert.equal(app.state.sent.length, 1);
assert.equal(app.state.sent[0].file, controls.input.files[0]);
assert.equal(restored.children[2].value, 100);
assert.deepEqual(app.records().map(item => item.name), ['old.png', 'new.png']);
assert.equal(app.records()[0].lastModified, 200, 'Same-name independent records survive associated success');
assert(!saved.get(storageKey(1)).includes('PRIVATE'));

// Old records have no expiry and malformed/unavailable browser storage does not break uploading.
const ancient = new Map([[storageKey(1), JSON.stringify([{...record('ancient.png'), created_at: 1, expires_at: 2}])]]);
const old = await browser({saved: ancient});
assert.deepEqual(names(old.select('#upload-history').children), ['ancient.png']);
await old.upload([file('today.png')], [completed('today')]);
assert.deepEqual(old.records().map(item => item.name), ['ancient.png']);
for (const value of ['{broken', '{}', 'null', '[null,2,{"name":3}]']) {
  const damaged = await browser({saved: new Map([[storageKey(1), value]])});
  await damaged.upload([file('valid.png')], [completed('valid')]);
  assert.equal(damaged.select('#upload-results').children[0].children[2].value, 100);
}
const denied = await browser({storageError: true});
await denied.upload([file('valid.png')], [completed('valid')]);
assert.equal(denied.select('#upload-results').children[0].children[2].value, 100);
assert.match(denied.select('#history-status').textContent, /unavailable|cannot be restored/i, 'Failed storage must leave a visible recovery warning');

// Clearing persisted history also prevents an active batch from recreating forgotten records.
const clearing = await browser({saved: new Map([[storageKey(1), JSON.stringify([record('retained.png')])]])});
let finishCleared;
const {pending: clearedBatch} = await clearing.upload([file('active.png')], [request => {
  finishCleared = () => request.onerror();
}]);
assert.deepEqual(clearing.records().map(item => item.name), ['retained.png', 'active.png']);
await clearing.select('#clear-upload-history').listeners.click();
assert.equal(clearing.select('#upload-history').children.length, 0);
assert.deepEqual(clearing.records(), []);
finishCleared(); await clearedBatch;
assert.deepEqual(clearing.records(), [], 'Late upload results must not restore manually cleared history');
const clearedPage = await browser({saved: clearing.state.saved});
assert.equal(clearedPage.select('#upload-history').children.length, 0);
await clearing.upload([file('later.png')], [{network: true}]);
assert.deepEqual(clearing.records().map(item => item.name), ['later.png']);

// Known temporary admission failures wait without advancing the selection order.
for (const code of ['upload_capacity', 'resource_cooldown']) {
  const waiting = await browser();
  const {pending} = await waiting.upload([file('first.png'), file('second.png')], [
    {status: 429, body: {error: 'Busy', code}}, completed('first'), completed('second')
  ]);
  assert.deepEqual(waiting.state.sent.map(item => item.file.name), ['first.png']);
  assert.match(waiting.select('#upload-results').children[0].children[1].textContent, /Waiting/);
  assert.equal(waiting.select('#logout').disabled, true);
  await waiting.tick(); await pending;
  assert.deepEqual(waiting.state.sent.map(item => item.file.name), ['first.png', 'first.png', 'second.png']);
  assert.deepEqual(names(waiting.select('#upload-results').children), ['first.png', 'second.png']);
  assert.equal(waiting.select('#logout').disabled, false);
}
for (const rejected of [
  {status: 429, body: {error: 'No storage', code: 'storage_quota'}},
  {network: true}, {status: 200, raw: '<html>unknown outcome</html>'}
]) {
  const failed = await browser();
  const {pending} = await failed.upload([file('failed.png'), file('next.png')], [rejected, completed('next')]);
  await pending;
  assert.deepEqual(failed.state.sent.map(item => item.file.name), ['failed.png', 'next.png']);
  assert.equal(failed.timers.length, 0, 'Unknown outcomes and quota must not automatically resubmit');
  assert.equal(failed.select('#upload-results').children[0].children[2].hidden, true);
  assert.equal(failed.records()[0].name, 'failed.png');
}

// A restored terminal receipt is checked once. Cancellation and incomplete results stay until manually cleared.
const savedUpload = () => new Map([[storageKey(1), JSON.stringify([record('history.png', 'history', 'known')])]]);
const requests = app => app.state.fetches.filter(call => call.path.includes('/uploads/'));
for (const receipt of [
  {state: 'cancelled', error: 'Account deletion cancelled this task'},
  {state: 'completed'},
  {state: 'failed', error: 'Validation failed'},
  {state: 'completed', url: '/image/known'}
]) {
  const history = await browser({saved: savedUpload()});
  history.state.poll = async () => response({id: 'known', ...receipt});
  await history.tick();
  await history.advance(6);
  assert.equal(requests(history).length, 1, `Restored ${receipt.state} should stop after its first receipt`);
  assert.equal(history.timers.length, 0);
  const [, status, progress, retry] = history.select('#upload-history').children[0].children;
  if (receipt.url) {
    assert.equal(progress.value, 100);
    assert.deepEqual(history.records(), []);
    continue;
  }
  assert.equal(progress.hidden, true);
  assert.equal(retry.hidden, receipt.state !== 'failed');
  assert.match(status.textContent, receipt.state === 'completed' ? /incomplete|missing/i : /cancelled|failed/i);
  assert(!status.children.some(child => child.href || child.listeners?.click));
  assert.equal(history.records()[0].id, 'known');
  await history.select('#clear-upload-history').listeners.click();
  assert.deepEqual(history.records(), []);
  assert.equal(history.select('#upload-history').children.length, 0);
}

// Direct upload responses use the same stop and completion rules as restored history.
const terminal = await browser();
await terminal.upload([file('cancelled.png'), file('incomplete.png'), file('ok.svg')], [
  {status: 202, body: {id: 'cancelled', state: 'cancelled', retryable: true}},
  {body: {id: 'incomplete', state: 'completed'}},
  completed('ok')
]);
const [cancelled, incomplete] = terminal.select('#upload-results').children;
assert.match(cancelled.children[1].textContent, /cancelled/i);
assert.match(incomplete.children[1].textContent, /missing|incomplete/i);
for (const row of [cancelled, incomplete]) {
  assert.equal(row.children[2].hidden, true);
  assert.equal(row.children[3].hidden, true);
  assert(!row.children[1].children.some(child => child.href || child.listeners?.click));
}
assert.equal(terminal.timers.length, 0);
assert.match(terminal.select('#total-progress').textContent, /Completed: 1\/3/);
assert.deepEqual(terminal.records().map(entry => entry.id), ['cancelled', 'incomplete']);
await terminal.select('#copy-urls').listeners.click();
assert.equal(terminal.state.clipboard, 'https://example.invalid/image/ok');

// All five live states keep a single poll going, including the temporary fallback while waiting to retry.
const live = await browser({saved: savedUpload()});
const liveRow = live.select('#upload-history').children[0];
for (const state of ['receiving', 'received', 'queued', 'processing', 'retry_wait']) {
  const extra = state === 'retry_wait' ? {temporary: true, url: '/image/known', next_retry_at: 1893456000000} : {};
  live.state.poll = async () => response({id: 'known', state, ...extra});
  await live.tick(state === 'processing' ? 2000 : 1000);
  assert.equal(live.timers.length, 1);
  assert.equal(liveRow.children[2].hidden, false);
  assert.notEqual(liveRow.children[2].value, 100);
  assert.equal(live.records()[0].id, 'known');
}
assert.match(liveRow.children[1].textContent, /2030/);
live.state.poll = async () => response({id: 'known', state: 'completed'});
await live.hidden(true);
await live.advance(6);
await live.hidden(false);
await live.advance(2);
assert.equal(requests(live).length, 5, 'Restoring visibility must respect the server retry time');
await live.advance(1);
assert.equal(requests(live).length, 6);
assert.equal(live.timers.length, 0);
assert.equal(liveRow.children[2].hidden, true);
await live.select('#copy-urls').listeners.click();
assert.equal(live.state.clipboard, '', 'An incomplete response cannot reuse a previous temporary URL');

// Queue delay grows only while queued. Hidden tabs pause, then catch up without duplicating requests.
const queued = await browser();
await queued.upload([file('pending.png')], [{status: 202, body: {id: 'pending', state: 'queued'}}]);
for (const delay of [1000, 2000, 4000, 8000, 8000]) await queued.tick(delay);
assert.equal(queued.state.writes, 2, 'Save the selection and assigned ID, never unchanged receipts');
await queued.hidden(true);
assert.equal(queued.timers.length, 0);
await queued.advance(15);
assert.equal(requests(queued).length, 5);
queued.state.poll = async () => response({id: 'pending', state: 'processing'});
await queued.hidden(false);
await queued.tick(0);
queued.state.poll = async () => response(completed('pending').body);
await queued.tick();
assert.equal(queued.timers.length, 0);
assert.equal(queued.state.writes, 3);
assert.deepEqual(queued.records(), []);

// Burst completions must not start one lookup per row in parallel or rewrite history for every reply.
for (const count of [1, 10, 100]) {
  const batch = await browser();
  const ids = Array.from({length: count}, (_, i) => 'item-' + i);
  await batch.upload(ids.map(id => file(id + '.png')), ids.map(id => ({status: 202, body: {id, state: 'queued'}})));
  assert.deepEqual(batch.records().map(item => item.id), ids, 'Every accepted ID survives interruption');
  assert.equal(batch.state.writes, count + 1);
  const restored = await browser({saved: batch.state.saved});
  let active = 0, peak = 0;
  restored.state.poll = async path => {
    peak = Math.max(peak, ++active);
    await Promise.resolve();
    active--;
    return response(completed(path.split('/').at(-1)).body);
  };
  restored.state.fetches.length = 0;
  await restored.advance(1);
  assert.equal(requests(restored).length, count);
  assert.equal(peak, Math.min(6, count));
  assert.equal(restored.state.writes, 1);
  assert.equal(restored.state.fetches.filter(call => call.path.endsWith('/account')).length, 1);
  assert.equal(restored.state.fetches.filter(call => call.path.includes('/images?')).length, 1);
  assert.equal(restored.timers.length, 0);
  assert.deepEqual(restored.records(), []);
  await restored.select('#copy-urls').listeners.click();
  assert.equal(restored.state.clipboard, ids.map(id => 'https://example.invalid/image/' + id).join('\n'));
}

// A transport that ignores abort must not occupy every slot indefinitely.
const slowIDs = Array.from({length: 7}, (_, i) => 'slow-' + i);
async function stalledChecks() {
  const saved = new Map([
    [storageKey(1), JSON.stringify(slowIDs.map(id => record(id, id, id)))],
    [storageKey(2), JSON.stringify([record('other', 'other', 'other')])]
  ]);
  const app = await browser({saved});
  const held = [];
  app.state.poll = path => held.length < 6 ? new Promise(resolve => held.push(resolve))
    : response(completed(path.split('/').at(-1)).body);
  await app.advance(1);
  assert.equal(requests(app).length, 6);
  return {app, held};
}
const {app: stalled, held} = await stalledChecks();
await stalled.advance(29);
assert.equal(requests(stalled).length, 6);
await stalled.advance(1);
assert.equal(requests(stalled).length, 7, 'A seventh row must progress when the six earlier checks time out');
assert(requests(stalled).slice(0, 6).every(call => call.options.signal.aborted));
assert.deepEqual(stalled.records().map(item => item.id), slowIDs.slice(0, 6));
assert.match(stalled.select('#upload-history').children[0].children[1].textContent, /timed out/i);
for (const finish of held) finish(response({}, 401));
await settle();
assert.equal(stalled.select('#account-form').hidden, true, 'A late 401 after timeout must not revoke the account');
await stalled.advance(1);
assert.equal(requests(stalled).length, 13);
assert.deepEqual(stalled.records(), []);
assert.equal(stalled.timers.length, 0);

// Switching users or replacing the same session must free every slot immediately.
for (const id of [1, 2]) {
  const {app, held} = await stalledChecks();
  app.state.csrf = 'replacement-session';
  await app.account(owner(id));
  assert(requests(app).every(call => call.options.signal.aborted));
  await app.advance(1);
  assert.deepEqual(app.records(), [], 'The new session checks its own history without waiting for the old one');
  for (const finish of held) finish(response(completed('slow-0', '/private/stale').body));
  await settle();
  await app.select('#copy-urls').listeners.click();
  const current = id === 1 ? slowIDs : ['other'];
  assert.equal(app.state.clipboard, current.map(item => 'https://example.invalid/image/' + item).join('\n'));
  if (id !== 1) assert.deepEqual(app.records(1).map(item => item.id), slowIDs);
  assert.equal(app.timers.length, 0);
}

// Staggered replies share the account check even if one ticket remains pending.
const staggered = await browser();
await staggered.upload([file('a'), file('b'), file('c')], ['a', 'b', 'c'].map(id => ({status: 202, body: {id, state: 'queued'}})));
staggered.state.fetches.length = 0;
staggered.state.poll = async path => response(completed(path.split('/').at(-1)).body);
await staggered.tick();
await staggered.tick();
assert.deepEqual(staggered.records().map(item => item.id), ['c']);
const accountCalls = app => app.state.fetches.filter(call => call.path.endsWith('/account')).length;
assert.equal(accountCalls(staggered), 0);
staggered.state.heartbeat(); await settle();
assert.equal(accountCalls(staggered), 1);
assert.equal(staggered.state.fetches.filter(call => call.path.includes('/images?')).length, 1);
let finishHidden;
staggered.state.poll = () => new Promise(resolve => { finishHidden = resolve; });
await staggered.tick();
await staggered.hidden(true);
finishHidden(response(completed('c').body)); await settle();
assert.deepEqual(staggered.records(), [], 'Already received successes remain durable in the background');
assert.equal(accountCalls(staggered), 1);
await staggered.hidden(false);
assert.equal(accountCalls(staggered), 2);
assert.equal(staggered.state.fetches.filter(call => call.path.includes('/images?')).length, 2);
assert.equal(staggered.timers.length, 0);

// A retry can race cancellation. A detached control cannot resubmit after the row has changed.
const retrying = await browser({saved: savedUpload()});
retrying.state.poll = async () => response({id: 'known', state: 'failed', retryable: true});
await retrying.tick();
assert.equal(retrying.timers.length, 0);
const [, retryStatus, retryProgress, retryUpload] = retrying.select('#upload-history').children[0].children;
assert.equal(retryUpload.hidden, true);
const retryConversion = retryStatus.children.find(child => child.textContent === 'Retry conversion');
let finishRetry;
retrying.state.poll = () => new Promise(resolve => { finishRetry = resolve; });
const inFlight = retryConversion.listeners.click();
const duplicate = retryConversion.listeners.click();
assert.equal(requests(retrying).length, 2, 'One read and one retry');
finishRetry(response({id: 'known', state: 'cancelled'}));
await Promise.all([inFlight, duplicate]);
assert.match(retryStatus.textContent, /cancelled/i);
assert.equal(retryProgress.hidden, true);
retrying.state.poll = async () => response({id: 'known', state: 'queued'});
await retryConversion.listeners.click();
assert.equal(requests(retrying).length, 2);
assert.equal(retrying.timers.length, 0);

// A manual conversion retry passes its receipt through the same scheduling rules as an upload.
const converting = await browser();
await converting.upload([file('retry.png')], [{body: {id: 'manual', state: 'failed', retryable: true}}]);
const [, conversionStatus, conversionProgress] = converting.select('#upload-results').children[0].children;
converting.state.poll = async () => response({id: 'manual', state: 'retry_wait', next_retry_at: Date.UTC(2030, 0, 1)});
await conversionStatus.children.find(child => child.textContent === 'Retry conversion').listeners.click();
assert.equal(conversionProgress.hidden, false);
assert.match(conversionStatus.textContent, /2030/);
converting.state.poll = async () => response(completed('manual').body);
await converting.tick(15000);
assert.equal(conversionProgress.value, 100);
assert.deepEqual(converting.records(), []);
assert.equal(converting.timers.length, 0);

// Clearing history or logging out while a poll is in flight invalidates its response.
for (const control of ['#clear-upload-history', '#logout']) {
  const late = await browser({saved: savedUpload()});
  let finish;
  late.state.poll = () => new Promise(resolve => { finish = resolve; });
  await late.tick();
  await late.select(control).listeners.click();
  assert.equal(requests(late)[0].options.signal.aborted, true);
  finish(response({id: 'known', state: 'processing', temporary: true, url: '/image/known'}));
  await settle();
  await late.advance(6);
  assert.equal(requests(late).length, 1);
  assert.equal(late.timers.length, 0);
  assert.equal(late.select('#upload-history').children.length, 0);
  assert.equal(late.records(1).length, control === '#logout' ? 1 : 0);
  await late.select('#copy-urls').listeners.click();
  assert.equal(late.state.clipboard, '');
}

// Only authoritative ready links reach 100; fallback copying follows selection order across batches.
const links = await browser();
await links.upload([file('first.png'), file('second.png')], [
  {status: 202, body: {id: 'first', state: 'retry_wait', temporary: true, url: '/temporary/first'}},
  {status: 202, body: {id: 'second', state: 'retry_wait', temporary: true, url: '/temporary/second'}}
]);
const rows = links.select('#upload-results').children;
assert.notEqual(rows[0].children[2].value, 100);
assert.notEqual(rows[1].children[2].value, 100);
await links.select('#copy-urls').listeners.click();
assert.equal(links.state.clipboard, 'https://example.invalid/temporary/first\nhttps://example.invalid/temporary/second');
links.state.poll = async path => response(path.endsWith('/first') ? {id: 'first', state: 'processing'} : {id: 'second', state: 'completed', url: '/image/second'});
await links.tick();
assert.notEqual(rows[0].children[2].value, 100, 'A pending receipt is not ready');
await links.tick();
assert.equal(rows[1].children[2].value, 100);
links.state.poll = async () => response({id: 'first', state: 'completed', url: '/image/first'});
await links.tick();
assert.equal(rows[0].children[2].value, 100, 'Polling must acquire a late final URL');
await links.upload([file('third.png')], [completed('third')]);
assert.deepEqual(names(links.select('#upload-results').children), ['first.png', 'second.png', 'third.png']);
await links.select('#copy-markdown').listeners.click();
assert.equal(links.state.clipboard, '![](https://example.invalid/image/first)\n![](https://example.invalid/image/second)\n![](https://example.invalid/image/third)');

// A transient poll failure recovers; delayed responses from the old account never enter the new account.
const polling = await browser();
await polling.upload([file('pending.png')], [{status: 202, body: {id: 'pending', state: 'queued'}}]);
polling.state.poll = async () => { throw new Error('Offline'); };
await polling.tick();
assert.match(polling.select('#upload-results').children[0].children[1].textContent, /Cannot refresh/);
assert.equal(polling.records()[0].id, 'pending');
polling.state.poll = async () => response({id: 'other', state: 'completed', url: '/image/other'});
await polling.tick();
assert.equal(polling.records()[0].id, 'pending');
await polling.select('#copy-urls').listeners.click();
assert.equal(polling.state.clipboard, '', 'An unrelated receipt cannot replace a pending upload');
polling.state.poll = async () => response({id: 'pending', state: 'completed', url: '/image/pending'});
await polling.tick();
assert.equal(polling.select('#upload-results').children[0].children[2].value, 100);
assert.deepEqual(polling.records(), []);
await polling.upload([file('old-account.png')], [{status: 202, body: {id: 'old-account', state: 'queued'}}]);
let resolvePoll;
polling.state.poll = () => new Promise(resolve => { resolvePoll = resolve; });
await polling.tick();
await polling.account(owner(2));
resolvePoll(response({id: 'old-account', state: 'completed', url: '/private/old-account'})); await settle();
assert.equal(polling.select('#upload-results').children.length, 0);
assert.equal(polling.select('#upload-history').children.length, 0);
assert.equal(polling.state.saved.has(storageKey(2)), false);
await polling.select('#copy-urls').listeners.click();
assert.equal(polling.state.clipboard, '');
assert.equal(polling.records(1)[0].id, 'old-account');
// Independently opened tabs merge additions, and same-name records retain distinct associations.
const shared = new Map();
const tabA = await browser({saved: shared});
const tabB = await browser({saved: shared});
await tabA.upload([file('same.png')], [{network: true}]);
const firstKey = tabA.records()[0].key;
await tabB.upload([file('same.png')], [{status: 202, body: {id: 'tab-b', state: 'queued'}}]);
assert.equal(tabB.records().length, 2, 'A stale tab must preserve the other tab additions');
assert.equal(new Set(tabB.records().map(item => item.key)).size, 2);
await tabA.upload([file('extra.png')], [{network: true}]);
assert.deepEqual(tabA.records().map(item => item.name), ['same.png', 'same.png', 'extra.png']);
tabB.state.poll = async () => response({id: 'tab-b', state: 'queued'});
await tabB.tick();
assert.equal(tabB.records().length, 3, 'Polling must preserve entries added by another tab');
tabB.state.poll = async () => response({id: 'tab-b', state: 'completed', url: '/image/tab-b'});
await tabB.tick(2000);
assert.deepEqual(tabB.records().map(item => item.key), [firstKey, tabA.records().find(item => item.name === 'extra.png').key]);
await tabA.upload([file('after-success.png')], [{network: true}]);
assert.equal(tabA.records().length, 3, 'Other-tab success removes only its own same-name record');

// Late polling from stale tabs cannot resurrect completed or manually cleared shared entries.
const concurrent = new Map([[storageKey(1), JSON.stringify([record('duplicate.png', 'one', 'one'), record('duplicate.png', 'two', 'two')])]]);
const completedTab = await browser({saved: concurrent});
const staleTab = await browser({saved: concurrent});
completedTab.state.poll = async () => response({id: 'one', state: 'completed', url: '/image/one'});
await completedTab.tick();
assert.deepEqual(completedTab.records().map(item => item.key), ['two']);
staleTab.state.poll = async path => response({id: path.split('/').at(-1), state: 'queued'});
await staleTab.tick();
assert.deepEqual(staleTab.records().map(item => item.key), ['two'], 'Stale polling cannot recreate another tab successful record');
await completedTab.select('#clear-upload-history').listeners.click();
await staleTab.tick();
assert.deepEqual(staleTab.records(), [], 'Stale polling cannot recreate another tab manually cleared records');

// A rejected logout resumes receipt polling; a lost response after server logout still clears account data.
const logoutFailure = await browser();
await logoutFailure.upload([file('pending-logout.png')], [{status: 202, body: {id: 'pending-logout', state: 'queued'}}]);
logoutFailure.state.logout = async () => { throw new Error('Logout network failure'); };
let resumedPolls = 0;
logoutFailure.state.poll = async () => { resumedPolls++; return response({id: 'pending-logout', state: 'completed', url: '/image/pending-logout'}); };
await logoutFailure.select('#logout').listeners.click();
assert.equal(logoutFailure.select('#account-form').hidden, true);
assert.equal(logoutFailure.timers.length, 1, 'The prior revision timer was discarded before resuming');
await logoutFailure.tick();
assert.equal(resumedPolls, 1);
assert.equal(logoutFailure.select('#upload-results').children[0].children[2].value, 100);
await logoutFailure.upload([file('lost-response.png')], [{status: 202, body: {id: 'lost-response', state: 'queued'}}]);
logoutFailure.state.logout = async () => { logoutFailure.state.user = null; throw new Error('Logout response lost'); };
await logoutFailure.select('#logout').listeners.click();
assert.equal(logoutFailure.select('#account-form').hidden, false);
assert.equal(logoutFailure.select('#upload-results').children.length, 0);
assert.equal(logoutFailure.select('#upload-history').children.length, 0);
assert.equal(logoutFailure.records(1)[0].id, 'lost-response');

console.log('Browser recovery passed: account-bound persistence, selective retry cleanup, safe reselection, capacity waits, ordered links, storage failures, terminal receipts and polling isolation.');
