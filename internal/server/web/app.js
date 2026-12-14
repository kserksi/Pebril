'use strict';
const box = document.querySelector('#status');
const button = document.querySelector('#refresh');
async function refresh() {
  button.disabled = true;
  try {
    const response = await fetch('/api/v1/status', {cache: 'no-store'});
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    const data = await response.json();
    const list = document.createElement('dl');
    const rows = [['Version', data.version], ['Configuration revision', data.config_revision], ['Database', data.database ? `${data.database.backend}: ${data.database.ready ? 'Available' : 'Failed'}` : (data.sqlite ? 'SQLite: Available' : 'Failed')], ['libvips', data.native.libvips_version], ['SVG sanitization', data.native.svg ? 'Self-test passed' : 'Failed'], ['GIF animation', data.native.gif ? 'Self-test passed' : 'Failed'], ['AVIF', data.native.avif_enabled ? 'Enabled' : 'Disabled']];
    for (const [name, value] of rows) {
      const label = document.createElement('dt');
      const result = document.createElement('dd');
      label.textContent = name;
      result.textContent = String(value);
      list.append(label, result);
    }
    box.className = '';
    box.replaceChildren(list);
  } catch (error) {
    box.className = 'error';
    box.textContent = `Failed to read status: ${error.message}`;
  } finally { button.disabled = false; }
}
button.addEventListener('click', refresh);
refresh();

let account = null;
let csrf = '';
let initializing = false;
let registering = false;
let sessionRevision = 0;
let accountRequest = 0;
let usersRequest = 0;
let galleryOffset = 0;
let galleryRequest = 0;
let galleryToolsRequest = 0;
let galleryFilter = '';
let galleryCursors = [null];
let galleryNext = null;
let galleryRevealedKey = null;
let detailRequest = 0;
const galleryLimit = 20;
const accountStatus = document.querySelector('#account-status');
const form = document.querySelector('#account-form');
const results = [];
const historyRows = [];
let historyStorageError = '';
const galleryDetail = document.querySelector('#gallery-detail');
let uploading = false;
let accountRefreshing = false;
let signingOut = false;
const receipts = receiptQueue();

let emailAvailable = false;
let emailOpen = '';
let emailRevision = 0;
let emailReady = false;
const emailInput = id => document.querySelector('#email-' + id);
const emailPanel = emailInput('panel');
const emailForm = emailInput('form');
const accountInput = name => document.querySelector(`#account-form input[name="${name}"]`);

function showField(label, input, show, required = show) {
  label.hidden = !show;
  input.disabled = !show;
  input.required = required;
}

// Only the start payload lives with the challenge. Codes and passwords stay in
// the form, and a rejected resend must not strand a still-valid challenge.
function verificationFlow(prefix, status, render, clearCodes) {
  const resend = document.querySelector('#' + prefix + '-resend');
  const edit = document.querySelector('#' + prefix + '-edit');
  const resendDelay = 60000;
  let operation = null;
  let timer;
  function current(request) {
    return request === operation && request.session === sessionRevision;
  }
  function canFinish() {
    return Boolean(operation?.challenge && !operation.busy);
  }
  function updateResend() {
    if (timer) clearTimeout(timer);
    edit.hidden = resend.hidden = !operation;
    if (!operation) return;
    const delay = operation.nextSend - Date.now();
    const remaining = Math.ceil(delay / 1000);
    resend.textContent = remaining > 0 ? `Resend in ${remaining}s` : 'Resend verification code';
    resend.disabled = operation.busy || remaining > 0;
    if (remaining > 0) timer = setTimeout(updateResend, Math.min(delay, 1000));
  }
  function reset() {
    operation = null;
    clearCodes();
    updateResend();
  }
  function refreshForm() {
    render();
    updateResend();
  }
  async function send() {
    const request = operation;
    if (!request || request.busy || Date.now() < request.nextSend) return;
    request.busy = true;
    refreshForm();
    status.textContent = 'Requesting verification code...';
    try {
      const value = await api('email/' + request.purpose + '/start', 'POST', request.payload);
      if (!current(request)) return;
      if (!value?.challenge) throw new Error('Missing challenge');
      request.challenge = value.challenge;
      request.secondCode = value.second_code;
      request.nextSend = Date.now() + resendDelay;
      clearCodes();
      status.textContent = request.purpose === 'recover'
        ? 'If your username and primary email match, a verification code has been sent.'
        : 'Enter the verification code sent by email.';
    } catch (error) {
      if (!current(request)) return;
      if (!error.status || error.status >= 500) {
        // Delivery can fail after the server has already replaced the old code.
        request.nextSend = Date.now() + resendDelay;
        status.textContent = 'Delivery is uncertain. Earlier codes may no longer work. Retry when the resend timer ends.';
      } else {
        status.textContent = error.status === 429
          ? 'Too many requests. Wait before requesting another code.' : error.message;
        if (!request.challenge) { reset(); render(); }
        else if (error.status === 429) request.nextSend = Date.now() + resendDelay;
      }
    } finally {
      if (current(request)) {
        request.busy = false;
        refreshForm();
      }
    }
  }
  resend.addEventListener('click', send);
  edit.addEventListener('click', () => {
    if (!operation) return;
    reset();
    status.textContent = '';
    render();
  });
  return {
    get active() { return Boolean(operation); },
    get purpose() { return operation?.purpose; },
    get hasChallenge() { return Boolean(operation?.challenge); },
    get secondCode() { return Boolean(operation?.secondCode); },
    get canSubmit() { return !operation || canFinish(); },
    reset,
    start(purpose, payload) {
      if (operation) return;
      operation = {purpose, payload, session: sessionRevision, nextSend: 0};
      return send();
    },
    async finish(data, complete) {
      if (!canFinish()) return;
      const request = operation;
      request.busy = true;
      refreshForm();
      const path = request.purpose === 'register' ? 'register' : 'email/' + request.purpose + '/finish';
      try {
        const value = await api(path, 'POST', {challenge: request.challenge, ...data});
        if (current(request)) await complete(value);
      } catch (error) {
        if (current(request)) status.textContent = error.message;
      } finally {
        if (current(request)) {
          request.busy = false;
          refreshForm();
        }
      }
    }
  };
}
const registration = verificationFlow('register', accountStatus, renderAccountMode, () => {
  accountInput('code').value = '';
});
const emailVerification = verificationFlow('email', emailInput('status'), renderEmailForm, () => {
  for (const id of ['code', 'second-code', 'current-password', 'password']) emailInput(id).value = '';
});

function registrationFields() {
  showField(document.querySelector('#register-email-label'), accountInput('email'), registering);
  showField(document.querySelector('#register-code-label'), accountInput('code'), registering && registration.hasChallenge);
  accountInput('email').readOnly = accountInput('username').readOnly = registration.active;
  document.querySelector('#account-submit').disabled = !registration.canSubmit;
}
function closeEmailPanel() {
  emailRevision++;
  if (emailOpen) emailForm.reset();
  emailReady = false;
  emailOpen = '';
  emailVerification.reset();
  emailPanel.hidden = true;
  emailInput('addresses').replaceChildren();
  emailInput('status').textContent = '';
}
function emailPurpose() {
  return emailOpen === 'recover' ? 'recover' : emailInput('operation').value;
}
function emailStartPayload(purpose) {
  if (purpose === 'password' && !emailInput('use-auxiliary').checked) return {email: ''};
  const email = emailInput('address').value;
  if (purpose === 'recover' || purpose === 'password') return {username: emailInput('username').value, email};
  return {email};
}
function renderEmailForm() {
  const {active, hasChallenge, secondCode, canSubmit} = emailVerification;
  const purpose = emailVerification.purpose || emailPurpose();
  const alternate = purpose === 'password' && emailInput('use-auxiliary').checked;
  const named = purpose === 'recover' || alternate;
  emailInput('title').textContent = purpose === 'recover' ? 'Recover your password' : 'Email and password settings';
  showField(emailInput('operation-label'), emailInput('operation'), !active && emailOpen !== 'recover', false);
  showField(emailInput('use-auxiliary-label'), emailInput('use-auxiliary'), !active && purpose === 'password', false);
  showField(emailInput('username-label'), emailInput('username'), !active && named);
  showField(emailInput('address-label'), emailInput('address'), !active && (purpose !== 'password' || alternate));
  showField(emailInput('current-password-label'), emailInput('current-password'), purpose === 'bind-primary' && hasChallenge);
  showField(emailInput('code-label'), emailInput('code'), hasChallenge);
  showField(emailInput('second-code-label'), emailInput('second-code'), secondCode);
  showField(emailInput('password-label'), emailInput('password'), hasChallenge && (purpose === 'password' || purpose === 'recover'));
  emailInput('address-caption').textContent = alternate ? 'Verified auxiliary email' : purpose === 'recover' ? 'Verified primary email' : 'Email address';
  emailInput('code-caption').textContent = secondCode ? 'Current primary email code' : 'Verification code';
  emailInput('submit').textContent = hasChallenge ? 'Verify and continue' : 'Send verification code';
  emailInput('submit').disabled = !emailReady || !canSubmit;
}
emailInput('operation').addEventListener('change', renderEmailForm);
emailInput('use-auxiliary').addEventListener('change', renderEmailForm);
emailInput('close').addEventListener('click', closeEmailPanel);
document.querySelector('#forgot-password').addEventListener('click', () => {
  closeEmailPanel();
  if (registering) {
    registering = false;
    registration.reset();
    form.reset();
    renderAccountMode();
    accountStatus.textContent = 'Sign in or create an account to upload images.';
  }
  emailOpen = 'recover';
  emailReady = true;
  emailPanel.hidden = false;
  renderEmailForm();
});
emailInput('settings').addEventListener('click', async () => {
  closeEmailPanel();
  const revision = emailRevision;
  emailOpen = 'settings';
  emailPanel.hidden = false;
  emailInput('status').textContent = 'Loading verified addresses...';
  renderEmailForm();
  try {
    const {emails} = await api('account/emails');
    if (revision !== emailRevision) return;
    const list = emails.map(email => {
      const item = document.createElement('li');
      item.textContent = (email.primary ? 'Primary: ' : 'Auxiliary: ') + email.address;
      return item;
    });
    const primary = emails.some(email => email.primary);
    const operation = emailInput('operation');
    operation.value = primary ? 'password' : 'bind-primary';
    for (const option of operation.options) option.disabled = primary === (option.value === 'bind-primary');
    emailInput('addresses').replaceChildren(...list);
    emailInput('status').textContent = primary ? '' : 'Bind a primary email before managing auxiliary addresses or changing your password.';
    emailReady = true;
    renderEmailForm();
  } catch (error) {
    if (revision === emailRevision) emailInput('status').textContent = error.message;
  }
});
emailForm.addEventListener('submit', async event => {
  event.preventDefault();
  if (!emailOpen || !emailReady) return;
  if (!emailVerification.active) {
    const purpose = emailPurpose();
    return emailVerification.start(purpose, emailStartPayload(purpose));
  }
  const {purpose, secondCode} = emailVerification;
  const input = {code: emailInput('code').value};
  if (secondCode) input.second_code = emailInput('second-code').value;
  if (purpose === 'bind-primary') input.password = emailInput('current-password').value;
  if (purpose === 'password' || purpose === 'recover') input.password = emailInput('password').value;
  await emailVerification.finish(input, () => {
    closeEmailPanel();
    if (purpose === 'password') {
      accountRequest++;
      applyAccount({initialized: true});
    }
    accountStatus.textContent = purpose === 'password' || purpose === 'recover' ? 'Password updated. Sign in with your new password.' : 'Verified email settings saved.';
  });
});
async function api(path, method = 'GET', data, signal) {
  const revision = sessionRevision;
  const authenticated = Boolean(account);
  const response = await fetch(`/api/v1/${path}`, {method, signal, cache:'no-store', headers:{'Content-Type':'application/json', 'X-CSRF-Token':csrf}, body:data ? JSON.stringify(data) : undefined});
  if (response.status === 401 && !signal?.aborted && authenticated && revision === sessionRevision) {
    expireSession();
    throw new Error('Your session has expired. Sign in again.');
  }
  if (response.status === 204) return;
  const value = await response.json();
  if (!response.ok) throw Object.assign(new Error(value.error || `HTTP ${response.status}`), {status: response.status, code: value.code});
  return value;
}
async function loadAccount(refreshLists = true) {
  const request = ++accountRequest;
  const revision = sessionRevision;
  const value = await api('account');
  if (request !== accountRequest || revision !== sessionRevision) return;
  applyAccount(value);
  if (refreshLists || revision !== sessionRevision) {
    await Promise.all([account?.admin ? loadUsers() : undefined, account ? loadGallery() : undefined]);
  }
}
function applyAccount(value) {
  const next = value.user || null;
  // Another tab can replace the session without changing the account ID.
  const changed = account?.id !== next?.id || (next && csrf !== (value.csrf || ''));
  emailAvailable = value.email_available ?? emailAvailable;
  if (changed) { savePending(); receipts.reset(); }
  account = next;
  if (changed) {
    sessionRevision++;
    closeEmailPanel();
    clearAdmin();
    clearGallery();
    for (const row of [...results, ...historyRows]) { row.deleted = true; row.request?.abort?.(); }
    results.splice(0);
    historyRows.splice(0);
    document.querySelector('#upload-history').replaceChildren();
    historyStorageError = '';
    document.querySelector('#history-status').textContent='';
    uploading = false;
    document.querySelector('#upload-results').replaceChildren();
    document.querySelector('#files').value='';
    document.querySelector('#upload-token').textContent='';
    document.querySelector('#total-progress').textContent='';
    if (account) restorePending();
  }
  csrf = value.csrf || '';
  initializing = !value.initialized;
  accountStatus.textContent = account ? `Signed in as ${account.username}. Status: ${account.status || 'active'}. Storage: ${account.used} / ${account.quota} bytes.${account.status === 'banned' ? ' New uploads are disabled.' : ''}` : initializing ? 'Create the only administrator to initialize this site.' : 'Sign in or create an account to upload images.';
  if (!account && !initializing && !emailAvailable) accountStatus.textContent = 'Sign in. New registration is paused until the administrator configures email.';
  accountStatus.className = account?.status === 'banned' ? 'error' : '';
  form.hidden = Boolean(account);
  if (registering && (initializing || account || !emailAvailable)) {
    registering = false;
    registration.reset();
    form.reset();
  }
  document.querySelector('#forgot-password').hidden = Boolean(account) || initializing || !emailAvailable;
  emailInput('settings').hidden = account?.status !== 'active' || !emailAvailable;
  if ((emailOpen === 'settings' && emailInput('settings').hidden) ||
      (emailOpen === 'recover' && document.querySelector('#forgot-password').hidden)) closeEmailPanel();
  document.querySelector('#deletion-export').hidden = Boolean(account) || initializing;
  renderAccountMode();
  for (const id of ['logout','token-controls','upload-section']) document.querySelector(`#${id}`).hidden = !account;
  const uploadBlocked = !account || account.status === 'banned' || String(account.quota) === '0';
  for (const id of ['files','upload']) document.querySelector(`#${id}`).disabled = uploadBlocked || uploading;
  document.querySelector('#logout').disabled = uploading;
  document.querySelector('#issue-token').disabled = !account;
  document.querySelector('#admin-section').hidden = !account?.admin;
  document.querySelector('#gallery-section').hidden = !account;
  document.querySelector('#gallery-all-label').hidden = !account?.admin;
  if (!account?.admin) document.querySelector('#gallery-all').checked = false;
}
function expireSession() {
  accountRequest++;
  applyAccount({initialized: !initializing});
  accountStatus.textContent = 'Your session has expired. Sign in again.';
}
async function refreshAccount() {
  if (!account || accountRefreshing || signingOut) return;
  accountRefreshing = true;
  try { await loadAccount(false); } catch { /* A network failure does not prove session revocation. */ }
  finally { accountRefreshing = false; }
}
setInterval(() => { if (!document.hidden && !receipts.flush()) refreshAccount(); }, 5000);
document.addEventListener('visibilitychange', () => {
  receipts.visibilityChanged();
  if (!document.hidden && !receipts.flush()) refreshAccount();
});
function renderAccountMode() {
  document.querySelector('#account-submit').textContent = initializing ? 'Create administrator' : registering ? (registration.hasChallenge ? 'Register' : 'Send verification code') : 'Sign in';
  document.querySelector('#account-mode').hidden = initializing || Boolean(account) || !emailAvailable;
  document.querySelector('#account-mode').textContent = registering ? 'Use an existing account' : 'Create an account';
  accountInput('password').autocomplete = initializing || registering ? 'new-password' : 'current-password';
  registrationFields();
}
document.querySelector('#account-mode').addEventListener('click', () => {
  registering = !registering;
  registration.reset();
  closeEmailPanel();
  form.reset();
  renderAccountMode();
});
function showLoginWarnings(value) {
  if (value.user?.admin && Array.isArray(value.resource_warnings) && value.resource_warnings.length) {
    alert(value.resource_warnings.map(warning => warning.message).join('\n'));
  }
}
form.addEventListener('submit', async event => {
  event.preventDefault();
  const button = document.querySelector('#account-submit');
  if (button.disabled) return;
  const {username, email, password, code} = Object.fromEntries(new FormData(form));
  if (registering && !registration.active) return registration.start('register', {username, email});
  async function signedIn(value) {
    form.reset();
    await loadAccount();
    showLoginWarnings(value);
  }
  if (registering) return registration.finish({code, password}, signedIn);
  button.disabled = true;
  try {
    await signedIn(await api(initializing ? 'initialize' : 'login', 'POST', {username, password}));
  } catch (error) { accountStatus.textContent = error.message; }
  finally { button.disabled = false; }
});
document.querySelector('#logout').addEventListener('click', async () => {
  const owner = account?.id;
  signingOut = true;
  savePending(); receipts.reset();
  sessionRevision++; accountRequest++; closeEmailPanel(); clearAdmin(); clearGallery();
  try { await api('logout', 'POST'); document.querySelector('#upload-token').textContent = ''; await loadAccount(); }
  catch (error) {
    await loadAccount().catch(() => {});
    if (account?.id === owner) {
      for (const row of [...historyRows, ...results]) receipts.watch(row);
    }
    accountStatus.textContent = error.message;
  } finally { signingOut = false; }
});
document.querySelector('#issue-token').addEventListener('click', async () => {if(!account)return;const revision=sessionRevision;try {const value=await api('upload-token','POST');if(revision===sessionRevision)document.querySelector('#upload-token').textContent=value.token;} catch(error) {if(revision===sessionRevision)accountStatus.textContent=error.message;}});
document.querySelector('#revoke-token').addEventListener('click', async () => {const revision=sessionRevision;try {await api('upload-token','DELETE');if(revision===sessionRevision)document.querySelector('#upload-token').textContent='Token revoked.';} catch(error) {if(revision===sessionRevision)accountStatus.textContent=error.message;}});
function clearAdmin() {
  usersRequest++;
  document.querySelector('#admin-section').hidden = true;
  document.querySelector('#admin-users').replaceChildren();
  document.querySelector('#admin-status').textContent = '';
}
async function loadUsers() {
  if (!account?.admin) return;
  const revision = sessionRevision;
  const request = ++usersRequest;
  const current = () => revision === sessionRevision && request === usersRequest && account?.admin;
  document.querySelector('#admin-status').textContent = 'Loading users...';
  try {
    const value = await api('admin/users');
    if (!current()) return;
    const rows = value.users.map(user => userRow(user, revision));
    document.querySelector('#admin-users').replaceChildren(...rows);
    document.querySelector('#admin-status').textContent = `${rows.length} users.`;
  } catch (error) {
    if (current()) document.querySelector('#admin-status').textContent = error.message;
  }
}
const quotaUnits = {B: 1n, KiB: 1024n, MiB: 1048576n, GiB: 1073741824n};
function quotaBytes(value, unit) {
  if (!/^(0|[1-9][0-9]*)([.][0-9]+)?$/.test(value)) return null;
  const [whole, fraction = ''] = value.split('.');
  const scale = 10n ** BigInt(fraction.length);
  const amount = BigInt(whole + fraction) * quotaUnits[unit];
  if (amount % scale !== 0n || amount / scale > 9223372036854775807n) return null;
  return String(amount / scale);
}
function quotaValue(bytes, unit) {
  const divisor = quotaUnits[unit];
  const whole = BigInt(bytes) / divisor;
  let remainder = BigInt(bytes) % divisor;
  let fraction = '';
  while (remainder) {
    remainder *= 10n;
    fraction += String(remainder / divisor);
    remainder %= divisor;
  }
  return String(whole) + (fraction ? `.${fraction}` : '');
}
function userRow(user, revision) {
  const row = document.createElement('li');
  const summary = document.createElement('p');
  summary.textContent = `${user.username} — ${user.admin ? 'administrator' : 'user'}, ${user.status}, storage ${user.used} / ${user.quota} bytes.`;
  row.append(summary);
  if (user.admin) return row;
  const current = () => revision === sessionRevision && account?.admin;
  async function update(button, suffix, method, data) {
    if (!current()) return;
    button.disabled = true;
    try {
      const value = await api(`admin/users/${user.id}${suffix}`, method, data);
      if (!current()) return;
      await loadUsers();
      let message = 'Account updated.';
      if (suffix) message = 'Password reset. Share the new password outside Pebril.';
      if (value.email_sent === true) message = 'Password reset and emailed to the verified primary address.';
      if (value.email_sent === false) message = 'Password reset. Delivery failed. Share the new password outside Pebril.';
      if (current()) document.querySelector('#admin-status').textContent = `${user.username}: ${message}`;
    } catch (error) {
      if (current()) document.querySelector('#admin-status').textContent = error.message;
    } finally { button.disabled = false; }
  }
  const lifecycle = document.createElement('button');
  lifecycle.type = 'button';
  const deleted = user.status === 'deleted';
  lifecycle.textContent = deleted ? 'Restore account' : 'Delete account';
  lifecycle.addEventListener('click', async () => {
    if (!current()) return;
    if (!deleted && !confirm('Delete this account? Uploads and existing permissions will be revoked. The account can be restored for 72 hours.')) return;
    lifecycle.disabled = true;
    try {
      const route = `users/${user.id}/account`;
      await api(deleted ? route + '/restore' : route, deleted ? 'POST' : 'DELETE');
      if (current()) await loadUsers();
    } catch (error) {
      if (current()) document.querySelector('#admin-status').textContent = error.message;
    } finally { lifecycle.disabled = false; }
  });
  if (deleted) {
    row.append(lifecycle);
    return row;
  }
  if (user.status === 'expiring') return row;
  const status = document.createElement('button');
  status.type = 'button';
  status.textContent = user.status === 'banned' ? 'Unban user' : 'Ban user';
  status.addEventListener('click', () => update(status, '', 'PATCH', {status: user.status === 'banned' ? 'active' : 'banned'}));
  row.append(status);
  const quotaForm = document.createElement('form');
  const quotaLabel = document.createElement('label');
  quotaLabel.textContent = 'Storage quota ';
  const quota = document.createElement('input');
  let unit = Object.keys(quotaUnits).reverse().find(name => BigInt(user.quota) >= quotaUnits[name]) || 'B';
  quota.type = 'text'; quota.inputMode = 'decimal'; quota.pattern = '(0|[1-9][0-9]*)([.][0-9]+)?'; quota.maxLength = 64; quota.required = true; quota.value = quotaValue(user.quota, unit);
  quotaLabel.append(quota);
  const unitLabel = document.createElement('label'); unitLabel.textContent = 'Unit ';
  const units = document.createElement('select');
  for (const name of Object.keys(quotaUnits)) {
    const option = document.createElement('option'); option.value = name; option.textContent = name; units.append(option);
  }
  units.value = unit; unitLabel.append(units);
  const quotaError = () => { document.querySelector('#admin-status').textContent = 'Quota must convert exactly to whole bytes from 0 to 9223372036854775807. No rounding is applied.'; };
  units.addEventListener('change', () => {
    const bytes = quotaBytes(quota.value, unit);
    if (bytes === null) { units.value = unit; quotaError(); return; }
    unit = units.value; quota.value = quotaValue(bytes, unit);
  });
  const saveQuota = document.createElement('button');
  saveQuota.type = 'submit'; saveQuota.textContent = 'Save quota';
  quotaForm.append(quotaLabel, unitLabel, saveQuota);
  quotaForm.addEventListener('submit', event => {
    event.preventDefault();
    if (!current()) return;
    const value = quotaBytes(quota.value, unit);
    if (value === null) { quotaError(); return; }
    return update(saveQuota, '', 'PATCH', {quota: value});
  });
  row.append(quotaForm);
  const passwordForm = document.createElement('form');
  const passwordLabel = document.createElement('label');
  passwordLabel.textContent = 'New password ';
  const password = document.createElement('input');
  password.type = 'password'; password.autocomplete = 'new-password'; password.maxLength = 72; password.required = true;
  passwordLabel.append(password);
  const confirmLabel = document.createElement('label');
  confirmLabel.textContent = 'Confirm new password ';
  const confirmation = document.createElement('input');
  confirmation.type = 'password'; confirmation.autocomplete = 'new-password'; confirmation.maxLength = 72; confirmation.required = true;
  confirmLabel.append(confirmation);
  const reset = document.createElement('button');
  reset.type = 'submit'; reset.textContent = 'Reset password';
  const sendMailLabel = document.createElement('label');
  const sendMail = document.createElement('input');
  sendMail.type = 'checkbox';
  sendMailLabel.hidden = !emailAvailable;
  sendMail.disabled = !emailAvailable;
  sendMailLabel.append(sendMail, ' Email the new password to the verified primary address');
  passwordForm.append(passwordLabel, confirmLabel, reset, sendMailLabel);
  passwordForm.addEventListener('submit', event => {
    event.preventDefault();
    if (!current()) { passwordForm.reset(); return; }
    const value = password.value;
    const matches = value !== '' && value === confirmation.value;
    const sendEmail = emailAvailable && sendMail.checked;
    passwordForm.reset();
    if (!matches) {
      document.querySelector('#admin-status').textContent = 'Enter and confirm the same new password.';
      return;
    }
    return update(reset, '/password', 'POST', sendEmail ? {password: value, send_email: true} : {password: value});
  });
  row.append(passwordForm, lifecycle);
  return row;
}
document.querySelector('#refresh-users').addEventListener('click', loadUsers);
function uploadFile(file, row) {
  return new Promise((resolve, reject) => {
    const revision = sessionRevision;
    const request = new XMLHttpRequest();
    row.request = request;
    request.open('POST', '/api/v1/uploads');
    request.setRequestHeader('X-CSRF-Token', csrf);
    request.upload.onprogress = event => {
      if (!row.deleted && revision === sessionRevision && event.lengthComputable) {
        row.progress.value = Math.min(99, Math.floor(100 * event.loaded / event.total));
        row.status.textContent = `Sent ${event.loaded}/${event.total} request bytes; final image pending.`;
      }
    };
    request.onload = () => {
      row.request = null;
      if (request.status === 401 && revision === sessionRevision) {
        expireSession(); reject(new Error('Your session has expired. Sign in again.')); return;
      }
      try {
        const value = JSON.parse(request.responseText);
        if (request.status >= 200 && request.status < 300) resolve(value);
        else reject(Object.assign(new Error(value.error || 'Upload failed'), {code: value.code, status: request.status}));
      } catch {
        reject(new Error('Upload response unavailable. Check the gallery before uploading again; the server may already have received this file.'));
      }
    };
    request.onerror = request.onabort = () => {
      row.request = null;
      reject(new Error('Network failure; upload outcome is unknown. Check the gallery before uploading again; another upload creates another record.'));
    };
    const body = new FormData(); body.append('file', file); request.send(body);
  });
}
function updateTotal() {
  const completed = results.filter(row => imageState(row.image).ready).length;
  const failed = results.filter(row => row.failed).length;
  document.querySelector('#total-progress').textContent = `Completed: ${completed}/${results.length}. Failed: ${failed}.`;
  const remaining = historyRows.filter(row => !row.forgotten && !imageState(row.image).ready).length;
  document.querySelector('#history-status').textContent = historyStorageError || (remaining ? `${remaining} restored records. File contents are not stored. Check the gallery for server results before uploading again.` : '');
}
function historyKey() { return `${Date.now()}-${Math.random().toString(36).slice(2)}`; }
function storedHistory() {
  const value = JSON.parse(localStorage.getItem(`pebril-upload-failures-${account.id}`) || '[]');
  if (!Array.isArray(value)) throw new Error('Invalid local history');
  return value.filter(record => record && typeof record.name === 'string');
}
function savePending() {
  if (!account) return;
  try {
    let records;
    try { records = storedHistory(); } catch (error) {
      // A damaged JSON value can be replaced; denied storage must still surface below.
      if (error instanceof SyntaxError || error.message === 'Invalid local history') records = [];
      else throw error;
    }
    const byKey = new Map(records.map(record => [record.key, record]));
    const saved = [];
    let changed = false;
    for (const row of [...historyRows, ...results]) {
      const prior = byKey.get(row.key);
      if (row.persisted && !prior) row.forgotten = true;
      if (row.forgotten || imageState(row.image).ready) {
        if (byKey.delete(row.key)) changed = true;
        continue;
      }
      const id = row.image?.id || prior?.id || null;
      if (prior && id === prior.id) continue;
      byKey.set(row.key, {key: row.key, name: row.name, size: row.size, lastModified: row.lastModified, id});
      changed = true;
      saved.push(row);
    }
    if (changed) localStorage.setItem(`pebril-upload-failures-${account.id}`, JSON.stringify([...byKey.values()]));
    for (const row of saved) row.persisted = true;
    historyStorageError = '';
  } catch { historyStorageError = 'Browser storage is unavailable; these records cannot be restored after leaving this page.'; }
}
function uploadRow(record, container) {
  const item = document.createElement('li');
  const name = document.createElement('span'); name.textContent = record.name;
  const status = document.createElement('p'); status.textContent = '0% pending upload';
  const progress = document.createElement('progress'); progress.max = 100; progress.value = 0;
  progress.setAttribute('aria-label', `Upload progress for ${record.name}`);
  const retry = document.createElement('div'); retry.hidden = true;
  item.append(name, status, progress, retry); container.append(item);
  return {...record, key: record.key || historyKey(), item, status, progress, retry};
}
function restorePending() {
  let records;
  try {
    records = storedHistory();
    if (records.some(record => typeof record.key !== 'string' || !record.key)) {
      records = records.map(record => ({...record, key: typeof record.key === 'string' && record.key ? record.key : historyKey()}));
      localStorage.setItem(`pebril-upload-failures-${account.id}`, JSON.stringify(records));
    }
  } catch { historyStorageError = 'Local history is unavailable or damaged. Check the gallery for server results.'; updateTotal(); return; }
  for (const record of records) {
    if (!record || typeof record.name !== 'string') continue;
    const row = uploadRow({key: record.key, persisted: true, name: record.name,
      size: Number.isSafeInteger(record.size) && record.size >= 0 ? record.size : undefined,
      lastModified: Number.isSafeInteger(record.lastModified) && record.lastModified >= 0 ? record.lastModified : undefined}, document.querySelector('#upload-history'));
    historyRows.push(row);
    if (typeof record.id === 'string' && record.id) {
      row.image = {id: record.id, state: 'checking'};
      row.progress.removeAttribute('value'); row.status.textContent = 'Checking the server record...';
      receipts.watch(row);
    } else {
      row.failed = true; row.progress.hidden = true;
      row.status.textContent = 'Incomplete or unconfirmed upload. Check the gallery first; selecting the original file starts another upload from zero.';
      offerReceptionRetry(row);
    }
  }
  updateTotal();
}
function offerReceptionRetry(row) {
  if (!row.retry) return;
  row.retry.hidden = false;
  const image = row.image;
  const label = document.createElement('label'); label.textContent = 'Select the original file again ';
  const input = document.createElement('input'); input.type = 'file'; label.append(input);
  const button = document.createElement('button'); button.type = 'button'; button.textContent = 'Retry upload from zero';
  const message = document.createElement('p');
  button.addEventListener('click', async () => {
    if (row.deleted || row.retry.hidden || row.image !== image || !account) return;
    if (uploading) { message.textContent = 'Wait for the current upload batch to finish.'; return; }
    const file = input.files[0];
    if (!file || file.name !== row.name || (row.size !== undefined && file.size !== row.size) || (row.lastModified !== undefined && file.lastModified !== row.lastModified)) {
      message.textContent = 'Select the original file with the same name, size and modification time.'; return;
    }
    if (row.forgotten) { row.key = historyKey(); row.persisted = false; }
    row.file = file; row.image = null; row.failed = false; row.forgotten = false;
    await sendRows([row]);
  });
  row.retry.replaceChildren(label, button, message);
}
async function sendRows(rows) {
  const revision = sessionRevision;
  uploading = true; applyAccount({user: account, csrf, initialized: true});
  savePending(); updateTotal();
  try {
    for (const row of rows) {
      if (revision !== sessionRevision || row.deleted) break;
      row.retry.hidden = true; row.progress.hidden = false; row.progress.value = 0; row.status.textContent = '0% pending upload';
      while (revision === sessionRevision && !row.deleted) {
        try {
          if (account.status === 'banned' || String(account.quota) === '0') throw new Error('New uploads are disabled for this account.');
          const image = await uploadFile(row.file, row);
          if (revision !== sessionRevision || row.deleted) break;
          acceptReceipt(row, image);
          break;
        } catch (error) {
          if (revision !== sessionRevision || row.deleted) break;
          if (error.status === 429 && ['upload_capacity', 'resource_cooldown'].includes(error.code)) {
            row.progress.value = 0;
            row.status.textContent = error.code === 'upload_capacity' ? 'Waiting for an upload task slot...' : 'Waiting for processing resources to recover...';
            await new Promise(resolve => setTimeout(resolve, 1000));
            continue;
          }
          row.failed = true; row.progress.hidden = true; row.status.textContent = error.message; offerReceptionRetry(row); break;
        }
      }
      if (revision !== sessionRevision) break;
      row.file = null; updateTotal();
    }
  } finally {
    if (revision === sessionRevision) {
      uploading = false; document.querySelector('#files').value = '';
      applyAccount({user: account, csrf, initialized: true});
      await loadAccount().catch(() => {});
    }
  }
}
document.querySelector('#clear-upload-history').addEventListener('click', () => {
  if (!account) return;
  for (const row of [...historyRows, ...results]) row.forgotten = true;
  for (const row of historyRows) { row.deleted = true; receipts.stop(row); }
  historyRows.splice(0); document.querySelector('#upload-history').replaceChildren();
  try { localStorage.setItem(`pebril-upload-failures-${account.id}`, '[]'); historyStorageError = ''; }
  catch { historyStorageError = 'Browser storage is unavailable; local history could not be cleared.'; }
  updateTotal();
});
document.querySelector('#upload').addEventListener('click', async () => {
  if (!account || uploading || account.status === 'banned' || String(account.quota) === '0') return;
  const files = Array.from(document.querySelector('#files').files); if (!files.length) return;
  const rows = files.map(file => uploadRow({name: file.name, size: file.size, lastModified: file.lastModified, file}, document.querySelector('#upload-results')));
  results.push(...rows);
  await sendRows(rows);
});
async function copyLinks(markdown) {
  const text = [...historyRows, ...results].map(row => imageState(row.image).link).filter(Boolean).map(link => {
    const url = new URL(link, location.href).href;
    return markdown ? `![](${url})` : url;
  }).join('\n');
  try {await navigator.clipboard.writeText(text);} catch {document.querySelector('#total-progress').textContent='Clipboard unavailable. Copy the displayed links manually.';}
}
document.querySelector('#copy-urls').addEventListener('click',()=>copyLinks(false));
document.querySelector('#copy-markdown').addEventListener('click',()=>copyLinks(true));
loadAccount().catch(error => {accountStatus.textContent=error.message;});

function imageState(image) {
  const completed = image?.state === 'completed';
  const failed = image?.state === 'failed';
  const cancelled = image?.state === 'cancelled';
  const retrying = image?.state === 'retry_wait';
  const ready = completed && !image.temporary && Boolean(image.url);
  const temporary = !completed && !cancelled && image?.temporary;
  return {
    ready, failed, cancelled, retrying,
    nextRetryAt: retrying && Number.isFinite(image.next_retry_at) ? image.next_retry_at : 0,
    incomplete: completed && !ready,
    pending: !completed && !failed && !cancelled,
    link: ready || temporary ? image.url : ''
  };
}
function acceptReceipt(row, image) {
  row.image = image;
  renderImage(row);
  receipts.watch(row);
}
function currentReceipt(row, image, revision) {
  return !row.deleted && revision === sessionRevision && row.image === image;
}
function offerConversionRetry(row) {
  const image = row.image;
  const button = document.createElement('button');
  button.type = 'button';
  button.textContent = 'Retry conversion';
  button.addEventListener('click', async () => {
    if (button.disabled || row.deleted || row.image !== image || !account) return;
    const revision = sessionRevision;
    button.disabled = true;
    try {
      const updated = await api(`uploads/${image.id}/retry`, 'POST');
      if (!currentReceipt(row, image, revision)) return;
      if (updated.id !== image.id) throw new Error('Unexpected upload record.');
      acceptReceipt(row, updated);
    } catch (error) {
      if (currentReceipt(row, image, revision)) row.status.append(` Retry rejected: ${error.message}`);
    } finally { button.disabled = false; }
  });
  row.status.append(' ', button);
}
function renderImage(row, persist = true) {
  if (row.deleted) return;
  const image = row.image;
  const state = imageState(image);
  const stopped = state.failed || state.cancelled || state.incomplete;
  row.failed = stopped || state.retrying;
  row.progress.hidden = stopped;
  if (row.retry) row.retry.hidden = true;
  if (state.ready) {
    row.progress.value=100;
    const link=document.createElement('a');link.href=image.url;link.textContent=new URL(image.url,location.href).href;link.target='_blank';link.rel='noopener';
    row.status.replaceChildren('100% ready: ',link);
  } else {
    row.progress.removeAttribute('value');
    if (state.cancelled) row.status.textContent = image.error || 'This upload was cancelled.';
    else if (state.incomplete) row.status.textContent = 'Incomplete response. The final link is missing. Check the gallery.';
    else if (state.failed) row.status.textContent = image.error || 'Upload failed.';
    else if (state.retrying) {
      const next = new Date(state.nextRetryAt);
      const when = state.nextRetryAt && Number.isFinite(next.getTime()) ? ' at ' + next.toISOString() : '';
      row.status.textContent = `${image.error || 'Conversion failed.'} Automatic retry pending${when}.`;
    } else row.status.textContent = image.error || `Processing: ${image.state}.`;
    if (state.link) {
      const link=document.createElement('a');link.href=image.url;link.textContent='Temporary original link';link.target='_blank';link.rel='noopener';row.status.append(' ',link);
    }
    if (state.failed && !image.retryable) offerReceptionRetry(row);
    if (state.failed && image.retryable) offerConversionRetry(row);
  }
  if (persist) savePending();
  updateTotal();
}
// Receipt requests share a bounded queue. File submissions remain strictly serial.
function receiptQueue() {
  const jobs = new Map();
  const ready = new Set();
  const limit = 6;
  let active = 0;
  let pendingWrite = false;
  let pendingRefresh = false;

  function current(job) {
    return jobs.get(job.row) === job && account?.id === job.owner &&
      currentReceipt(job.row, job.image, job.revision);
  }
  function stop(row) {
    const job = jobs.get(row);
    if (!job) return;
    jobs.delete(row);
    ready.delete(job);
    if (job.timer !== undefined) clearTimeout(job.timer);
    job.cancel?.();
  }
  function reset() {
    for (const row of jobs.keys()) stop(row);
    pendingWrite = pendingRefresh = false;
  }
  function schedule(job, returning = false) {
    if (document.hidden) return;
    const {nextRetryAt} = imageState(job.image);
    const delay = Math.max(returning ? 0 : job.delay, nextRetryAt - Date.now());
    job.timer = setTimeout(() => {
      job.timer = undefined;
      if (!current(job)) return;
      if (nextRetryAt > Date.now()) return schedule(job, true);
      ready.add(job);
      drain();
    }, Math.min(0x7fffffff, delay));
  }
  function watch(row) {
    stop(row);
    if (!row.image || !imageState(row.image).pending) return;
    const job = {row, owner: account.id, revision: sessionRevision, image: row.image, delay: 1000};
    jobs.set(row, job);
    schedule(job);
  }
  function visibilityChanged() {
    ready.clear();
    for (const job of jobs.values()) {
      if (job.cancel) continue;
      if (job.timer !== undefined) clearTimeout(job.timer);
      job.timer = undefined;
      schedule(job, true);
    }
  }
  function flush(refresh = true) {
    if (pendingWrite) {
      pendingWrite = false;
      savePending();
      updateTotal();
    }
    if (!refresh || !pendingRefresh || document.hidden || signingOut) return false;
    pendingRefresh = false;
    loadAccount().catch(() => {});
    return true;
  }
  function drain() {
    while (!document.hidden && ready.size && active < limit) {
      const job = ready.values().next().value;
      ready.delete(job);
      if (current(job)) check(job);
    }
    // Persist a burst together. Refresh lists when all rows finish, or on
    // the next account check if other receipts are still outstanding.
    if (!active) flush(!jobs.size);
  }
  async function check(job) {
    const {row, image} = job;
    active++;
    const controller = new AbortController();
    // Free the slot on timeout or session change even if the transport
    // delays cancellation. A late reply must never update this row.
    const cancelled = new Promise((_, reject) => {
      job.cancel = () => {
        reject(new Error('Status check timed out. Retrying.'));
        controller.abort();
      };
    });
    const deadline = setTimeout(job.cancel, 30000);
    try {
      const request = api(`uploads/${image.id}`, 'GET', undefined, controller.signal);
      const updated = await Promise.race([request, cancelled]);
      if (!current(job)) return;
      if (updated.id !== image.id) throw new Error('Unexpected upload record.');
      job.delay = updated.state === 'queued' ? Math.min(8000, job.delay * 2) : 1000;
      row.image = job.image = updated;
      renderImage(row, false);
      if (!imageState(updated).pending) {
        jobs.delete(row);
        pendingWrite = pendingRefresh = true;
      }
    } catch (error) {
      if (!current(job)) return;
      row.status.textContent = `Cannot refresh processing result: ${error.message}`;
      if ([403, 404].includes(error.status)) {
        jobs.delete(row);
        row.failed = true; row.progress.hidden = true;
        offerReceptionRetry(row); updateTotal();
      }
    } finally {
      clearTimeout(deadline);
      job.cancel = null;
      active--;
      if (current(job)) schedule(job);
      drain();
    }
  }
  return {watch, stop, reset, visibilityChanged, flush};
}

function resetGalleryPages() {
  galleryOffset = 0;
  galleryCursors = [null];
  galleryNext = null;
}
function clearGalleryKey() {
  if (galleryRevealedKey) galleryRevealedKey.textContent = '';
  galleryRevealedKey = null;
}
globalThis.addEventListener?.('pagehide', clearGalleryKey);

function clearGalleryTools() {
  galleryToolsRequest++;
  document.querySelector('#gallery-tools').replaceChildren();
  document.querySelector('#gallery-tools-status').textContent = '';
}
function clearGallery() {
  galleryRequest++;
  detailRequest++;
  clearGalleryKey();
  resetGalleryPages();
  galleryFilter = '';
  document.querySelector('#gallery-filter-tags').value = '';
  document.querySelector('#gallery-tag-mode').value = 'all';
  document.querySelector('#gallery-filter-day').value = '';
  clearGalleryTools();
  document.querySelector('#gallery-section').hidden = true;
  document.querySelector('#gallery-all').checked = false;
  document.querySelector('#gallery-images').replaceChildren();
  galleryDetail.replaceChildren();
  document.querySelector('#gallery-status').textContent = '';
  document.querySelector('#gallery-previous').disabled = true;
  document.querySelector('#gallery-next').disabled = true;
}
async function loadGallery() {
  if (!account || document.querySelector('#gallery-section').hidden) return;
  const revision = sessionRevision;
  const request = ++galleryRequest;
  const current = () => revision === sessionRevision && request === galleryRequest && account;
  detailRequest++;
  clearGalleryKey();
  document.querySelector('#gallery-images').replaceChildren();
  galleryDetail.replaceChildren();
  document.querySelector('#gallery-status').textContent = 'Loading images...';
  document.querySelector('#gallery-previous').disabled = true;
  document.querySelector('#gallery-next').disabled = true;
  const all = account.admin && document.querySelector('#gallery-all').checked;
  try {
    const cursor = galleryCursors[galleryOffset / galleryLimit];
    const scope = all ? '&scope=all' : '';
    const query = galleryFilter ? galleryFilter + (cursor ? `&before=${encodeURIComponent(cursor)}` : '') : `&offset=${galleryOffset}`;
    const value = await api(`images?limit=${galleryLimit}${query}${scope}`);
    if (!current()) return;
    if (galleryOffset && !value.images.length) {
      galleryOffset = galleryFilter ? galleryOffset - galleryLimit : Math.max(0, Math.floor((value.total - 1) / galleryLimit) * galleryLimit);
      return loadGallery();
    }
    galleryNext = value.next || null;
    document.querySelector('#gallery-images').replaceChildren(...value.images.map(image => {
      const row = document.createElement('li');
      const summary = document.createElement('p');
      summary.textContent = `${image.id} — ${image.state}, ${image.format || 'format pending'}, ${image.storage_bytes} stored bytes, uploaded ${new Date(image.created_at).toISOString()}.${all ? ` Owner: ${image.owner_id}.` : ''}`;
      const inspect = document.createElement('button');
      inspect.type = 'button'; inspect.textContent = 'View image details';
      inspect.addEventListener('click', () => { if (current()) return inspectImage(image.id, current, row); });
      row.append(summary, inspect);
      return row;
    }));
    document.querySelector('#gallery-status').textContent = value.total ? `Images ${galleryOffset + 1}–${galleryOffset + value.images.length} of ${value.total}.` : 'No images.';
    document.querySelector('#gallery-previous').disabled = galleryOffset === 0;
    document.querySelector('#gallery-next').disabled = galleryFilter ? !galleryNext : galleryOffset + galleryLimit >= value.total;
  } catch (error) {
    if (current()) document.querySelector('#gallery-status').textContent = error.message;
  }
}
async function inspectImage(id, listCurrent, row, showControls = false) {
  const revision = sessionRevision;
  const request = ++detailRequest;
  clearGalleryKey();
  const current = () => listCurrent() && request === detailRequest;
  const detail = galleryDetail;
  row.append(detail);
  detail.textContent = 'Loading image details...';
  try {
    const image = await api(`images/${encodeURIComponent(id)}`);
    if (!current()) return;
    const title = document.createElement('h3'); title.textContent = `Image ${image.id}`;
    const summary = document.createElement('p');
    summary.textContent = `Owner: ${image.owner_id}. State: ${image.state}. Format: ${image.format || 'pending'}. Dimensions: ${image.width || 0} × ${image.height || 0}. Frames: ${image.frames || 0}. Stored bytes: ${image.storage_bytes}. Uploaded: ${new Date(image.created_at).toISOString()}.${image.error ? ` Error: ${image.error}` : ''}`;
    const files = document.createElement('ul');
    for (const file of image.files) {
      const row = document.createElement('li');
      row.textContent = `${file.role}: ${file.format}, ${file.bytes} bytes, ${file.width} × ${file.height}, ${file.frames} frames.`;
      files.append(row);
    }
    detail.replaceChildren(title, summary, files);
    if (image.visibility !== 'private' && image.state === 'completed' && image.url) {
      const link = document.createElement('a'); link.href = image.url; link.textContent = 'Open public result'; link.target = '_blank'; link.rel = 'noopener'; detail.append(link);
    }
    if (image.visibility !== 'private' && image.cover_url) {
      const cover = document.createElement('a'); cover.href = image.cover_url; cover.textContent = 'Open cover'; detail.append(' ', cover);
    }
    if (image.original_available) {
      const original = document.createElement('a'); original.href = `/api/v1/images/${encodeURIComponent(id)}/original`; original.textContent = 'Download original'; detail.append(' ', original);
    }
    const remove = document.createElement('button'); remove.type = 'button'; remove.textContent = 'Delete image';
    remove.addEventListener('click', async () => {
      if (!current() || !confirm(`Delete image ${id} and its links? This cannot be undone.`)) return;
      remove.disabled = true;
      try {
        await api(`images/${encodeURIComponent(id)}`, 'DELETE');
        if (revision !== sessionRevision) return;
        for (const rows of [results, historyRows]) {
          for (let index = rows.length - 1; index >= 0; index--) {
            if (rows[index].image?.id === id) {
              rows[index].deleted = true;
              receipts.stop(rows[index]);
              rows.splice(index, 1);
            }
          }
        }
        document.querySelector('#upload-history').replaceChildren(...historyRows.map(row => row.item));
        document.querySelector('#upload-results').replaceChildren(...results.map(row => row.item));
        savePending(); updateTotal();
        if (!current()) return;
        await loadAccount();
      } catch (error) {
        if (current()) document.querySelector('#gallery-status').textContent = error.message;
      } finally { remove.disabled = false; }
    });
    detail.append(remove);
    const controls = document.createElement('div');
    const manage = galleryButton('Manage visibility and tags', async () => {
      manage.disabled = true;
      try {
        await loadImageControls(image, controls, current, () => inspectImage(id, listCurrent, row, true));
      } catch (error) {
        if (current()) controls.textContent = error.message;
      } finally {
        if (current()) manage.disabled = false;
      }
    });
    const management = document.createElement('div');
    management.append(manage, controls);
    detail.append(management);
    if (showControls) {
      await loadImageControls(image, controls, current, () => inspectImage(id, listCurrent, row, true));
    }
  } catch (error) {
    if (current()) detail.textContent = error.message;
  }
}
function galleryButton(label, handler) {
  const button = document.createElement('button');
  button.type = 'button';
  button.textContent = label;
  button.addEventListener('click', handler);
  return button;
}

function galleryText(text) {
  const output = document.createElement('p');
  output.textContent = text;
  return output;
}

function galleryAction(controls, status, current, action) {
  return async () => {
    if (!current() || controls.disabled) return;
    controls.disabled = true;
    status.textContent = '';
    try {
      await action();
    } catch (error) {
      if (current()) status.textContent = error.message;
    } finally {
      controls.disabled = false;
    }
  };
}

async function loadImageControls(image, panel, current, refresh) {
  if (!current()) return;
  clearGalleryKey();
  panel.textContent = 'Loading image controls...';
  const base = `images/${encodeURIComponent(image.id)}`;
  const [access, assigned] = await Promise.all([api(`${base}/visibility`), api(`${base}/tags`)]);
  if (!current()) return;
  const controls = document.createElement('fieldset');
  const status = galleryText('');
  status.setAttribute('role', 'status');
  const action = callback => galleryAction(controls, status, current, callback);
  const privateImage = access.visibility === 'private';
  const owner = image.owner_id === account.id;
  const nextVisibility = privateImage ? 'public' : 'private';
  const visibility = galleryButton(`Make ${nextVisibility}`, action(async () => {
    if (!confirm(`Make this image ${nextVisibility}?`)) return;
    await api(`${base}/visibility`, 'POST', {visibility: nextVisibility});
    if (current()) await refresh();
  }));
  controls.append(galleryText(`Visibility: ${access.visibility}`), visibility);
  if (privateImage) {
    const link = document.createElement('a');
    link.href = `/p/${encodeURIComponent(image.id)}`;
    link.textContent = 'Open private sharing page';
    link.target = '_blank';
    link.rel = 'noopener';
    controls.append(' ', link);
    if (owner) {
      const keyStatus = galleryText(access.key?.issued ? `Key expires ${new Date(access.key.expires_at).toISOString()}.` : 'No active key.');
      const revealed = galleryText('');
      const minutes = document.createElement('input');
      minutes.type = 'number'; minutes.min = '1'; minutes.max = '4320'; minutes.step = '1';
      const lifetime = document.createElement('label');
      lifetime.append('Key lifetime in minutes (optional) ', minutes);
      const revoke = galleryButton('Revoke key', action(async () => {
        if (!confirm('Revoke the key and end existing private visits?')) return;
        revealed.textContent = '';
        await api(`${base}/key`, 'DELETE');
        if (!current()) return;
        keyStatus.textContent = 'No active key.';
        issue.textContent = 'Create key';
        revoke.disabled = true;
      }));
      revoke.disabled = !access.key?.issued;
      const issue = galleryButton(access.key?.issued ? 'Rotate key' : 'Create key', action(async () => {
        if (minutes.value && (!Number.isInteger(Number(minutes.value)) || Number(minutes.value) < 1 || Number(minutes.value) > 4320)) {
          throw new Error('Enter a whole number from 1 to 4320 minutes.');
        }
        if (!revoke.disabled && !confirm('Rotate the key and end existing private visits?')) return;
        revealed.textContent = '';
        const created = await api(`${base}/key`, 'POST', minutes.value ? {lifetime_ms: Number(minutes.value) * 60000} : {});
        if (!current()) return;
        keyStatus.textContent = `Key expires ${new Date(created.expires_at).toISOString()}.`;
        galleryRevealedKey = revealed;
        revealed.textContent = `Copy this key now: ${created.key}`;
        issue.textContent = 'Rotate key';
        revoke.disabled = false;
      }));
      controls.append(keyStatus, lifetime, issue, revoke, revealed);
    }
  }
  const tags = document.createElement('ul');
  const renderTags = names => {
    tags.replaceChildren(...names.map(name => {
      const item = document.createElement('li');
      item.append(name, ' ', galleryButton('Remove tag', action(async () => {
        const value = await api(`${base}/tags`, 'DELETE', {name});
        if (current()) renderTags(value.tags);
      })));
      return item;
    }));
  };
  renderTags(assigned.tags);
  const input = document.createElement('input');
  const label = document.createElement('label');
  label.append('Tag name ', input);
  const add = galleryButton('Add tag', action(async () => {
    const name = input.value;
    if (!name) throw new Error('Enter a tag name.');
    const value = await api(`${base}/tags`, 'POST', {tags: [name]});
    if (!current()) return;
    input.value = '';
    renderTags(value.tags);
  }));
  controls.append(galleryText('Image tags'), tags, label, add, status);
  panel.replaceChildren(controls);
}

function galleryTagFilter() {
  const names = document.querySelector('#gallery-filter-tags').value.split(/\r?\n/).filter(name => !/^[ \t]*$/.test(name));
  const mode = document.querySelector('#gallery-tag-mode').value === 'any' ? 'any' : 'all';
  return names.length ? names.map(name => `&tag=${encodeURIComponent(name)}`).join('') + `&tags_mode=${mode}` : '';
}

function applyGalleryFilters(event) {
  event?.preventDefault();
  const day = document.querySelector('#gallery-filter-day').value;
  galleryFilter = galleryTagFilter();
  if (day) {
    const start = Date.parse(`${day}T00:00:00Z`);
    if (Number.isFinite(start)) galleryFilter += `&from=${start}&to=${start + 86400000}`;
  }
  resetGalleryPages();
  return loadGallery();
}

async function openGalleryTools(load) {
  if (!account) return;
  clearGalleryTools();
  const request = galleryToolsRequest;
  const revision = sessionRevision;
  const current = () => request === galleryToolsRequest && revision === sessionRevision && account;
  const panel = document.querySelector('#gallery-tools');
  const status = document.querySelector('#gallery-tools-status');
  const controls = document.createElement('fieldset');
  panel.append(controls);
  await galleryAction(controls, status, current, () => load(controls, status, current))();
}

function openTimeline() {
  return openGalleryTools(async (controls, status, current) => {
    status.textContent = 'Loading upload days...';
    const scope = account.admin && document.querySelector('#gallery-all').checked ? '&scope=all' : '';
    const query = (scope + galleryTagFilter()).slice(1);
    const result = await api(query ? `images/timeline?${query}` : 'images/timeline');
    if (!current()) return;
    status.textContent = result.buckets.length ? 'Upload days (UTC)' : 'No upload days match.';
    for (const bucket of result.buckets) {
      controls.append(galleryButton(`${bucket.day} (${bucket.count})`, () => {
        if (!current()) return;
        document.querySelector('#gallery-filter-day').value = bucket.day;
        return applyGalleryFilters();
      }));
    }
  });
}

function openTagLibrary() {
  return openGalleryTools(async (controls, status, current) => {
    status.textContent = 'Loading your tags...';
    const tags = await api('tags');
    if (!current()) return;
    status.textContent = 'My tag library';
    const names = document.createElement('ul');
    for (const tag of tags) {
      const item = document.createElement('li');
      item.append(`${tag.name} (${tag.count}) `, galleryButton('Delete tag', galleryAction(controls, status, current, async () => {
        if (!confirm(`Delete ${tag.name} from your library and images?`)) return;
        await api('tags', 'DELETE', {name: tag.name});
        if (current()) await Promise.all([openTagLibrary(), applyGalleryFilters()]);
      })));
      names.append(item);
    }
    const name = document.createElement('input');
    const label = document.createElement('label');
    label.append('Tag name ', name);
    const create = galleryButton('Create tag', galleryAction(controls, status, current, async () => {
      if (!name.value) throw new Error('Enter a tag name.');
      await api('tags', 'POST', {name: name.value});
      if (current()) await openTagLibrary();
    }));
    controls.append(names, label, create);
  });
}

document.querySelector('#gallery-filters').addEventListener('submit', applyGalleryFilters);
document.querySelector('#gallery-timeline').addEventListener('click', openTimeline);
document.querySelector('#gallery-tag-library').addEventListener('click', openTagLibrary);
document.querySelector('#refresh-gallery').addEventListener('click', loadGallery);
document.querySelector('#gallery-all').addEventListener('change', () => {
  clearGalleryTools();
  resetGalleryPages();
  return loadGallery();
});
document.querySelector('#gallery-previous').addEventListener('click', () => {
  galleryOffset = Math.max(0, galleryOffset - galleryLimit);
  return loadGallery();
});
document.querySelector('#gallery-next').addEventListener('click', () => {
  if (galleryFilter && !galleryNext) return;
  galleryOffset += galleryLimit;
  galleryCursors[galleryOffset / galleryLimit] = galleryNext;
  return loadGallery();
});
