import {browserZipLimit, writeZip} from './export-zip.js';

const api = '/api/v1/deletion-export';
const filename = 'pebril-images.zip';
const element = name => document.querySelector('#export-' + name);
const login = element('login');
const actions = element('actions');
const start = element('start');
const disk = element('disk');
const cancel = element('cancel');
const confirm = element('confirm');
const progress = element('progress');
const summary = element('summary');
const download = element('download');
const status = element('status');
const diskAvailable = typeof window.showSaveFilePicker === 'function';

let session;
let remaining = 0;
let preparing = false;
let active;
let pending;
let downloadURL;

class RequestError extends Error {
  constructor(message, statusCode) {
    super(message);
    this.statusCode = statusCode;
  }
}

async function request(path = '', {method = 'GET', payload, csrf, signal, keepalive} = {}) {
  const headers = {};
  if (payload) headers['Content-Type'] = 'application/json';
  if (csrf) headers['X-CSRF-Token'] = csrf;
  const response = await fetch(api + path, {
    method, headers, mode: 'same-origin', redirect: 'error', credentials: 'same-origin',
    body: payload ? JSON.stringify(payload) : undefined, signal, keepalive
  });
  if (!response.ok) {
    const body = await response.json().catch(() => null);
    throw new RequestError(body?.error || 'The export request failed.', response.status);
  }
  return response;
}

function controls() {
  login.hidden = !!session;
  actions.hidden = !session;
  const unavailable = remaining < 1 || preparing || !!active || !!pending;
  start.disabled = unavailable;
  disk.hidden = !diskAvailable;
  disk.disabled = !diskAvailable || unavailable;
  cancel.hidden = !active || !active.cancellable;
  cancel.disabled = !!active?.controller.signal.aborted;
  confirm.hidden = !pending;
}

function setSession(value) {
  session = value;
  if (value) {
    remaining = value.remaining;
    element('remaining').textContent = remaining;
    const expiry = new Date(value.expires_at);
    element('expiry').dateTime = expiry.toISOString();
    element('expiry').textContent = expiry.toLocaleString();
  } else {
    clearDownload();
    summary.hidden = true;
    summary.textContent = '';
  }
  controls();
}

async function refreshSession() {
  try {
    const response = await request();
    setSession(await response.json());
  } catch (error) {
    if (error.statusCode !== 401) throw error;
    setSession(null);
  }
}

login.addEventListener('submit', async event => {
  event.preventDefault();
  const button = login.querySelector('button');
  const password = element('password');
  button.disabled = true;
  status.textContent = 'Signing in…';
  try {
    await request('/login', {
      method: 'POST',
      payload: {username: element('username').value, password: password.value}
    });
    await refreshSession();
    status.textContent = session ? '' : 'The export session is unavailable.';
  } catch (error) {
    status.textContent = error.message;
  } finally {
    password.value = '';
    button.disabled = false;
  }
});

function clearDownload() {
  if (downloadURL) URL.revokeObjectURL(downloadURL);
  downloadURL = undefined;
  download.removeAttribute('href');
  download.hidden = true;
}

async function completeAttempt(job) {
  async function post() {
    const response = await request(job.path + '/complete', {method: 'POST', csrf: job.csrf});
    return response.json();
  }
  try {
    return await post();
  } catch (error) {
    const code = error.statusCode;
    if (code && code !== 408 && code !== 429 && code < 500) throw error;
    await new Promise(resolve => setTimeout(resolve, 400));
    return post();
  }
}

async function confirmCompletion() {
  const job = pending;
  if (!job) return;
  confirm.disabled = true;
  status.textContent = 'Confirming the completed archive…';
  try {
    const result = await completeAttempt(job);
    remaining = result.remaining;
    element('remaining').textContent = remaining;
    pending = undefined;
    if (job.blob) {
      clearDownload();
      downloadURL = URL.createObjectURL(job.blob);
      download.href = downloadURL;
      download.hidden = false;
      download.click();
    }
    status.textContent = job.blob ? 'The ZIP is ready.' : 'The ZIP was saved to disk.';
  } catch (error) {
    if ([401, 403].includes(error.statusCode)) {
      pending = undefined;
      setSession(null);
      status.textContent = 'Sign in again to start another export.';
    } else if ([404, 409, 410].includes(error.statusCode)) {
      pending = undefined;
      status.textContent = 'The export attempt ended before confirmation.';
      await refreshSession().catch(() => {});
    } else {
      status.textContent = 'The ZIP was built but confirmation could not be verified. Retry confirmation.';
    }
  } finally {
    confirm.disabled = false;
    controls();
  }
}

function cancelAttempt(job, keepalive = false) {
  if (!job.path) return;
  // Page dismissal and a failed or cancelled write may race.
  return job.release ??= request(job.path, {method: 'DELETE', csrf: job.csrf, keepalive})
    .then(() => null, error => error);
}

function showCapacity({count, bytes, browser, disk}) {
  const size = `${count.toLocaleString('en-US')} ${count === 1 ? 'image' : 'images'} · ${bytes.toLocaleString('en-US')} bytes including ZIP headers. `;
  let methods;
  if (browser) {
    methods = diskAvailable ? 'You can download the ZIP or save it directly to disk.' : 'You can download the ZIP.';
  } else if (disk) {
    methods = diskAvailable ? 'Choose “Save large ZIP to disk”.' : 'Use a browser that supports saving directly to disk.';
  } else {
    methods = 'Neither save method can fit these images in one ZIP.';
  }
  summary.textContent = size + methods;
  summary.hidden = false;
}

async function buildArchive(toDisk) {
  if (!session || remaining < 1 || preparing || active || pending) return;
  preparing = true;
  controls();
  let fileHandle;
  if (toDisk) {
    try {
      fileHandle = await window.showSaveFilePicker({
        suggestedName: filename,
        types: [{description: 'ZIP archive', accept: {'application/zip': ['.zip']}}]
      });
    } catch (error) {
      if (error.name !== 'AbortError') status.textContent = 'The ZIP save location could not be opened.';
      preparing = false;
      controls();
      return;
    }
  }

  const job = {controller: new AbortController(), csrf: session.csrf, cancellable: true};
  const signal = job.controller.signal;
  preparing = false;
  active = job;
  clearDownload();
  summary.hidden = true;
  controls();
  status.textContent = 'Preparing image export…';
  const parts = [];
  let writable;
  try {
    // Keep the attempt ID even if Cancel is clicked while the manifest is loading.
    const response = await request('/attempts', {method: 'POST', csrf: job.csrf});
    const manifest = await response.json();
    job.path = '/attempts/' + encodeURIComponent(manifest.id);
    signal.throwIfAborted();
    await writeZip(manifest.files, {
      signal,
      capacity: showCapacity,
      byteLimit: fileHandle ? undefined : browserZipLimit,
      open: async id => (await request(job.path + '/files/' + encodeURIComponent(id), {signal})).body,
      // Open the disk writer only after the manifest passes both ZIP limits.
      write: async chunk => {
        if (!fileHandle) return parts.push(chunk);
        writable ??= await fileHandle.createWritable();
        signal.throwIfAborted();
        await writable.write(chunk);
      },
      progress: (done, total) => {
        progress.hidden = false;
        progress.max = total;
        progress.value = done;
        status.textContent = 'Archived ' + done + ' of ' + total + ' images.';
      }
    });
    signal.throwIfAborted();
    job.cancellable = false;
    controls();
    if (writable) await writable.close();
    pending = {path: job.path, csrf: job.csrf,
      blob: fileHandle ? undefined : new Blob(parts, {type: 'application/zip'})};
    await confirmCompletion();
  } catch (error) {
    if (writable) await writable.abort().catch(() => {});
    const releaseError = await cancelAttempt(job);
    status.textContent = signal.aborted ? 'Export cancelled.' : error.message;
    const codes = [error.statusCode, releaseError?.statusCode];
    if (codes.some(code => code === 401 || code === 403)) {
      setSession(null);
    } else if (codes.some(code => [404, 409, 410].includes(code))) {
      await refreshSession().catch(() => {});
    } else if (releaseError) {
      status.textContent += ' Could not verify cancellation. You may need to wait for the attempt to expire.';
    }
  } finally {
    active = undefined;
    progress.hidden = true;
    controls();
  }
}

start.addEventListener('click', () => buildArchive(false));
disk.addEventListener('click', () => buildArchive(true));
cancel.addEventListener('click', () => {
  active?.controller.abort();
  controls();
  status.textContent = 'Cancelling export…';
});
confirm.addEventListener('click', confirmCompletion);
window.addEventListener('pagehide', () => {
  if (active?.cancellable) {
    active.controller.abort();
    void cancelAttempt(active, true);
  }
});

refreshSession().catch(error => {
  controls();
  status.textContent = error.message;
});
