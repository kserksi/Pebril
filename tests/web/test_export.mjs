import assert from 'node:assert/strict';
import {spawnSync} from 'node:child_process';
import {readFileSync} from 'node:fs';
import vm from 'node:vm';

const source = asset => readFileSync(new URL('../../internal/server/web/' + asset, import.meta.url), 'utf8');
const zipModule = 'data:text/javascript;base64,' + Buffer.from(source('export-zip.js')).toString('base64');
const {browserZipLimit, writeZip} = await import(zipModule);

const contents = ['123456789', 'image with \u0000 embedded byte'];
const files = contents.map((content, index) => ({
  id: 'image-' + index, name: 'image-' + index + '.webp', bytes: Buffer.byteLength(content)
}));

function payload(text) {
  const bytes = new TextEncoder().encode(text);
  return new ReadableStream({
    start(controller) {
      controller.enqueue(bytes.subarray(0, 3));
      controller.enqueue(bytes.subarray(3));
      controller.close();
    }
  });
}

function inspectArchive(parts) {
  const result = spawnSync('python3', ['-c', [
    'import io,json,sys,zipfile',
    'with zipfile.ZipFile(io.BytesIO(sys.stdin.buffer.read())) as archive:',
    '    assert archive.testzip() is None',
    '    assert all(item.compress_type == zipfile.ZIP_STORED for item in archive.infolist())',
    '    print(json.dumps([archive.namelist(), [archive.read(name).decode() for name in archive.namelist()]]))'
  ].join('\n')], {input: Buffer.concat(parts)});
  assert.equal(result.status, 0, result.stderr.toString());
  assert.deepEqual(JSON.parse(result.stdout), [files.map(file => file.name), contents]);
}

const parts = [];
const progress = [];
await writeZip(files, {
  open: id => payload(contents[files.findIndex(file => file.id === id)]),
  write: chunk => parts.push(chunk),
  progress: (...values) => progress.push(values)
});
inspectArchive(parts);
assert.deepEqual(progress, [[0, 2], [1, 2], [2, 2]]);

const noIO = {open: () => assert.fail('Export should not start'), write: () => assert.fail('Archive should not start')};
await assert.rejects(writeZip([{...files[0], bytes: browserZipLimit}], {...noIO, byteLimit: browserZipLimit}), /256 MiB/);
await assert.rejects(writeZip([{...files[0], bytes: 0xffffffff}], noIO), /4 GiB/);
await assert.rejects(writeZip([{...files[0], name: '../image.webp'}], noIO), /invalid/);
await assert.rejects(writeZip(files, {open: () => payload(''), write() {}}), /ended early/);
await assert.rejects(writeZip([files[0], {...files[0], name: files[0].name.toUpperCase()}], noIO), /invalid/);
const interrupted = new AbortController();
await assert.rejects(writeZip([files[0]], {
  signal: interrupted.signal,
  open: () => payload(contents[0]),
  write: () => interrupted.abort()
}), {name: 'AbortError'});

// Include both copies of the name and the ZIP headers when testing exact limits.
// Stop at the first output chunk, without creating a multi-gigabyte payload.
const one = files[0];
const overhead = 22 + 30 + 16 + 46 + 2 * one.name.length;
const diskZipLimit = 0xfffffffe;
async function capacity(items, byteLimit, expected, outcome) {
  let report;
  let writes = 0;
  await assert.rejects(writeZip(items, {
    ...noIO, byteLimit,
    capacity(value) { report = value; },
    write() { writes++; throw new Error('Writing started'); }
  }), outcome ?? /Writing started/);
  assert.deepEqual(report, {count: items.length, ...expected});
  assert.equal(writes, outcome ? 0 : 1);
}
for (const limit of [browserZipLimit, diskZipLimit]) {
  const browser = limit === browserZipLimit;
  const exact = [{...one, bytes: limit - overhead}];
  const beyond = [{...one, bytes: limit - overhead + 1}];
  await capacity(exact, limit, {bytes: limit, browser, disk: true});
  await capacity(beyond, limit, {bytes: limit + 1, browser: false, disk: browser}, browser ? /256 MiB/ : /4 GiB/);
  if (browser) await capacity(beyond, undefined, {bytes: limit + 1, browser: false, disk: true});
}
const entries = Array.from({length: 65534}, (_, i) => {
  const id = String(i).padStart(5, '0');
  return {id, name: id + '.png', bytes: 1};
});
const entrySize = 30 + 16 + 46 + 2 * '00000.png'.length + 1;
await capacity(entries, undefined, {bytes: 22 + 65534 * entrySize, browser: true, disk: true});
entries.push({id: '65534', name: '65534.png', bytes: 1});
await capacity(entries, undefined, {bytes: 22 + 65535 * entrySize, browser: false, disk: false}, /65,534/);
await assert.rejects(writeZip([{...one, bytes: Number.MAX_SAFE_INTEGER}], noIO), /range/);
await assert.rejects(writeZip([{...one, name: 'x'.repeat(65532) + '.png'}], noIO), /invalid/);

class Element {
  constructor() {
    this.events = {};
    this.hidden = true;
  }
  addEventListener(name, callback) { this.events[name] = callback; }
  removeAttribute(name) { delete this[name]; }
  click() { this.downloaded = true; }
}

async function page(fetch, showSaveFilePicker) {
  const elements = new Map();
  function querySelector(selector) {
    if (!elements.has(selector)) elements.set(selector, new Element());
    return elements.get(selector);
  }
  vm.runInNewContext(source('export.js').replace(/^import [^\n]+\n/, ''), {
    browserZipLimit, writeZip, Blob, AbortController, URL, fetch,
    document: {querySelector}, window: {showSaveFilePicker, addEventListener() {}},
    setTimeout: callback => callback()
  });
  await new Promise(resolve => setImmediate(resolve));
  return name => querySelector('#export-' + name);
}

const api = '/api/v1/deletion-export';
const info = {csrf: 'csrf-value', expires_at: Date.now() + 10000, remaining: 5};
const json = (value, status = 200) => new Response(JSON.stringify(value), {status});
function apiResponse(path, options, limits = files) {
  if (path === api) return json(info);
  if (path === api + '/attempts') {
    assert.equal(options.method, 'POST');
    assert.equal(options.headers['X-CSRF-Token'], info.csrf);
    return json({id: 'attempt-1', files: limits});
  }
  const match = /\/files\/(image-[01])$/.exec(path);
  if (match) return new Response(payload(contents[files.findIndex(file => file.id === match[1])]));
  assert.fail('Unexpected request ' + path);
}

let completed = 0;
let cancelled = 0;
let app = await page((path, options) => {
  if (path.endsWith('/complete')) {
    assert.equal(options.headers['X-CSRF-Token'], info.csrf);
    if (++completed === 1) throw new TypeError('Lost confirmation response');
    return json({remaining: 4});
  }
  if (options.method === 'DELETE') cancelled++;
  return apiResponse(path, options);
});
await app('start').events.click();
assert.equal(completed, 2);
assert.equal(cancelled, 0);
assert.equal(app('remaining').textContent, 4);
assert.equal(app('download').downloaded, true);
assert.equal(app('summary').hidden, false);
assert.match(app('summary').textContent, /2 images.*download the ZIP/);
assert(app('summary').textContent.includes(Buffer.concat(parts).length + ' bytes'));
inspectArchive([Buffer.from(await (await fetch(app('download').href)).arrayBuffer())]);
URL.revokeObjectURL(app('download').href);

completed = 0;
app = await page((path, options) => {
  if (path.endsWith('/complete')) completed++;
  if (options.method === 'DELETE') {
    cancelled++;
    return json({});
  }
  return apiResponse(path, options, [{...files[0], bytes: browserZipLimit}]);
});
await app('start').events.click();
assert.equal(completed, 0);
assert.equal(cancelled, 1);
assert.match(app('status').textContent, /256 MiB/);

assert(app('summary').textContent.includes((browserZipLimit + overhead).toLocaleString('en-US') + ' bytes'));
assert.match(app('summary').textContent, /1 image.*browser that supports saving directly to disk/);
assert.equal(app('disk').hidden, true);
assert.equal(app('remaining').textContent, 5);

// Reject before opening a disk writer, fetching any image or consuming a confirmation.
for (const [method, bytes, explanation] of [
  ['start', browserZipLimit, /Choose .*Save large ZIP to disk/],
  ['disk', diskZipLimit, /Neither save method/]
]) {
  const calls = [];
  let opened = false;
  app = await page((path, options) => {
    calls.push([options.method, path]);
    if (options.method === 'DELETE') return json({remaining: 5});
    return apiResponse(path, options, [{...one, bytes}]);
  }, async () => ({async createWritable() { opened = true; }}));
  await app(method).events.click();
  assert.deepEqual(calls, [['GET', api], ['POST', api + '/attempts'], ['DELETE', api + '/attempts/attempt-1']]);
  assert.equal(opened, false);
  assert.equal(app('summary').hidden, false);
  assert.match(app('summary').textContent, explanation);
  assert.equal(app('remaining').textContent, 5);
  assert.equal(app('disk').disabled, false);
}

app = await page((path, options) => {
  if (options.method === 'DELETE') throw new TypeError('Offline');
  return apiResponse(path, options, [{...one, bytes: browserZipLimit}]);
});
await app('start').events.click();
assert.match(app('status').textContent, /Could not verify cancellation/);
assert.equal(app('remaining').textContent, 5);

let closeCount = 0;
const diskPayload = [];
app = await page((path, options) => {
  if (path.endsWith('/complete')) {
    assert.equal(closeCount, 1);
    completed++;
    return json({remaining: 4});
  }
  return apiResponse(path, options);
}, async () => ({
  createWritable: async () => ({
    write(chunk) { diskPayload.push(chunk); },
    close() { closeCount++; },
    abort() { assert.fail('Disk ZIP should not be aborted'); }
  })
}));
assert.equal(app('disk').hidden, false);
await app('disk').events.click();
assert.equal(completed, 1);
assert.equal(app('download').hidden, true);
inspectArchive(diskPayload);

// Restoration or expiry can revoke access after a valid manifest, before the first file.
for (const code of [401, 404, 410]) {
  let confirmations = 0;
  let releases = 0;
  let sessions = 0;
  let aborts = 0;
  let summaryAtFirstFile;
  app = await page((path, options) => {
    if (path === api && ++sessions > 1) return json({}, 401);
    if (path.includes('/files/')) {
      summaryAtFirstFile = app('summary').textContent;
      return json({error: 'Export not available'}, code);
    }
    if (path.endsWith('/complete')) confirmations++;
    if (options.method === 'DELETE') { releases++; return json({}); }
    return apiResponse(path, options);
  }, async () => ({createWritable: async () => ({
    async write() {},
    async abort() { aborts++; }
  })}));
  await app('disk').events.click();
  assert.match(summaryAtFirstFile, /2 images.*download the ZIP or save it directly to disk/);
  assert.equal(releases, 1);
  assert.equal(aborts, 1);
  assert.equal(confirmations, 0);
  assert.equal(app('summary').hidden, true);
  assert.equal(app('summary').textContent, '');
  assert.equal(app('login').hidden, false);
  assert.equal(app('actions').hidden, true);
}

let releaseManifest;
let attemptsCancelled = 0;
app = await page((path, options) => {
  if (path === api + '/attempts') return new Promise(resolve => { releaseManifest = resolve; });
  if (options.method === 'DELETE') {
    attemptsCancelled++;
    return json({});
  }
  assert.equal(path, api);
  return json(info);
});
const waiting = app('start').events.click();
app('cancel').events.click();
releaseManifest(json({id: 'attempt-1', files}));
await waiting;
assert.equal(attemptsCancelled, 1);
assert.equal(app('status').textContent, 'Export cancelled.');
assert.equal(app('start').disabled, false);

app = await page((path, options) => {
  if (path === api + '/attempts') return json({error: 'Export session expired'}, 401);
  return apiResponse(path, options);
});
await app('start').events.click();
assert.equal(app('login').hidden, false);
assert.equal(app('actions').hidden, true);

console.log('Browser export ZIP, capacity, save methods, cancellation, grant loss and confirmation passed.');
