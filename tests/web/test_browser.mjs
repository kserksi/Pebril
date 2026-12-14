// Real Chromium acceptance. Playwright is isolated test tooling, not a project dependency.
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import {spawn, spawnSync} from 'node:child_process';
import {once} from 'node:events';
import net from 'node:net';
import {createInterface} from 'node:readline';
import path from 'node:path';
import {randomBytes} from 'node:crypto';
import {fileURLToPath, pathToFileURL} from 'node:url';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const output = process.env.PEBRIL_TEST_OUTPUT || path.join(root, 'dist');
assert(process.env.PEBRIL_PLAYWRIGHT_MODULE, 'Set PEBRIL_PLAYWRIGHT_MODULE to the reviewed Playwright index.mjs');
const {chromium} = await import(pathToFileURL(process.env.PEBRIL_PLAYWRIGHT_MODULE).href);
const temporary = await fs.mkdtemp(path.join(root, '.build/browser-issues-'));
const reservation = net.createServer();
reservation.listen(0, '127.0.0.1'); await once(reservation, 'listening');
const port = reservation.address().port; await new Promise(resolve => reservation.close(resolve));
const origin = `http://127.0.0.1:${port}`;
const environment = Object.fromEntries(Object.entries(process.env).filter(([name]) => !name.startsWith('PEBRIL_')));
const credentials = () => ({username: randomBytes(8).toString('hex'), password: randomBytes(24).toString('base64url')});
const administrator = credentials(), member = credentials();
const pageErrors = [];
let service, browser, smtp, smtpOutput;
const nextSMTP = async () => {
  const line = await smtpOutput.next();
  assert.equal(line.done, false, 'The SMTP fixture exited unexpectedly');
  return JSON.parse(line.value);
};
const verificationCode = async address => {
  smtp.stdin.write('\n');
  const message = await nextSMTP();
  assert(message.address === address, 'Unexpected verification recipient');
  const code = message.content.match(/\b[0-9]{6}\b/);
  assert(code, 'Verification email must carry a six-digit code');
  return code[0];
};
let serviceLog = '';
const formEvent = async (page, endpoint, action) => {
  const oldRow = endpoint.startsWith('/api/v1/admin/users/') ? await page.locator('#admin-users > li').last().elementHandle() : null;
  const pending = page.waitForResponse(response => response.url() === origin + endpoint && response.request().method() !== 'GET');
  await action();
  const result = await (await pending).json();
  if (oldRow) { await page.waitForFunction(node => !node.isConnected, oldRow); await oldRow.dispose(); }
  return result;
};
const authenticate = async (page, mode, value, success = true) => {
  await page.goto(origin);
  await page.locator('#account-submit').waitFor({state: 'visible'});
  await page.waitForFunction(label => document.querySelector('#account-submit').textContent === label, mode === 'initialize' ? 'Create administrator' : 'Sign in');
  if (mode === 'register') await page.locator('#account-mode').click();
  await page.locator('input[name="username"]').fill(value.username);
  await page.locator('input[name="password"]').fill(value.password);
  if (mode === 'register') {
    const address = value.username + '@example.test';
    await page.locator('input[name="email"]').fill(address);
    const result = await formEvent(page, '/api/v1/email/register/start', () => page.locator('#account-submit').click());
    assert.equal(typeof result.challenge, 'string');
    await page.locator('input[name="code"]').fill(await verificationCode(address));
    assert(await page.locator('#register-resend').isDisabled());
  }
  const result = await formEvent(page, `/api/v1/${mode}`, () => page.locator('#account-submit').click());
  if (success) await page.locator('#account-form').waitFor({state: 'hidden'});
  else await page.waitForFunction(message => document.querySelector('#account-status').textContent === message, result.error);
  return result;
};
const wait = async (page, predicate, argument) => page.waitForFunction(predicate, argument, {timeout: 10000});
async function primaryPasswordAndRecovery() {
  const person = credentials();
  const primary = person.username + '@example.test';
  const context = await browser.newContext();
  const other = await browser.newContext();
  const page = await context.newPage();
  page.on('pageerror', error => pageErrors.push(error.message));
  const account = (await authenticate(page, 'register', person)).user;
  assert.equal((await other.request.post(origin + '/api/v1/login', {headers: {Origin: origin}, data: person})).status(), 200);
  const {token} = await formEvent(page, '/api/v1/upload-token', () => page.locator('#issue-token').click());
  assert(token);
  await page.locator('#email-settings').click();
  await page.locator('#email-addresses > li').first().waitFor();
  assert.equal(await page.locator('#email-operation').inputValue(), 'password');
  assert.equal(await page.locator('#email-use-auxiliary').isChecked(), false);
  const submit = () => page.locator('#email-submit').click();
  const start = await formEvent(page, '/api/v1/email/password/start', submit);
  assert(start.challenge && start.second_code === false);
  const code = await verificationCode(primary);
  const replacement = credentials().password;
  assert(await page.locator('#email-resend').isDisabled());
  await page.locator('#email-code').fill((code[0] === '0' ? '1' : '0') + code.slice(1));
  await page.locator('#email-password').fill(replacement);
  assert((await formEvent(page, '/api/v1/email/password/finish', submit)).error);
  await page.locator('#email-code').fill(code);
  assert.equal((await formEvent(page, '/api/v1/email/password/finish', submit)).password_changed, true);
  await page.locator('#account-form').waitFor({state: 'visible'});
  for (const client of [context, other]) {
    assert(!(await (await client.request.get(origin + '/api/v1/account')).json()).user);
  }
  const denied = await other.request.post(origin + '/api/v1/uploads', {
    headers: {Authorization: 'Bearer ' + token},
    multipart: {file: {name: 'revoked.gif', mimeType: 'image/gif', buffer: Buffer.from('GIF89a')}}
  });
  assert.equal(denied.status(), 401);
  assert((await authenticate(page, 'login', person, false)).error);
  assert.equal((await authenticate(page, 'login', {...person, password: replacement})).user.id, account.id);
  await page.locator('#logout').click();
  await page.locator('#account-form').waitFor({state: 'visible'});

  // Advance only the client clock. The service must throttle the early resend
  // and the user must still be able to submit the original recovery code.
  await page.clock.install();
  await page.locator('#forgot-password').click();
  await page.locator('#email-username').fill(person.username);
  await page.locator('#email-address').fill(primary);
  await formEvent(page, '/api/v1/email/recover/start', submit);
  await page.locator('#email-code').fill(await verificationCode(primary));
  const recovered = credentials().password;
  await page.locator('#email-password').fill(recovered);
  await page.clock.fastForward(61000);
  const throttled = page.waitForResponse(r => r.url() === origin + '/api/v1/email/recover/start');
  await page.locator('#email-resend').click();
  assert.equal((await throttled).status(), 429);
  assert.equal((await formEvent(page, '/api/v1/email/recover/finish', submit)).verified, true);
  assert.equal((await authenticate(page, 'login', {...person, password: recovered})).user.id, account.id);
  await context.close();
  await other.close();
}

async function queueForDeletion(page, storageKey) {
  // Hold the only conversion slot in this disposable deployment. Admission,
  // history, deletion, cancellation and restore still go through the service.
  const worker = path.join(temporary, 'bin/pebril-image-worker');
  await fs.rename(worker, worker + '.real');
  await fs.writeFile(worker, '#!/bin/sh\nexec sleep 90\n', {mode: 0o700});
  const png = spawnSync('python3', ['-B', '-c', 'import sys; from test_uploads import png; sys.stdout.buffer.write(png())'],
    {cwd: path.join(root, 'tests/integration')});
  assert.equal(png.status, 0);
  await page.locator('#files').setInputFiles(['first.png', 'second.png'].map(name => ({
    name, mimeType: 'image/png', buffer: png.stdout
  })));
  await page.locator('#upload').click();
  await wait(page, key => {
    const records = JSON.parse(localStorage.getItem(key) || '[]');
    const results = document.querySelector('#upload-results').textContent;
    return records.length === 2 && records.every(record => record.id) &&
      results.includes('processing') && results.includes('queued');
  }, storageKey);
  const ids = await page.evaluate(key => JSON.parse(localStorage.getItem(key)).map(record => record.id), storageKey);
  await page.goto('about:blank');
  return ids;
}

async function verifyCancelledHistory(page, ids, password, memberID) {
  const paths = ids.map(id => origin + '/api/v1/uploads/' + id);
  const requests = [];
  page.on('request', request => { if (paths.includes(request.url())) requests.push(request.url()); });
  await page.clock.install();
  assert.equal((await authenticate(page, 'login', {...member, password})).user.id, memberID);
  const rows = page.locator('#upload-history > li');
  await rows.filter({hasText: /cancelled/i}).nth(1).waitFor();
  await page.clock.runFor(6500);
  assert.deepEqual(requests.sort(), paths.sort());
  assert.equal(await rows.locator('progress:visible, button:visible, a:visible').count(), 0);
  await page.locator('#clear-upload-history').click();
  assert.equal(await rows.count(), 0);
}

try {
  smtp = spawn('python3', ['-B', '-u', '-c', `
import json
import sys
from smtp_fixture import MailSink
with MailSink() as sink:
    print(json.dumps(sink.server_address[1]))
    for line in sys.stdin:
        message = sink.mail.get(timeout=5)
        print(json.dumps({"address": str(message["To"]), "content": message.get_content()}))
`], {cwd: path.join(root, 'tests/integration'), stdio: ['pipe', 'pipe', 'inherit']});
  smtpOutput = createInterface({input: smtp.stdout})[Symbol.asyncIterator]();
  const smtpPort = await nextSMTP();
  await fs.copyFile(path.join(output, 'pebril'), path.join(temporary, 'pebril'));
  await fs.chmod(path.join(temporary, 'pebril'), 0o755);
  await fs.cp(path.join(output, 'bin'), path.join(temporary, 'bin'), {recursive: true, verbatimSymlinks: true});
  if (process.env.PEBRIL_TEST_RUNTIME) await fs.copyFile(process.env.PEBRIL_TEST_RUNTIME, path.join(temporary, 'bin/libvips.so.42'));
  await fs.writeFile(path.join(temporary, '.env'), `PEBRIL_LISTEN=127.0.0.1:${port}\nPEBRIL_SMTP_ADDRESS=127.0.0.1:${smtpPort}\nPEBRIL_SMTP_MODE=loopback\nPEBRIL_SMTP_FROM=sender@example.test\n`);
  await fs.writeFile(path.join(temporary, 'config.json'), JSON.stringify({conversion_concurrency: 1}));
  service = spawn(path.join(temporary, 'pebril'), ['--allow-low-memory'], {cwd: '/', env: environment, stdio: ['ignore', 'pipe', 'pipe']});
  service.stdout.on('data', data => { serviceLog += data; }); service.stderr.on('data', data => { serviceLog += data; });
  let ready = false;
  for (let attempt = 0; attempt < 150; attempt++) {
    assert.equal(service.exitCode, null, 'Isolated test service exited before readiness');
    try { if ((await fetch(origin + '/healthz')).ok) { ready = true; break; } } catch {}
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  assert(ready, 'Isolated service readiness timeout');
  browser = await chromium.launch({headless: true});
  const adminContext = await browser.newContext(), memberContext = await browser.newContext(), secondaryContext = await browser.newContext();
  const admin = await adminContext.newPage(), secondary = await secondaryContext.newPage();
  let page = await memberContext.newPage();
  for (const candidate of [admin, page, secondary]) candidate.on('pageerror', error => pageErrors.push(error.message));
  // Freeze only the secondary page's timers, to deterministically test request-driven 401 handling.
  await secondary.clock.install(); await secondary.clock.pauseAt(new Date());
  await authenticate(admin, 'initialize', administrator);
  await admin.locator('#email-settings').click();
  await admin.getByText(/Bind a primary email/).waitFor();
  assert.equal(await admin.locator('#email-operation').inputValue(), 'bind-primary');
  await admin.locator('#email-close').click();
  await primaryPasswordAndRecovery();
  await authenticate(page, 'register', member);
  await authenticate(secondary, 'login', member);
  await admin.locator('#refresh-users').click();
  const row = admin.locator('#admin-users > li').filter({hasText: member.username});
  await row.waitFor();
  const quota = row.locator('input[type="text"]'), unit = row.locator('select');
  assert.equal(await quota.inputValue(), '1'); assert.equal(await unit.inputValue(), 'GiB');
  await quota.fill('1.5'); await unit.selectOption('MiB'); assert.equal(await quota.inputValue(), '1536');
  const quotaForm = row.locator('form').nth(0);
  let result = await formEvent(admin, `/api/v1/admin/users/${(await page.evaluate(async () => (await (await fetch('/api/v1/account')).json()).user.id))}`, () => quotaForm.getByRole('button', {name: 'Save quota'}).click());
  assert.equal(result.user.quota, '1610612736');
  const memberID = result.user.id, target = `/api/v1/admin/users/${memberID}`;
  await unit.selectOption('KiB'); await quota.fill('0.1');
  await quotaForm.getByRole('button', {name: 'Save quota'}).click();
  await wait(admin, () => document.querySelector('#admin-status').textContent.includes('No rounding'));
  assert.equal((await admin.evaluate(async () => (await (await fetch('/api/v1/admin/users')).json()).users)).find(user => user.id === memberID).quota, '1610612736');
  await quota.fill('0.0009765625');
  result = await formEvent(admin, target, () => quotaForm.getByRole('button', {name: 'Save quota'}).click()); assert.equal(result.user.quota, '1');
  await quota.fill('9223372036854775807');
  result = await formEvent(admin, target, () => quotaForm.getByRole('button', {name: 'Save quota'}).click()); assert.equal(result.user.quota, '9223372036854775807');
  await unit.selectOption('B'); assert.equal(await quota.inputValue(), '9223372036854775807');
  await quota.fill('1073741824');
  await formEvent(admin, target, () => quotaForm.getByRole('button', {name: 'Save quota'}).click());

  await page.locator('#files').setInputFiles({name: 'invalid.gif', mimeType: 'image/gif', buffer: Buffer.from('GIF89a invalid fixture')});
  await page.locator('#upload').click();
  await wait(page, () => document.querySelector('#total-progress').textContent === 'Completed: 0/1. Failed: 1.');
  assert.equal(await page.locator('#upload-results progress').isVisible(), false);
  assert.match(await page.locator('#upload-results').innerText(), /invalid|unsafe|pixel/i);
  const svg = Buffer.from('<svg xmlns="http://www.w3.org/2000/svg" width="8" height="6"><rect width="8" height="6" fill="red"/></svg>');
  await page.locator('#files').setInputFiles(Array.from({length: 21}, (_, index) => ({name: `fixture-${index}.svg`, mimeType: 'image/svg+xml', buffer: svg})));
  await page.locator('#upload').click();
  await wait(page, () => document.querySelector('#total-progress').textContent === 'Completed: 21/22. Failed: 1.');
  await wait(page, () => document.querySelector('#gallery-images').children.length === 20);
  const entries = page.locator('#gallery-images > li');
  await entries.nth(2).getByRole('button', {name: 'View image details'}).click();
  await entries.nth(2).locator('#gallery-detail h3').waitFor();
  const publicURL = await entries.nth(2).getByRole('link', {name: 'Open public result'}).getAttribute('href');
  const popupPromise = page.waitForEvent('popup');
  await entries.nth(2).getByRole('link', {name: 'Open public result'}).click();
  const popup = await popupPromise; await popup.waitForLoadState();
  assert.equal(await popup.evaluate(() => window.opener === null), true);
  assert.equal(page.url(), origin + '/'); await popup.close();
  // Discover and manage an image through the same built-in gallery.
  const managed = entries.nth(2).locator('#gallery-detail');
  await managed.getByRole('button', {name: 'Manage visibility and tags'}).click();
  const tagName = 'research/photos, selected';
  await managed.getByLabel('Tag name').fill(tagName);
  await managed.getByRole('button', {name: 'Add tag'}).click();
  await managed.getByText(tagName, {exact: false}).waitFor();
  page.once('dialog', dialog => dialog.accept());
  await managed.getByRole('button', {name: 'Make private'}).click();
  const privateLink = managed.getByRole('link', {name: 'Open private sharing page'});
  await privateLink.waitFor();
  assert.equal(await managed.getByRole('link', {name: 'Open public result'}).count(), 0);
  assert.equal((await memberContext.request.get(origin + publicURL)).status(), 404);

  const privateURL = await privateLink.getAttribute('href');
  await managed.getByLabel('Key lifetime in minutes').fill('5');
  await managed.getByRole('button', {name: 'Create key'}).click();
  const revealed = managed.getByText('Copy this key now:', {exact: false});
  await revealed.waitFor();
  const issuedKey = (await revealed.textContent()).split(': ')[1];
  assert.equal(issuedKey.length, 26);
  const visitorContext = await browser.newContext();
  const visitor = await visitorContext.newPage();
  visitor.on('pageerror', error => pageErrors.push(error.message));
  await visitor.goto(origin + privateURL);
  await visitor.getByLabel('Access key').fill(issuedKey);
  await visitor.getByRole('button', {name: 'Continue'}).click();
  await visitor.locator('#private-image').waitFor();
  await visitor.reload();
  await visitor.getByLabel('Access key').waitFor();
  assert.equal(await visitor.getByLabel('Access key').inputValue(), '');
  assert.equal(await visitor.locator('#private-image').isVisible(), false);
  page.once('dialog', dialog => dialog.accept());
  await managed.getByRole('button', {name: 'Revoke key'}).click();
  await managed.getByText('No active key.').waitFor();
  assert.equal(await revealed.count(), 0);
  await visitor.getByLabel('Access key').fill(issuedKey);
  const denied = visitor.waitForResponse(response => response.url().endsWith('/verify'));
  await visitor.getByRole('button', {name: 'Continue'}).click();
  assert.equal((await denied).ok(), false);
  await visitorContext.close();

  page.once('dialog', dialog => dialog.accept());
  await managed.getByRole('button', {name: 'Make public'}).click();
  await managed.getByRole('link', {name: 'Open public result'}).waitFor();
  assert.equal((await memberContext.request.get(origin + publicURL)).status(), 200);
  await page.getByLabel('Tags (one per line)').fill(tagName);
  await page.getByLabel('Match').selectOption('any');
  await page.getByRole('button', {name: 'Apply filters'}).click();
  await wait(page, () => document.querySelector('#gallery-images').children.length === 1);
  await page.getByRole('button', {name: 'Browse upload days'}).click();
  const day = page.locator('#gallery-tools').getByRole('button');
  await day.waitFor();
  await day.click();
  assert.match(await page.getByLabel('Upload date (UTC)').inputValue(), /^\d{4}-\d{2}-\d{2}$/);
  await wait(page, () => document.querySelector('#gallery-images').children.length === 1);
  const filtered = entries.first().locator('#gallery-detail');
  await entries.first().getByRole('button', {name: 'View image details'}).click();
  await filtered.getByRole('button', {name: 'Manage visibility and tags'}).click();
  await filtered.getByRole('button', {name: 'Remove tag'}).click();
  await filtered.getByText(tagName, {exact: false}).waitFor({state: 'hidden'});
  await page.getByRole('button', {name: 'Manage my tags'}).click();
  const library = page.locator('#gallery-tools');
  assert.match(await library.getByRole('listitem').innerText(), /research\/photos, selected \(0\)/);
  page.once('dialog', dialog => dialog.accept());
  await library.getByRole('button', {name: 'Delete tag'}).click();
  await library.getByRole('listitem').waitFor({state: 'hidden'});
  await wait(page, () => document.querySelector('#gallery-status').textContent === 'No images.');
  await page.getByLabel('Tags (one per line)').fill('');
  await page.getByLabel('Upload date (UTC)').fill('');
  await page.getByRole('button', {name: 'Apply filters'}).click();
  await wait(page, () => document.querySelector('#gallery-images').children.length === 20);
  await entries.nth(2).getByRole('button', {name: 'View image details'}).click();
  await entries.nth(2).locator('#gallery-detail h3').waitFor();
  await entries.nth(4).getByRole('button', {name: 'View image details'}).click();
  await entries.nth(4).locator('#gallery-detail h3').waitFor();
  assert.equal(await entries.nth(2).locator('#gallery-detail').count(), 0);
  await page.locator('#gallery-next').click();
  await wait(page, () => document.querySelector('#gallery-images').children.length === 2);
  assert.equal(await page.locator('#gallery-detail').count(), 0);
  await entries.first().getByRole('button', {name: 'View image details'}).click();
  await entries.first().locator('#gallery-detail h3').waitFor();
  await page.locator('#gallery-previous').click();
  await wait(page, () => document.querySelector('#gallery-images').children.length === 20);
  await admin.locator('#gallery-all').check();
  await wait(admin, () => document.querySelector('#gallery-images').children.length === 20);
  assert.match(await admin.locator('#gallery-images > li').first().innerText(), /Owner:/);

  // Completed-upload links preserve the batch page, independently of gallery links.
  const uploadPopupPromise = page.waitForEvent('popup');
  await page.locator('#upload-results a').first().click();
  const uploadPopup = await uploadPopupPromise; await uploadPopup.waitForLoadState();
  assert.equal(await uploadPopup.evaluate(() => window.opener === null), true);
  assert.equal(page.url(), origin + '/'); await uploadPopup.close();

  // A failed reception survives reopening; retry requires the same original file.
  const recoveryFile = path.join(temporary, 'recovery.svg'); await fs.writeFile(recoveryFile, svg);
  await page.route('**/api/v1/uploads', route => route.abort('connectionfailed'), {times: 1});
  await page.locator('#files').setInputFiles(recoveryFile); await page.locator('#upload').click();
  await wait(page, () => document.querySelector('#upload-results').lastElementChild.textContent.includes('outcome is unknown'));
  const storageKey = `pebril-upload-failures-${memberID}`;
  assert.deepEqual(await page.evaluate(key => JSON.parse(localStorage.getItem(key)).map(value => value.name), storageKey), ['invalid.gif', 'recovery.svg']);
  await page.close();
  const recovered = await memberContext.newPage(); recovered.on('pageerror', error => pageErrors.push(error.message));
  await recovered.goto(origin);
  await wait(recovered, () => document.querySelector('#upload-history').children.length === 2);
  const recoveryRow = recovered.locator('#upload-history > li').filter({hasText: 'recovery.svg'});
  await recoveryRow.getByRole('button', {name: 'Retry upload from zero'}).click();
  assert.match(await recoveryRow.innerText(), /Select the original file/);
  await recoveryRow.locator('input[type="file"]').setInputFiles(recoveryFile);
  await recoveryRow.getByRole('button', {name: 'Retry upload from zero'}).click();
  await wait(recovered, () => Array.from(document.querySelector('#upload-history').children).find(node => node.textContent.includes('recovery.svg')).textContent.includes('100% ready'));
  assert.deepEqual(await recovered.evaluate(key => JSON.parse(localStorage.getItem(key)).map(value => value.name), storageKey), ['invalid.gif']);
  await recovered.reload();
  await wait(recovered, () => document.querySelector('#upload-history').children.length === 1);
  await recovered.locator('#clear-upload-history').click();
  assert.deepEqual(await recovered.evaluate(key => JSON.parse(localStorage.getItem(key)), storageKey), []);
  assert.equal(await recovered.locator('#upload-history > li').count(), 0);
  // Continue existing revocation checks on the reopened page.
  page = recovered;

  await formEvent(admin, target, () => row.getByRole('button', {name: 'Ban user', exact: true}).click());
  await wait(page, () => document.querySelector('#account-status').textContent.includes('banned'));
  assert.equal(await page.locator('#files').isDisabled(), true);
  assert.equal(await page.locator('#gallery-section').isVisible(), true);
  assert.equal((await memberContext.request.get(origin + publicURL)).status(), 200);
  const bannedContext = await browser.newContext(), bannedPage = await bannedContext.newPage();
  result = await authenticate(bannedPage, 'login', member, false);
  assert.equal(result.code, 'account_banned'); assert.match(result.error, /banned/);
  result = await authenticate(bannedPage, 'login', {...member, password: randomBytes(24).toString('hex')}, false);
  assert.match(result.error, /Invalid username or password/); assert.equal(result.code, undefined);
  await formEvent(admin, target, () => row.getByRole('button', {name: 'Unban user', exact: true}).click());
  await wait(page, () => !document.querySelector('#files').disabled);
  assert.equal((await authenticate(bannedPage, 'login', member)).user.id, memberID);
  await bannedContext.close();

  await secondary.locator('#issue-token').click();
  await wait(secondary, () => document.querySelector('#upload-token').textContent.length > 0);
  const newPassword = randomBytes(24).toString('base64url');
  const passwordForm = row.locator('form').nth(1);
  await passwordForm.locator('input[type="password"]').nth(0).fill(newPassword);
  await passwordForm.locator('input[type="password"]').nth(1).fill(newPassword);
  await formEvent(admin, target + '/password', () => passwordForm.getByRole('button', {name: 'Reset password'}).click());
  await secondary.locator('#issue-token').click();
  await secondary.locator('#account-form').waitFor({state: 'visible', timeout: 1500});
  assert.match(await secondary.locator('#account-status').innerText(), /session has expired/);
  assert.equal(await secondary.locator('#upload-token').innerText(), '');
  await page.locator('#account-form').waitFor({state: 'visible', timeout: 10000});
  assert.equal(await page.locator('#upload-results > li').count(), 0);
  assert.equal(await page.locator('#gallery-section').isVisible(), false);
  assert.equal(await admin.locator('#admin-section').isVisible(), true);
  result = await authenticate(page, 'login', member, false); assert.match(result.error, /Invalid username or password/);
  assert.equal((await authenticate(page, 'login', {...member, password: newPassword})).user.id, memberID);
  const auxiliary = member.username + '-aux@example.test';
  await page.locator('#email-settings').click();
  await page.locator('#email-addresses > li').first().waitFor();
  await page.locator('#email-operation').selectOption('add-auxiliary');
  await page.locator('#email-address').fill(auxiliary);
  const dual = await formEvent(page, '/api/v1/email/add-auxiliary/start', () => page.locator('#email-submit').click());
  assert(dual.challenge && dual.second_code);
  await page.locator('#email-code').fill(await verificationCode(member.username + '@example.test'));
  await page.locator('#email-second-code').fill(await verificationCode(auxiliary));
  const resend = page.locator('#email-resend');
  assert(await resend.isDisabled());
  // Exercise one real resend after the server's minimum interval.
  await page.waitForFunction(() => !document.querySelector('#email-resend').disabled, null, {timeout: 75000});
  const replaced = await formEvent(page, '/api/v1/email/add-auxiliary/start', () => resend.click());
  assert(replaced.challenge && replaced.challenge !== dual.challenge && replaced.second_code);
  await wait(page, () => ['code', 'second-code'].every(name => !document.querySelector('#email-' + name).value));
  await page.locator('#email-code').fill(await verificationCode(member.username + '@example.test'));
  await page.locator('#email-second-code').fill(await verificationCode(auxiliary));
  await formEvent(page, '/api/v1/email/add-auxiliary/finish', () => page.locator('#email-submit').click());
  await page.locator('#email-panel').waitFor({state: 'hidden'});
  await page.locator('#email-settings').click();
  await page.locator('#email-addresses').getByText('Auxiliary: ' + auxiliary).waitFor();
  await page.locator('#email-operation').selectOption('password');
  await page.locator('#email-use-auxiliary').check();
  await page.locator('#email-username').fill(member.username);
  await page.locator('#email-address').fill(auxiliary);
  await formEvent(page, '/api/v1/email/password/start', () => page.locator('#email-submit').click());
  const finalPassword = randomBytes(24).toString('base64url');
  await page.locator('#email-code').fill(await verificationCode(auxiliary));
  await page.locator('#email-password').fill(finalPassword);
  assert.equal((await formEvent(page, '/api/v1/email/password/finish', () => page.locator('#email-submit').click())).password_changed, true);
  await page.locator('#account-form').waitFor({state: 'visible'});
  assert.equal((await authenticate(page, 'login', {...member, password: finalPassword})).user.id, memberID);
  const beforeDeletion = await memberContext.request.get(origin + publicURL);
  assert.equal(beforeDeletion.status(), 200);
  const originalResult = await beforeDeletion.body();
  const pendingIds = await queueForDeletion(page, storageKey);
  const deletionPath = '/api/v1/users/' + memberID + '/account';
  const deleted = admin.waitForResponse(response => response.url() === origin + deletionPath && response.request().method() === 'DELETE');
  admin.once('dialog', dialog => dialog.accept());
  await row.getByRole('button', {name: 'Delete account', exact: true}).click();
  assert.equal((await deleted).status(), 204);
  const restoreButton = row.getByRole('button', {name: 'Restore account', exact: true});
  await restoreButton.waitFor();
  assert.equal((await memberContext.request.get(origin + publicURL)).status(), 404);

  await page.goto(origin + '/account/export');
  await page.locator('#export-username').fill(member.username);
  await page.locator('#export-password').fill(finalPassword);
  await page.getByRole('button', {name: 'Sign in to export'}).click();
  await wait(page, () => document.querySelector('#export-remaining').textContent === '5');
  assert.equal((await (await memberContext.request.get(origin + '/api/v1/account')).json()).user, undefined);
  const downloadReady = page.waitForEvent('download');
  await page.getByRole('button', {name: 'Build ZIP', exact: true}).click();
  const download = await downloadReady;
  assert.equal(download.suggestedFilename(), 'pebril-images.zip');
  await wait(page, () => document.querySelector('#export-remaining').textContent === '4');
  const archive = await fs.readFile(await download.path());
  const summary = page.locator('#export-summary');
  assert(await summary.isVisible());
  assert((await summary.textContent()).includes(archive.length.toLocaleString('en-US') + ' bytes including ZIP headers'));
  assert.match(await summary.textContent(), /download the ZIP/);
  const extracted = spawnSync('python3', ['-B', '-c', [
    'import io, sys, zipfile',
    'with zipfile.ZipFile(io.BytesIO(sys.stdin.buffer.read())) as archive:',
    '    assert archive.testzip() is None',
    '    sys.stdout.buffer.write(archive.read(sys.argv[1]))'
  ].join('\n'), path.posix.basename(publicURL) + '.svg'], {input: archive});
  assert.equal(extracted.status, 0, extracted.stderr?.toString());
  assert.deepEqual(extracted.stdout, originalResult);

  const restored = admin.waitForResponse(response => response.url() === origin + deletionPath + '/restore');
  await restoreButton.click();
  assert.equal((await restored).status(), 204);
  const restoredImage = await memberContext.request.get(origin + publicURL);
  assert.equal(restoredImage.status(), 200);
  assert.deepEqual(await restoredImage.body(), originalResult);
  assert.equal((await memberContext.request.get(origin + '/api/v1/deletion-export')).status(), 401);
  await verifyCancelledHistory(page, pendingIds, finalPassword, memberID);
  assert.deepEqual(pageErrors, []);
  console.log(`Real Chromium ${browser.version()} passed: verified registration, primary and auxiliary password changes, revoked sessions and token, recovery after throttling, dual-code resend and binding, restored cancellation, quota units/precision, rejected-upload progress, isolated gallery/upload result tabs, browser-reopened history and file-reselection retry/clear, row details/paging/admin scope, tag filtering and UTC timeline, private access and key revocation, ban/unban/login feedback, idle and request-driven reset sign-out, deletion export ZIP, accounting, and public URL restoration.`);
} catch (error) {
  if (service?.exitCode !== null) console.error('Isolated service diagnostics:', serviceLog);
  throw error;
} finally {
  await browser?.close();
  if (smtp && smtp.exitCode === null && smtp.signalCode === null) {
    const exited = once(smtp, 'exit');
    smtp.stdin.end();
    await exited;
  }
  if (service && service.exitCode === null && service.signalCode === null) {
    const exited = once(service, 'exit'); service.kill('SIGTERM');
    const forced = setTimeout(() => service.kill('SIGKILL'), 15000);
    await exited; clearTimeout(forced);
  }
  await fs.rm(temporary, {recursive: true, force: true});
}
