'use strict';

// Users and accounts: what the panel changes. It uses the helpers of app.js. Names, notes and addresses are only ever set
// as text, never as HTML.

const MANAGE_EVERY_MS = 5000;
const READING_EVERY_MS = 2000;
const SECTIONS = [['live', 'Live TV'], ['vod', 'Films'], ['series', 'Series']];
const SECTION_NAMES = Object.fromEntries(SECTIONS);
// No letters that look alike, nothing a player could take for part of an address.
const PASSWORD_LETTERS = 'abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789';
const PASSWORD_LENGTH = 12;
const SOON_MS = 7 * 24 * 3600 * 1000;

const manage = { users: [], accounts: [], user: null, account: null, timer: null };

// --- Requests -----------------------------------------------------------------------------------------------------

async function send(method, path, body) {
  const options = { method, cache: 'no-store', credentials: 'same-origin', headers: {} };
  if (body !== undefined) {
    options.headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  const response = await fetch(new URL(path, location.origin), options);
  if (!response.ok) {
    let message = 'HTTP ' + response.status;
    try {
      message = (await response.json()).error || message;
    } catch {
      // Not JSON: the status says enough.
    }
    throw new Error(message);
  }
  return response.status === 204 ? null : response.json().catch(() => null);
}

async function refreshManage() {
  clearTimeout(manage.timer);
  try {
    const [users, accounts] = await Promise.all([getJSON('/admin/users.json'), getJSON('/admin/accounts.json')]);
    manage.users = users;
    manage.accounts = accounts;
    renderUsers();
    renderAccounts();
  } catch (error) {
    showError('The server did not answer: ' + error.message);
  }
  const reading = manage.accounts.some((account) => account.read && account.read.reading);
  manage.timer = setTimeout(refreshManage, reading ? READING_EVERY_MS : MANAGE_EVERY_MS);
}

// --- Formatting ---------------------------------------------------------------------------------------------------

function generatePassword() {
  let out = '';
  const usable = 256 - (256 % PASSWORD_LETTERS.length);
  while (out.length < PASSWORD_LENGTH) {
    for (const byte of crypto.getRandomValues(new Uint8Array(PASSWORD_LENGTH * 2))) {
      if (byte < usable && out.length < PASSWORD_LENGTH) out += PASSWORD_LETTERS[byte % PASSWORD_LETTERS.length];
    }
  }
  return out;
}

// A login ends at the start of the day after its last day, in the browser's time zone.
function lastDay(iso) {
  return new Date(new Date(iso).getTime() - 1);
}

function formatDay(date) {
  return date.toLocaleDateString([], { year: 'numeric', month: 'short', day: 'numeric' });
}

function dayInputValue(date) {
  return [date.getFullYear(), String(date.getMonth() + 1).padStart(2, '0'), String(date.getDate()).padStart(2, '0')].join('-');
}

function endOfDay(value) {
  if (!value) return null;
  const [year, month, day] = value.split('-').map(Number);
  return new Date(year, month - 1, day + 1).toISOString();
}

function sectionsText(sections) {
  return sections && sections.length ? sections.map((section) => SECTION_NAMES[section] || section).join(', ') : 'All';
}

function withTitle(node, title) {
  if (title) node.title = title;
  return node;
}

function button(label, data, extra) {
  return el('button', Object.assign({ type: 'button', class: 'button small' }, data, extra), label);
}

function choice(name, value, label, checked) {
  const input = el('input', { type: 'checkbox', name, value });
  input.checked = checked;
  return el('label', { class: 'choice' }, input, ' ' + label);
}

function setFormError(form, message) {
  form.querySelector('.form-error').textContent = message || '';
}

function checkedValues(form, name) {
  return [...form.querySelectorAll('input[name="' + name + '"]:checked')].map((box) => box.value);
}

function setSections(form, sections) {
  for (const box of form.querySelectorAll('input[name="section"]')) box.checked = !sections || !sections.length || sections.includes(box.value);
}

// chosenSections is [] for every section, or null when none is ticked.
function chosenSections(form) {
  const sections = checkedValues(form, 'section');
  if (!sections.length) return null;
  return sections.length === SECTIONS.length ? [] : sections;
}

// --- Users --------------------------------------------------------------------------------------------------------

function userState(user) {
  if (user.status === 'disabled') return status('neutral', 'Disabled');
  if (user.status === 'expired') return status('critical', 'Expired');
  if (user.expires_at && new Date(user.expires_at) - Date.now() < SOON_MS) return status('warning', 'Ends soon');
  return status('good', 'Active');
}

function renderUsers() {
  fillTable($('user-list'), [
    { label: 'User' }, { label: 'Note', wrap: true }, { label: 'State' }, { label: 'Devices now', num: true },
    { label: 'Accounts', wrap: true }, { label: 'Sections' }, { label: 'Last day' }, { label: '' },
  ], manage.users.map((user) => [
    user.username,
    user.note || muted('—'),
    userState(user),
    user.devices + ' of ' + (user.max_connections || 'any'),
    user.accounts && user.accounts.length ? user.accounts.join(', ') : 'All',
    sectionsText(user.sections),
    user.expires_at ? formatDay(lastDay(user.expires_at)) : muted('None'),
    button('Edit', { 'data-user': user.username }, { 'aria-label': 'Edit ' + user.username }),
  ]), 'No users yet');
}

function syncScope() {
  const form = $('user-form');
  const some = form.elements.scope.value === 'some';
  const boxes = $('user-accounts');
  boxes.classList.toggle('off', !some);
  for (const box of boxes.querySelectorAll('input')) box.disabled = !some;
}

function access(user) {
  const playlist = location.origin + '/get.php?' + new URLSearchParams({ username: user.username, password: user.password, type: 'm3u_plus', output: 'ts' });
  return [['Server', location.origin], ['Username', user.username], ['Password', user.password], ['Playlist', playlist]];
}

function renderAccess(user) {
  const box = $('user-access');
  box.hidden = !user;
  if (!user) return;
  const lines = access(user);
  const copy = button('Copy access', null);
  copy.addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(lines.map(([label, value]) => label + ': ' + value).join('\n'));
      copy.textContent = 'Copied';
    } catch {
      copy.textContent = 'Copy failed';
    }
  });
  box.replaceChildren(
    el('dl', null, ...lines.flatMap(([label, value]) => [el('dt', { text: label }), el('dd', { text: value })])),
    copy,
  );
}

function openUser(name) {
  const user = name ? manage.users.find((candidate) => candidate.username === name) : null;
  if (name && !user) return;
  manage.user = user ? user.username : null;
  const form = $('user-form');
  const fields = form.elements;
  form.reset();
  $('user-dialog-title').textContent = user ? 'User ' + user.username : 'New user';
  fields.username.value = user ? user.username : '';
  fields.username.readOnly = !!user;
  fields.password.value = user ? user.password : generatePassword();
  fields.note.value = user ? user.note || '' : '';
  fields.max_connections.value = user ? user.max_connections : 2;
  fields.expires.value = user && user.expires_at ? dayInputValue(lastDay(user.expires_at)) : '';
  const limited = !!(user && user.accounts && user.accounts.length);
  fields.scope.value = limited ? 'some' : 'all';
  $('user-accounts').replaceChildren(...manage.accounts.map((account) =>
    choice('account', account.name, account.name + (account.disabled ? ' (off)' : ''), limited && user.accounts.includes(account.name))));
  setSections(form, user && user.sections);
  fields.disabled.checked = !!(user && user.disabled);
  $('delete-user').hidden = !user;
  renderAccess(user);
  setFormError(form, '');
  syncScope();
  $('user-dialog').showModal();
  (user ? fields.note : fields.username).focus();
}

async function saveUser(event) {
  event.preventDefault();
  const form = $('user-form');
  const fields = form.elements;
  const some = fields.scope.value === 'some';
  const accounts = some ? checkedValues(form, 'account') : [];
  if (some && !accounts.length) return setFormError(form, 'Tick at least one account, or choose every account.');
  const sections = chosenSections(form);
  if (!sections) return setFormError(form, 'Tick at least one section.');
  const body = {
    username: fields.username.value.trim(),
    password: fields.password.value,
    max_connections: Number(fields.max_connections.value || 0),
    accounts,
    sections,
    note: fields.note.value.trim(),
    disabled: fields.disabled.checked,
  };
  const expires = endOfDay(fields.expires.value);
  if (expires) body.expires_at = expires;
  try {
    if (manage.user) await send('PUT', '/admin/users/' + encodeURIComponent(manage.user), body);
    else await send('POST', '/admin/users', body);
    $('user-dialog').close();
    await refreshManage();
  } catch (error) {
    setFormError(form, error.message);
  }
}

async function deleteUser() {
  const name = manage.user;
  if (!name || !confirm('Delete user ' + name + '? What they play stops at once.')) return;
  try {
    await send('DELETE', '/admin/users/' + encodeURIComponent(name));
    $('user-dialog').close();
    await refreshManage();
  } catch (error) {
    setFormError($('user-form'), error.message);
  }
}

// --- Accounts -----------------------------------------------------------------------------------------------------

function accountState(account) {
  if (account.disabled) return status('neutral', 'Off');
  const snapshot = view.snapshot;
  const live = snapshot && snapshot.accounts.find((candidate) => candidate.name === account.name);
  if (!live) return muted('…');
  const trouble = accountTrouble(live, new Date(snapshot.now));
  if (trouble) return withTitle(status(trouble[0], trouble[1]), live.check_error);
  return live.checked_at ? status('good', 'Ready') : status('neutral', 'Checking');
}

function catalogState(account) {
  const read = account.read || {};
  if (read.reading) return status('neutral', 'Reading…');
  if (read.error) return withTitle(status('serious', 'Read failed ' + formatAgo(read.failed_at)), read.error);
  if (read.fetched_at) return 'Read ' + formatAgo(read.fetched_at);
  return muted(account.disabled ? '—' : 'Not read yet');
}

function titlesText(account) {
  if (account.disabled) return muted('—');
  const titles = account.titles || {};
  const units = { live: 'channels', vod: 'films', series: 'series' };
  return SECTIONS.map(([section]) => (titles[section] || 0).toLocaleString() + ' ' + units[section]).join(' · ');
}

function host(address) {
  try {
    return new URL(address).host;
  } catch {
    return address;
  }
}

function renderAccounts() {
  const last = manage.accounts.length - 1;
  fillTable($('account-list'), [
    { label: 'Order' }, { label: 'Account' }, { label: 'Server' }, { label: 'State' }, { label: 'Titles' },
    { label: 'Catalog' }, { label: 'Users limited to it', wrap: true }, { label: '' },
  ], manage.accounts.map((account, at) => [
    el('span', { class: 'row-actions' },
      button('↑', { 'data-move': account.name, 'data-by': '-1' }, { 'aria-label': 'Move ' + account.name + ' up', disabled: at === 0 ? '' : null }),
      button('↓', { 'data-move': account.name, 'data-by': '1' }, { 'aria-label': 'Move ' + account.name + ' down', disabled: at === last ? '' : null })),
    el('span', null, account.name, account.tag ? el('span', { class: 'tag', text: account.tag }) : null),
    host(account.url),
    accountState(account),
    titlesText(account),
    catalogState(account),
    account.users.length ? account.users.join(', ') : muted('—'),
    el('span', { class: 'row-actions' },
      button('Edit', { 'data-account': account.name }, { 'aria-label': 'Edit ' + account.name }),
      button('Read now', { 'data-read': account.name }, {
        'aria-label': 'Read the catalog of ' + account.name + ' now',
        disabled: account.disabled || (account.read && account.read.reading) ? '' : null,
      })),
  ]), 'No accounts yet');
}

function openAccount(name) {
  const account = name ? manage.accounts.find((candidate) => candidate.name === name) : null;
  if (name && !account) return;
  manage.account = account ? account.name : null;
  const form = $('account-form');
  const fields = form.elements;
  form.reset();
  $('account-dialog-title').textContent = account ? 'Account ' + account.name : 'New account';
  fields.name.value = account ? account.name : '';
  fields.name.readOnly = !!account;
  fields.tag.value = account ? account.tag : '';
  fields.url.value = account ? account.url : '';
  fields.username.value = account ? account.username : '';
  fields.password.value = '';
  fields.password.placeholder = account ? 'Unchanged' : '';
  fields.max_connections.value = account ? account.max_connections : 0;
  fields.release_lag.value = account ? account.release_lag : 0;
  fields.live_release_lag.value = account ? account.live_release_lag : 0;
  setSections(form, account && account.sections);
  fields.disabled.checked = !!(account && account.disabled);
  $('delete-account').hidden = !account;
  setFormError(form, '');
  $('account-dialog').showModal();
  (account ? fields.url : fields.name).focus();
}

async function saveAccount(event) {
  event.preventDefault();
  const form = $('account-form');
  const fields = form.elements;
  const sections = chosenSections(form);
  if (!sections) return setFormError(form, 'Tick at least one section.');
  if (!manage.account && !fields.password.value) return setFormError(form, 'A new account needs its password.');
  const body = {
    name: fields.name.value.trim(),
    tag: fields.tag.value.trim(),
    url: fields.url.value.trim(),
    username: fields.username.value.trim(),
    password: fields.password.value,
    max_connections: Number(fields.max_connections.value || 0),
    sections,
    release_lag: Number(fields.release_lag.value || 0),
    live_release_lag: Number(fields.live_release_lag.value || 0),
    disabled: fields.disabled.checked,
  };
  try {
    if (manage.account) await send('PUT', '/admin/accounts/' + encodeURIComponent(manage.account), body);
    else await send('POST', '/admin/accounts', body);
    $('account-dialog').close();
    await refreshManage();
  } catch (error) {
    setFormError(form, error.message);
  }
}

async function deleteAccount() {
  const name = manage.account;
  if (!name || !confirm('Delete account ' + name + '? Its titles leave the catalog, and users limited to it lose it.')) return;
  try {
    await send('DELETE', '/admin/accounts/' + encodeURIComponent(name));
    $('account-dialog').close();
    await refreshManage();
  } catch (error) {
    setFormError($('account-form'), error.message);
  }
}

async function moveAccount(name, by) {
  const order = manage.accounts.map((account) => account.name);
  const from = order.indexOf(name);
  const to = from + by;
  if (from < 0 || to < 0 || to >= order.length) return;
  order.splice(to, 0, order.splice(from, 1)[0]);
  try {
    await send('PUT', '/admin/account-order', order);
    showError('');
  } catch (error) {
    showError('The order could not be saved: ' + error.message);
  }
  await refreshManage();
}

async function readAccount(name) {
  try {
    await send('POST', '/admin/accounts/' + encodeURIComponent(name) + '/read');
    showError('');
  } catch (error) {
    showError('The catalog of ' + name + ' could not be read: ' + error.message);
  }
  await refreshManage();
}

// --- Controls -----------------------------------------------------------------------------------------------------

function wireManage() {
  $('add-user').addEventListener('click', () => openUser(null));
  $('add-account').addEventListener('click', () => openAccount(null));
  $('user-list').addEventListener('click', (event) => {
    const target = event.target.closest('button[data-user]');
    if (target) openUser(target.dataset.user);
  });
  $('account-list').addEventListener('click', (event) => {
    const target = event.target.closest('button');
    if (!target || target.disabled) return;
    if (target.dataset.account) openAccount(target.dataset.account);
    else if (target.dataset.move) moveAccount(target.dataset.move, Number(target.dataset.by));
    else if (target.dataset.read) readAccount(target.dataset.read);
  });
  $('user-form').addEventListener('submit', saveUser);
  $('account-form').addEventListener('submit', saveAccount);
  $('user-form').addEventListener('change', (event) => {
    if (event.target.name === 'scope') syncScope();
  });
  $('generate-password').addEventListener('click', () => {
    $('user-form').elements.password.value = generatePassword();
  });
  $('delete-user').addEventListener('click', deleteUser);
  $('delete-account').addEventListener('click', deleteAccount);
  for (const close of document.querySelectorAll('dialog [data-close]')) {
    close.addEventListener('click', () => close.closest('dialog').close());
  }
}

wireManage();
refreshManage();
