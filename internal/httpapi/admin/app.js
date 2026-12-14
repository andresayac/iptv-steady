'use strict';

// The admin panel. Every name and title comes from providers or players: it is only ever set as text, never as HTML.

const STATE_EVERY_MS = 3000;
const EVENTS_EVERY_MS = 60000;
const MAX_EVENT_ROWS = 300;
const TOP_TITLES = 25;
const SERIES_SLOTS = 8;

const KINDS = {
  gave_up: { label: 'Lost stream', level: 'critical' },
  stalled: { label: 'Stalled', level: 'serious' },
  slow: { label: 'Too slow', level: 'serious' },
  dropped: { label: 'Dropped', level: 'serious' },
  dead_link: { label: 'Dead link', level: 'serious' },
  starved: { label: 'Viewer paused', level: 'warning' },
  rejected: { label: 'Refused', level: 'warning' },
  over_limit: { label: 'Over user limit', level: 'warning' },
  outrun: { label: 'Outrun', level: 'warning' },
  parked: { label: 'Parked', level: 'neutral' },
  switched_copy: { label: 'Switched copy', level: 'neutral' },
  recovered: { label: 'Recovered', level: 'good' },
  started: { label: 'Started', level: 'good' },
  served: { label: 'Served', level: 'neutral' },
  watched: { label: 'Watched', level: 'neutral' },
};
const PROBLEMS = ['gave_up', 'over_limit', 'stalled', 'slow', 'dropped', 'dead_link', 'starved', 'rejected', 'outrun', 'switched_copy'];
const ICONS = { good: '✓', warning: '!', serious: '!', critical: '✕', neutral: '•' };
const MEDIA = { live: 'Channel', vod: 'Film', series: 'Episode' };

const view = {
  snapshot: null,
  seen: new Map(), // watch id -> {sent, at} at the previous snapshot
  rates: new Map(), // watch id -> bytes per second
  events: [],
  days: 7,
  user: '',
  account: '',
  groupBy: 'account',
  kind: 'problems',
  search: '',
};

const $ = (id) => document.getElementById(id);

// --- Formatting -------------------------------------------------------------------------------------------------

function formatBytes(n) {
  if (!n) return '0';
  if (n >= 1e12) return (n / 1e12).toFixed(2) + ' TB';
  if (n >= 1e9) return (n / 1e9).toFixed(n >= 1e11 ? 0 : n >= 1e10 ? 1 : 2) + ' GB';
  if (n >= 1e6) return Math.round(n / 1e6) + ' MB';
  if (n >= 1e3) return Math.round(n / 1e3) + ' KB';
  return n + ' B';
}

function formatDuration(ms) {
  const seconds = Math.max(0, Math.round(ms / 1000));
  if (seconds < 60) return seconds + ' s';
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return minutes + ' min ' + String(seconds % 60).padStart(2, '0') + ' s';
  const hours = Math.floor(minutes / 60);
  if (hours < 48) return hours + ' h ' + String(minutes % 60).padStart(2, '0') + ' min';
  return Math.floor(hours / 24) + ' d ' + (hours % 24) + ' h';
}

function formatRate(bytesPerSecond) {
  if (bytesPerSecond == null) return '…';
  return (bytesPerSecond * 8 / 1e6).toFixed(1) + ' Mbit/s';
}

function formatSeconds(ms) {
  return (ms / 1000).toFixed(1) + ' s';
}

const sameDay = (a, b) => a.toDateString() === b.toDateString();

function formatTime(iso) {
  const at = new Date(iso);
  const clock = at.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
  return sameDay(at, new Date()) ? clock : at.toLocaleDateString([], { month: 'short', day: 'numeric' }) + ' ' + clock;
}

function formatAgo(iso) {
  return formatDuration(Date.now() - new Date(iso).getTime()) + ' ago';
}

function playerName(agent) {
  if (!agent) return '(unknown)';
  const first = agent.split(' ')[0].replace('/', ' ');
  return first.length > 32 ? first.slice(0, 31) + '…' : first;
}

function share(part, whole) {
  return whole > 0 ? Math.round(100 * part / whole) + '%' : '';
}

function median(values, at = 0.5) {
  if (!values.length) return null;
  const sorted = [...values].sort((a, b) => a - b);
  return sorted[Math.min(Math.floor(at * sorted.length), sorted.length - 1)];
}

// --- DOM ----------------------------------------------------------------------------------------------------------

function el(tag, props, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(props || {})) {
    if (value == null) continue;
    if (key === 'class') node.className = value;
    else if (key === 'text') node.textContent = value;
    else node.setAttribute(key, value);
  }
  for (const child of children) {
    if (child == null) continue;
    node.append(child instanceof Node ? child : String(child));
  }
  return node;
}

function status(level, label) {
  return el('span', { class: 'status ' + level }, el('span', { class: 'icon', 'aria-hidden': 'true', text: ICONS[level] }), label);
}

function muted(text) {
  return el('span', { class: 'muted', text });
}

// fillTable renders columns [{label, num}] and rows of cells: a string, a number, a Node, or {text, title, wrap}.
function fillTable(table, columns, rows, empty) {
  const head = el('tr', null, ...columns.map((column) => el('th', { class: column.num ? 'num' : null, scope: 'col', text: column.label })));
  const body = el('tbody');
  if (!rows.length) {
    body.append(el('tr', null, el('td', { class: 'empty', colspan: columns.length, text: empty || 'Nothing to show' })));
  }
  for (const row of rows) {
    const tr = el('tr');
    row.forEach((cell, index) => {
      const td = el('td', { class: columns[index].num ? 'num' : columns[index].wrap ? 'wrap' : null });
      if (cell instanceof Node) td.append(cell);
      else if (cell && typeof cell === 'object') {
        td.textContent = cell.text;
        if (cell.title) td.title = cell.title;
      } else td.textContent = cell == null ? '' : String(cell);
      tr.append(td);
    });
    body.append(tr);
  }
  table.replaceChildren(el('thead', null, head), body);
}

function tile(label, value, note) {
  return el('div', { class: 'tile' }, el('div', { class: 'label', text: label }), el('div', { class: 'value', text: value }), note ? el('div', { class: 'note', text: note }) : null);
}

function showError(message) {
  const box = $('error');
  box.textContent = message || '';
  box.style.display = message ? 'block' : 'none';
}

async function getJSON(path) {
  // From the origin: a page opened with the login in its address cannot fetch relative to it.
  const response = await fetch(new URL(path, location.origin), { cache: 'no-store', credentials: 'same-origin' });
  if (!response.ok) throw new Error(path + ': HTTP ' + response.status);
  return response.json();
}

// --- Now ----------------------------------------------------------------------------------------------------------

async function refreshState() {
  try {
    const snapshot = await getJSON('/admin/state.json');
    const now = Date.now();
    const rates = new Map();
    const seen = new Map();
    for (const watch of snapshot.watching) {
      const before = view.seen.get(watch.id);
      if (before && now > before.at) rates.set(watch.id, Math.max(0, (watch.sent - before.sent) * 1000 / (now - before.at)));
      seen.set(watch.id, { sent: watch.sent, at: now });
    }
    view.seen = seen;
    view.rates = rates;
    view.snapshot = snapshot;
    renderNow();
    showError('');
  } catch (error) {
    showError('The server did not answer: ' + error.message);
  }
}

function accountTrouble(account, now) {
  if (account.refused) return ['critical', account.authorized ? 'Expired' : 'Login refused'];
  if (account.blocked_until && new Date(account.blocked_until) > now) return ['critical', 'Breaker open, ' + formatDuration(new Date(account.blocked_until) - now) + ' left'];
  if (account.busy_until && new Date(account.busy_until) > now) return ['warning', 'Busy, ' + formatDuration(new Date(account.busy_until) - now) + ' left'];
  if (account.limit > 0 && account.open + account.lingering >= account.limit) return ['warning', 'Full'];
  if (account.check_error) return ['warning', 'Status check failed'];
  return null;
}

function renderNow() {
  const snapshot = view.snapshot;
  const now = new Date(snapshot.now);
  const catalog = snapshot.catalog;
  $('server').textContent = 'Up ' + formatDuration(now - new Date(snapshot.started)) +
    ' · catalog ' + catalog.live + ' channels, ' + catalog.vod + ' films, ' + catalog.series + ' series' +
    (catalog.fetched_at ? ', read ' + formatAgo(catalog.fetched_at) : '');
  $('now-updated').textContent = 'Updated ' + new Date().toLocaleTimeString() + ', every ' + STATE_EVERY_MS / 1000 + ' s';

  const sending = [...view.rates.values()].reduce((sum, rate) => sum + rate, 0);
  const viewers = new Set(snapshot.watching.map((watch) => watch.user));
  const lingering = snapshot.channels.filter((channel) => channel.lingering).length;
  const troubled = snapshot.accounts.filter((account) => accountTrouble(account, now)).length;
  $('now-tiles').replaceChildren(
    tile('Requests playing', String(snapshot.watching.length), viewers.size + (viewers.size === 1 ? ' user' : ' users')),
    tile('Sending to viewers', formatRate(sending)),
    tile('Channels open', String(snapshot.channels.length), lingering ? lingering + ' kept for a viewer who comes back' : null),
    tile('Accounts needing a look', String(troubled), 'of ' + snapshot.accounts.length),
  );

  fillTable($('watching'), [
    { label: 'User' }, { label: 'Player' }, { label: 'Title', wrap: true }, { label: 'Type' }, { label: 'Account' },
    { label: 'For', num: true }, { label: 'Received', num: true }, { label: 'Speed', num: true },
    { label: 'Read ahead', num: true }, { label: 'Position', num: true }, { label: 'State' },
  ], snapshot.watching.map((watch) => {
    const state = watch.state === 'playing' ? status('good', 'Playing') : watch.state === 'starting' ? status('neutral', 'Starting') : status('serious', 'Recovering');
    const position = watch.media === 'live' ? (watch.viewers > 1 ? watch.viewers + ' viewers' : '') : share(watch.offset + watch.sent, watch.total);
    return [
      watch.user, { text: playerName(watch.player), title: watch.player }, watch.title, MEDIA[watch.media] || watch.media,
      watch.account || muted('—'), formatDuration(now - new Date(watch.since)), formatBytes(watch.sent),
      formatRate(view.rates.get(watch.id)), watch.media === 'live' ? '' : formatBytes(watch.buffered), position, state,
    ];
  }), 'Nobody is watching');

  fillTable($('accounts'), [
    { label: 'Account' }, { label: 'Held here', num: true }, { label: 'Closing', num: true }, { label: 'Provider counts', num: true },
    { label: 'Login' }, { label: 'State' }, { label: 'Last check' },
  ], snapshot.accounts.map((account) => {
    const trouble = accountTrouble(account, now);
    const others = account.provider_active - account.open;
    const login = account.expires_at
      ? 'Until ' + new Date(account.expires_at * 1000).toLocaleDateString([], { year: 'numeric', month: 'short', day: 'numeric' })
      : account.authorized ? 'No expiry' : '—';
    return [
      account.name,
      account.open + ' of ' + (account.limit || '?'),
      account.lingering || '',
      { text: account.provider_active + ' of ' + account.provider_max, title: others > 0 ? others + ' held by others or still counted' : '' },
      login,
      trouble ? status(trouble[0], trouble[1]) : status('good', 'Ready'),
      account.checked_at ? { text: formatAgo(account.checked_at), title: account.check_error || '' } : muted('never'),
    ];
  }));

  fillTable($('channels'), [
    { label: 'Channel', wrap: true }, { label: 'Account' }, { label: 'Viewers', num: true }, { label: 'Open for', num: true }, { label: 'State' },
  ], snapshot.channels.map((channel) => [
    channel.title, channel.account || muted('—'), channel.viewers, formatDuration(now - new Date(channel.since)),
    channel.lingering ? status('neutral', 'Nobody watching, kept open') : status('good', 'Playing'),
  ]), 'No channel is open');
}

// --- Usage --------------------------------------------------------------------------------------------------------

async function refreshEvents() {
  const body = $('usage-body');
  body.classList.add('loading');
  try {
    const events = await getJSON('/admin/events.json?days=' + Math.max(view.days, 1));
    view.events = events.map((event) => ({ ...event, at: new Date(event.time) }));
    fillFilterOptions();
    renderUsage();
    renderEvents();
    showError('');
  } catch (error) {
    showError('Events could not be read: ' + error.message);
  } finally {
    body.classList.remove('loading');
  }
}

function periodStart() {
  if (view.days === 0) {
    const today = new Date();
    today.setHours(0, 0, 0, 0);
    return today;
  }
  return new Date(Date.now() - view.days * 86400000);
}

function inPeriod() {
  const since = periodStart();
  return view.events.filter((event) => event.at >= since);
}

function scoped() {
  return inPeriod().filter((event) => (!view.user || event.user === view.user) && (!view.account || event.account === view.account));
}

function fillFilterOptions() {
  const users = new Set(view.events.map((event) => event.user).filter(Boolean));
  const accounts = new Set((view.snapshot ? view.snapshot.accounts.map((account) => account.name) : []));
  view.events.forEach((event) => event.account && accounts.add(event.account));
  const refill = (select, values, allLabel, chosen) => {
    select.replaceChildren(el('option', { value: '', text: allLabel }), ...[...values].sort().map((value) => el('option', { value, text: value })));
    select.value = values.has(chosen) ? chosen : '';
  };
  refill($('filter-user'), users, 'All users', view.user);
  refill($('filter-account'), accounts, 'All accounts', view.account);
  view.user = $('filter-user').value;
  view.account = $('filter-account').value;
}

// A tally adds up the events of one row of a usage table.
function newTally() {
  return {
    watched: 0, received: 0, watchedMS: 0, served: 0, connections: 0, interruptions: 0, pauses: 0, pausedMS: 0,
    lost: 0, busy: 0, refused: 0, dead: 0, starts: [], users: new Set(), players: new Map(), last: null,
  };
}

function count(tally, event) {
  if (!tally.last || event.at > tally.last) tally.last = event.at;
  if (event.user) tally.users.add(event.user);
  switch (event.kind) {
    case 'watched':
      tally.watched++;
      tally.received += event.bytes || 0;
      tally.watchedMS += event.duration_ms || 0;
      tally.players.set(event.player, (tally.players.get(event.player) || 0) + (event.bytes || 0));
      break;
    case 'served':
      tally.connections++;
      tally.served += event.bytes || 0;
      break;
    case 'stalled': case 'slow': case 'dropped':
      tally.interruptions++;
      break;
    case 'starved':
      tally.pauses++;
      tally.pausedMS += event.downtime_ms || 0;
      break;
    case 'gave_up':
      tally.lost++;
      break;
    case 'rejected':
      if ((event.detail || '').includes('busy')) tally.busy++;
      else tally.refused++;
      break;
    case 'dead_link':
      tally.dead++;
      break;
    case 'started':
      tally.starts.push(event.downtime_ms || 0);
      break;
  }
}

function tallyBy(events, key) {
  const rows = new Map();
  for (const event of events) {
    const name = key(event);
    if (name == null) continue;
    if (!rows.has(name)) rows.set(name, newTally());
    count(rows.get(name), event);
  }
  return rows;
}

function topPlayer(tally) {
  let best = null;
  for (const [player, bytes] of tally.players) if (!best || bytes > best[1]) best = [player, bytes];
  return best ? { text: playerName(best[0]), title: best[0] } : '';
}

function perGB(n, bytes) {
  return bytes > 0 ? (n / (bytes / 1e9)).toFixed(1) : '';
}

function renderUsage() {
  const events = scoped();
  const total = newTally();
  events.forEach((event) => count(total, event));
  const starts = median(total.starts);
  $('usage-tiles').replaceChildren(
    tile('Received by viewers', formatBytes(total.received), formatDuration(total.watchedMS) + ' of viewing'),
    tile('Data from providers', formatBytes(total.served), total.connections + ' connections'),
    tile('Viewer pauses', String(total.pauses), formatDuration(total.pausedMS) + ' in all'),
    tile('Lost streams', String(total.lost), total.interruptions + ' interruptions repaired or not'),
    tile('Median start', starts == null ? '—' : formatSeconds(starts), total.starts.length + ' starts timed'),
  );
  renderChart(events);

  const users = tallyBy(events, (event) => event.user || null);
  fillTable($('users'), [
    { label: 'User' }, { label: 'Requests', num: true }, { label: 'Received', num: true }, { label: 'Viewing time', num: true },
    { label: 'Data from providers', num: true }, { label: 'Pauses', num: true }, { label: 'Paused', num: true },
    { label: 'Lost streams', num: true }, { label: 'Main player' }, { label: 'Last seen' },
  ], [...users].sort((a, b) => b[1].served + b[1].received - a[1].served - a[1].received).map(([name, t]) => [
    name, t.watched, formatBytes(t.received), formatDuration(t.watchedMS), formatBytes(t.served), t.pauses,
    formatDuration(t.pausedMS), t.lost, topPlayer(t), t.last ? formatTime(t.last.toISOString()) : '',
  ]));

  const accounts = tallyBy(events, (event) => event.account || null);
  fillTable($('account-usage'), [
    { label: 'Account' }, { label: 'Connections', num: true }, { label: 'Delivered', num: true }, { label: 'Interruptions', num: true },
    { label: 'Per GB', num: true }, { label: 'Viewer pauses', num: true }, { label: 'Paused', num: true }, { label: 'Lost streams', num: true },
    { label: 'Busy answers', num: true }, { label: 'Refused', num: true }, { label: 'Dead links', num: true },
    { label: 'Median start', num: true }, { label: '90% start under', num: true },
  ], [...accounts].sort((a, b) => b[1].served - a[1].served).map(([name, t]) => {
    const p50 = median(t.starts);
    const p90 = median(t.starts, 0.9);
    return [
      name, t.connections, formatBytes(t.served), t.interruptions, perGB(t.interruptions, t.served), t.pauses,
      formatDuration(t.pausedMS), t.lost, t.busy, t.refused, t.dead, p50 == null ? '' : formatSeconds(p50), p90 == null ? '' : formatSeconds(p90),
    ];
  }));

  const players = tallyBy(events, (event) => event.player || null);
  fillTable($('players'), [
    { label: 'Player', wrap: true }, { label: 'Users', num: true }, { label: 'Requests', num: true }, { label: 'Connections', num: true },
    { label: 'Data from providers', num: true }, { label: 'Interruptions', num: true }, { label: 'Pauses', num: true }, { label: 'Lost streams', num: true },
  ], [...players].sort((a, b) => b[1].served - a[1].served).map(([name, t]) => [
    name, t.users.size, t.watched, t.connections, formatBytes(t.served), t.interruptions, t.pauses, t.lost,
  ]));

  const titles = tallyBy(events, (event) => (event.title ? (event.media || '') + '\u0000' + event.title : null));
  fillTable($('titles'), [
    { label: 'Title', wrap: true }, { label: 'Type' }, { label: 'Users', num: true }, { label: 'Data from providers', num: true },
    { label: 'Interruptions', num: true }, { label: 'Pauses', num: true }, { label: 'Lost streams', num: true },
  ], [...titles].sort((a, b) => b[1].served - a[1].served).slice(0, TOP_TITLES).map(([key, t]) => {
    const [media, title] = key.split('\u0000');
    return [title, MEDIA[media] || media, t.users.size, formatBytes(t.served), t.interruptions, t.pauses, t.lost];
  }));
}

// --- Chart: data from providers per day, stacked by account or by user ----------------------------------------------

const SVG = 'http://www.w3.org/2000/svg';

function svg(tag, attrs) {
  const node = document.createElementNS(SVG, tag);
  for (const [key, value] of Object.entries(attrs || {})) node.setAttribute(key, value);
  return node;
}

// seriesOrder fixes the color of each entity: accounts in the configured order, users by name, among everything loaded,
// so that a filter never repaints a survivor.
function seriesOrder() {
  if (view.groupBy === 'account') {
    const names = view.snapshot ? view.snapshot.accounts.map((account) => account.name) : [];
    view.events.forEach((event) => event.account && !names.includes(event.account) && names.push(event.account));
    return names;
  }
  return [...new Set(view.events.map((event) => event.user).filter(Boolean))].sort();
}

function colorOf(order, name) {
  const slot = order.indexOf(name);
  return slot >= 0 && slot < SERIES_SLOTS ? 'var(--series-' + (slot + 1) + ')' : 'var(--series-other)';
}

function dayKey(date) {
  return date.getFullYear() + '-' + String(date.getMonth() + 1).padStart(2, '0') + '-' + String(date.getDate()).padStart(2, '0');
}

function niceStep(max, ticks) {
  const raw = max / ticks;
  const power = Math.pow(10, Math.floor(Math.log10(raw)));
  const unit = raw / power;
  return (unit <= 1 ? 1 : unit <= 2 ? 2 : unit <= 2.5 ? 2.5 : unit <= 5 ? 5 : 10) * power;
}

function renderChart(events) {
  const order = seriesOrder();
  const nameOf = (event) => {
    const name = view.groupBy === 'account' ? event.account : event.user;
    if (!name) return null;
    return order.indexOf(name) < SERIES_SLOTS ? name : 'Other';
  };
  const days = [];
  const start = periodStart();
  start.setHours(0, 0, 0, 0);
  for (const day = new Date(start); day <= new Date(); day.setDate(day.getDate() + 1)) days.push(dayKey(day));
  const values = new Map(days.map((day) => [day, new Map()]));
  const present = new Set();
  for (const event of events) {
    if (event.kind !== 'served' || !event.bytes) continue;
    const name = nameOf(event);
    const day = values.get(dayKey(event.at));
    if (!name || !day) continue;
    present.add(name);
    day.set(name, (day.get(name) || 0) + event.bytes);
  }
  const series = [...order.filter((name) => present.has(name)).slice(0, SERIES_SLOTS), ...(present.has('Other') ? ['Other'] : [])];
  const colorFor = (name) => (name === 'Other' ? 'var(--series-other)' : colorOf(order, name));

  $('legend').replaceChildren(...(series.length > 1 ? series : []).map((name) => el('span', null, el('i', { style: 'background:' + colorFor(name) }), name)));

  const chart = $('chart');
  const width = Math.max(chart.clientWidth, 320);
  const height = 260;
  const margin = { top: 12, right: 8, bottom: 28, left: 52 };
  const plotWidth = width - margin.left - margin.right;
  const plotHeight = height - margin.top - margin.bottom;
  chart.setAttribute('viewBox', '0 0 ' + width + ' ' + height);
  const totals = days.map((day) => [...values.get(day).values()].reduce((sum, bytes) => sum + bytes, 0));
  const maxGB = Math.max(...totals, 0) / 1e9;
  const step = maxGB > 0 ? niceStep(maxGB, 4) : 1;
  const top = Math.max(step, Math.ceil(maxGB / step) * step);
  const y = (gb) => margin.top + plotHeight - (gb / top) * plotHeight;
  const nodes = [];
  for (let tick = 0; tick <= top + 1e-9; tick += step) {
    nodes.push(svg('line', { x1: margin.left, x2: width - margin.right, y1: y(tick), y2: y(tick), stroke: tick === 0 ? 'var(--axis)' : 'var(--grid)', 'stroke-width': 1 }));
    const label = svg('text', { x: margin.left - 8, y: y(tick) + 4, 'text-anchor': 'end' });
    label.textContent = (step < 1 ? tick.toFixed(1) : String(Math.round(tick))) + ' GB';
    nodes.push(label);
  }
  const band = plotWidth / days.length;
  const barWidth = Math.min(24, band * 0.7);
  const labelEvery = Math.ceil(days.length / Math.max(1, Math.floor(plotWidth / 64)));
  days.forEach((day, index) => {
    const center = margin.left + band * index + band / 2;
    let base = 0;
    const stacked = series.filter((name) => values.get(day).get(name));
    stacked.forEach((name, position) => {
      const gb = values.get(day).get(name) / 1e9;
      const y0 = y(base);
      const y1 = y(base + gb);
      base += gb;
      const gap = position > 0 ? 2 : 0;
      const h = Math.max(y0 - y1 - gap, 0.5);
      const x = center - barWidth / 2;
      const yTop = y0 - gap - h;
      const isTop = position === stacked.length - 1;
      const r = isTop ? Math.min(4, h, barWidth / 2) : 0;
      const d = 'M' + x + ',' + (y0 - gap) + 'V' + (yTop + r) + (r ? 'Q' + x + ',' + yTop + ' ' + (x + r) + ',' + yTop : '') +
        'H' + (x + barWidth - r) + (r ? 'Q' + (x + barWidth) + ',' + yTop + ' ' + (x + barWidth) + ',' + (yTop + r) : '') + 'V' + (y0 - gap) + 'Z';
      nodes.push(svg('path', { d, fill: colorFor(name) }));
    });
    if (index % labelEvery === 0 || index === days.length - 1) {
      const label = svg('text', { x: center, y: height - 8, 'text-anchor': 'middle' });
      const date = new Date(day + 'T12:00:00');
      label.textContent = date.toLocaleDateString([], { month: 'short', day: 'numeric' });
      nodes.push(label);
    }
    const hit = svg('rect', { class: 'hit', x: margin.left + band * index, y: margin.top, width: band, height: plotHeight, tabindex: 0 });
    hit.setAttribute('aria-label', day + ': ' + formatBytes(totals[index]));
    const show = (event) => showDayTooltip(event, hit, day, values.get(day), series, colorFor, totals[index]);
    hit.addEventListener('pointermove', show);
    hit.addEventListener('focus', show);
    hit.addEventListener('pointerleave', hideTooltip);
    hit.addEventListener('blur', hideTooltip);
    nodes.push(hit);
  });
  chart.replaceChildren(...nodes);

  fillTable($('chart-table'), [{ label: 'Day' }, ...series.map((name) => ({ label: name, num: true })), { label: 'Total', num: true }],
    days.map((day, index) => [day, ...series.map((name) => formatBytes(values.get(day).get(name) || 0)), formatBytes(totals[index])]));
}

function showDayTooltip(event, target, day, values, series, colorFor, total) {
  const tooltip = $('tooltip');
  const date = new Date(day + 'T12:00:00').toLocaleDateString([], { weekday: 'short', month: 'short', day: 'numeric' });
  const rows = series.filter((name) => values.get(name)).map((name) =>
    el('div', { class: 'row' }, el('span', { class: 'key', style: 'background:' + colorFor(name) }), el('span', { text: name }), el('b', { text: formatBytes(values.get(name)) })));
  tooltip.replaceChildren(el('div', { class: 'title', text: date }), ...rows, el('div', { class: 'row' }, el('span', { text: 'Total' }), el('b', { text: formatBytes(total) })));
  tooltip.hidden = false;
  const box = target.getBoundingClientRect();
  const x = event.clientX != null && event.type === 'pointermove' ? event.clientX : box.left + box.width / 2;
  const y = event.clientY != null && event.type === 'pointermove' ? event.clientY : box.top + 20;
  const left = Math.min(x + 14, window.innerWidth - tooltip.offsetWidth - 8);
  tooltip.style.left = Math.max(8, left) + 'px';
  tooltip.style.top = Math.max(8, y - tooltip.offsetHeight - 10) + 'px';
}

function hideTooltip() {
  $('tooltip').hidden = true;
}

// --- Problems -----------------------------------------------------------------------------------------------------

function fillKindOptions() {
  const select = $('filter-kind');
  select.replaceChildren(
    el('option', { value: 'problems', text: 'Problems' }),
    el('option', { value: 'all', text: 'All events' }),
    ...Object.entries(KINDS).map(([kind, info]) => el('option', { value: kind, text: info.label })),
  );
  select.value = view.kind;
}

function renderEvents() {
  const search = view.search.trim().toLowerCase();
  const matches = scoped().filter((event) => {
    if (view.kind === 'problems' ? !PROBLEMS.includes(event.kind) : view.kind !== 'all' && event.kind !== view.kind) return false;
    if (!search) return true;
    return [event.title, event.detail, event.player, event.user, event.account].some((value) => (value || '').toLowerCase().includes(search));
  });
  const shown = matches.slice(-MAX_EVENT_ROWS).reverse();
  $('events-count').textContent = matches.length > shown.length ? 'Newest ' + shown.length + ' of ' + matches.length : matches.length + ' events';
  fillTable($('events'), [
    { label: 'Time' }, { label: 'Event' }, { label: 'User' }, { label: 'Account' }, { label: 'Title', wrap: true },
    { label: 'Wait', num: true }, { label: 'Data', num: true }, { label: 'Detail', wrap: true },
  ], shown.map((event) => {
    const info = KINDS[event.kind] || { label: event.kind, level: 'neutral' };
    const wait = event.downtime_ms || event.duration_ms;
    return [
      formatTime(event.time), status(info.level, info.label), { text: event.user || '', title: event.player || '' }, event.account || '',
      { text: event.title || '', title: MEDIA[event.media] || event.media || '' }, wait ? formatSeconds(wait) : '',
      event.bytes ? formatBytes(event.bytes) : '', event.detail || '',
    ];
  }), 'No events match');
}

// --- Controls -----------------------------------------------------------------------------------------------------

function press(group, attribute, value) {
  for (const button of group.querySelectorAll('button')) button.setAttribute('aria-pressed', String(button.dataset[attribute] === String(value)));
}

function wireControls() {
  const period = $('period');
  period.addEventListener('click', (event) => {
    const button = event.target.closest('button');
    if (!button) return;
    const days = Number(button.dataset.days);
    const reload = Math.max(days, 1) > Math.max(view.days, 1);
    view.days = days;
    press(period, 'days', days);
    if (reload) refreshEvents();
    else {
      renderUsage();
      renderEvents();
    }
  });
  const groupBy = $('group-by');
  groupBy.addEventListener('click', (event) => {
    const button = event.target.closest('button');
    if (!button) return;
    view.groupBy = button.dataset.group;
    press(groupBy, 'group', view.groupBy);
    renderChart(scoped());
  });
  $('filter-user').addEventListener('change', (event) => {
    view.user = event.target.value;
    renderUsage();
    renderEvents();
  });
  $('filter-account').addEventListener('change', (event) => {
    view.account = event.target.value;
    renderUsage();
    renderEvents();
  });
  $('filter-kind').addEventListener('change', (event) => {
    view.kind = event.target.value;
    renderEvents();
  });
  $('filter-search').addEventListener('input', (event) => {
    view.search = event.target.value;
    renderEvents();
  });
  let resizing;
  window.addEventListener('resize', () => {
    clearTimeout(resizing);
    resizing = setTimeout(() => renderChart(scoped()), 150);
  });
  press(period, 'days', view.days);
  press(groupBy, 'group', view.groupBy);
}

async function start() {
  fillKindOptions();
  wireControls();
  await refreshState();
  await refreshEvents();
  setInterval(refreshState, STATE_EVERY_MS);
  setInterval(refreshEvents, EVENTS_EVERY_MS);
}

start();
