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
const interrupted = new AbortController();
await assert.rejects(writeZip([files[0]], {
  signal: interrupted.signal,
  open: () => payload(contents[0]),
  write: () => interrupted.abort()
}), {name: 'AbortError'});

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

console.log('Browser export ZIP, limits, cancellation, and confirmation passed.');
