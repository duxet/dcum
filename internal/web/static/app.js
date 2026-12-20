'use strict';

const LEVELS = ['patch', 'minor', 'major'];

const table = document.getElementById('table');
const saveButton = document.getElementById('save');
const refreshButton = document.getElementById('refresh');
const updatesOnly = document.getElementById('updates-only');
const progress = document.getElementById('progress');
const summary = document.getElementById('summary');
const empty = document.getElementById('empty');
const banner = document.getElementById('banner');
const skippedBox = document.getElementById('skipped');
const toastBox = document.getElementById('toast');

let state = null; // last state sent by the server
let receivedAt = 0; // when it arrived, to tell how old its results are now
let openedPage = true; // until the first state arrives
let layout = ''; // the files and services the rows were built for
const rows = new Map(); // image id -> { tr, sig }; sig is the image the row shows
const busy = new Map(); // image id -> selection requests not yet answered
const openReports = new Set(); // "id version" of the breaking-change reports shown in full
let selections = Promise.resolve(); // sends selection requests one at a time, in order
let connected = false;
let saving = false;
let toastTimer;

function el(tag, props = {}, ...children) {
  const node = Object.assign(document.createElement(tag), props);
  node.append(...children);
  return node;
}

function plural(n, word) {
  return `${n} ${word}${n === 1 ? '' : 's'}`;
}

function hasUpdates(img) {
  return LEVELS.some((level) => img.updates[level]);
}

function render(next) {
  state = next;
  receivedAt = Date.now();
  document.title = `dcum · ${state.root}`;
  document.getElementById('root').textContent = state.root;

  const nextLayout = JSON.stringify([state.showContainer, state.images.map((img) => [img.id, img.file, img.service])]);
  if (nextLayout !== layout) {
    layout = nextLayout;
    buildTable();
  }
  for (const img of state.images) renderRow(img);
  applyFilter();
  renderToolbar();
  renderSkipped();
}

// renderSkipped lists the compose files that couldn't be read.
function renderSkipped() {
  const { skipped } = state;
  skippedBox.hidden = skipped.length === 0;
  const title = skipped.length === 1 ? "1 compose file couldn't be read:" : `${skipped.length} compose files couldn't be read:`;
  skippedBox.replaceChildren(el('strong', { textContent: title }), el('ul', {}, ...skipped.map((text) => el('li', { textContent: text }))));
}

// buildTable creates a tbody per compose file and an empty row per image.
function buildTable() {
  const headers = ['Service', 'Image', 'Current', 'Update'];
  if (state.showContainer) headers.splice(1, 0, 'Container');
  table.tHead.replaceChildren(el('tr', {}, ...headers.map((text) => el('th', { scope: 'col', textContent: text }))));
  for (const tbody of [...table.tBodies]) tbody.remove();
  rows.clear();

  const groups = new Map(); // file -> tbody
  for (const img of state.images) {
    let tbody = groups.get(img.file);
    if (!tbody) {
      const count = state.images.filter((other) => other.file === img.file).length;
      const header = el('th', { colSpan: headers.length, scope: 'colgroup' },
        el('span', { className: 'file', textContent: img.file }),
        el('span', { className: 'count', textContent: plural(count, 'service') }));
      tbody = el('tbody', {}, el('tr', { className: 'group' }, header));
      tbody.dataset.file = img.file;
      groups.set(img.file, tbody);
      table.append(tbody);
    }
    const tr = el('tr');
    tr.dataset.id = img.id;
    tbody.append(tr);
    rows.set(img.id, { tr, sig: '' });
  }
}

// renderRow redraws a row when its image changed, keeping keyboard focus. It
// leaves the row alone while the user's selections are on their way, so that
// state from before them doesn't undo the latest choice.
function renderRow(img) {
  const row = rows.get(img.id);
  const sig = JSON.stringify(img);
  if (row.sig === sig || busy.has(img.id)) return;
  row.sig = sig;

  const { tr } = row;
  const active = document.activeElement;
  const focused = tr.contains(active) ? active.value : undefined;

  const cells = [el('td', { className: 'service', textContent: img.service })];
  if (state.showContainer) cells.push(el('td', { className: 'mono container', textContent: img.container ?? '' }));
  // Long image names may wrap after a slash, but never inside a word.
  const imageParts = img.image.split(/(?<=\/)/).flatMap((part, i) => (i ? [el('wbr'), part] : [part]));
  cells.push(el('td', { className: 'mono image' }, ...imageParts), currentCell(img), updateCell(img));
  tr.replaceChildren(...cells);

  const level = LEVELS.find((l) => img.selected && img.updates[l] === img.selected);
  if (level) tr.dataset.level = level;
  else delete tr.dataset.level;

  if (focused !== undefined) {
    const inputs = [...tr.querySelectorAll('input')];
    (inputs.find((input) => input.value === focused) ?? inputs.find((input) => input.checked))?.focus();
  }
}

function currentCell(img) {
  const td = el('td', { className: 'current' }, el('span', { className: 'version', textContent: img.current, title: img.current }));
  if (img.envVar) {
    td.append(el('span', { className: 'tag', textContent: 'env', title: `Set by ${img.envVar} in ${img.envFile}` }));
  }
  if (img.digest) {
    td.append(el('span', { className: 'tag', textContent: 'digest', title: `Pinned to ${img.digest}. Saving pins the new version to its digest.` }));
  }
  return td;
}

function updateCell(img) {
  const td = el('td', { className: 'update' });
  if (img.status === 'pending') {
    td.append(el('span', { className: 'status', textContent: 'Waiting…' }));
  } else if (img.status === 'checking') {
    td.append(el('span', { className: 'status' }, el('span', { className: 'spinner' }), 'Checking…'));
  } else if (img.status === 'not-version') {
    td.append(el('span', {
      className: 'status',
      textContent: 'Not a version',
      title: img.error,
    }));
  } else if (img.status === 'failed') {
    td.append(
      el('span', { className: 'status failed', textContent: 'Check failed' }),
      el('span', { className: 'error-detail', textContent: img.error, title: img.error }),
    );
  } else if (!hasUpdates(img)) {
    td.append(el('span', { className: 'status', textContent: 'No updates' }));
  } else {
    const choices = el('div', { className: 'choices' }, choice(img, 'keep', ''));
    choices.setAttribute('role', 'radiogroup');
    choices.setAttribute('aria-label', `Version of ${img.service}`);
    for (const level of LEVELS) {
      if (img.updates[level]) choices.append(choice(img, level, img.updates[level]));
    }
    td.append(choices);
    if (img.breaking) td.append(breakingReport(img));
  }
  return td;
}

const RISKS = {
  none: { label: 'No impact on this setup', icon: '✓' },
  review: { label: 'Review before updating', icon: '⚠' },
  breaking: { label: 'Breaking', icon: '✗' },
};

// breakingReport shows the breaking-change check of the selected update, or
// a button that starts it.
function breakingReport(img) {
  const { breaking } = img;
  const box = el('div', { className: 'breaking' });
  if (breaking.status === 'checking') {
    box.append(el('span', { className: 'status' }, el('span', { className: 'spinner' }), 'Claude is reading the release notes…'));
  } else if (breaking.status === 'failed') {
    box.append(
      el('span', { className: 'status failed', textContent: 'Breaking-change check failed' }),
      el('button', { type: 'button', className: 'link', textContent: 'Try again', value: 'breaking' }),
      el('span', { className: 'error-detail', textContent: breaking.error, title: breaking.error }),
    );
  } else if (breaking.status === 'done') {
    const risk = RISKS[breaking.risk] ?? RISKS.review;
    const findings = breaking.findings ?? [];
    const key = `${img.id} ${img.selected}`;
    const details = el('details', { className: `report risk-${breaking.risk}`, open: openReports.has(key) });
    details.addEventListener('toggle', () => {
      if (details.open) openReports.add(key);
      else openReports.delete(key);
    });
    const label = findings.length ? `${risk.label}: ${plural(findings.length, 'change')}` : risk.label;
    details.append(el('summary', {}, el('span', { className: 'risk', textContent: `${risk.icon} ${label}` })));
    details.append(el('p', { className: 'report-summary', textContent: breaking.summary }));
    if (findings.length) {
      details.append(el('ol', {}, ...findings.map((f) => el('li', {},
        el('p', { className: 'change', textContent: f.change }),
        el('p', {}, el('strong', { textContent: 'Affects: ' }), f.impact),
        el('p', {}, el('strong', { textContent: 'To do: ' }), f.action),
        f.source ? el('p', {}, link(f.source)) : '',
      ))));
    }
    if (breaking.sources?.length) {
      details.append(el('p', { className: 'sources' }, 'Read: ', ...breaking.sources.flatMap((url, i) => (i ? [', ', link(url)] : [link(url)]))));
    }
    details.append(el('p', {
      className: 'meta',
      textContent: `Checked by ${breaking.model}, using ${breaking.inputTokens.toLocaleString()} input and ${breaking.outputTokens.toLocaleString()} output tokens. Claude can make mistakes: check the sources before a risky update.`,
    }));
    box.append(details);
  } else {
    box.append(el('button', { type: 'button', className: 'link', textContent: 'Check for breaking changes', value: 'breaking' }));
  }
  return box;
}

// link returns a link to url, if it's a web address, or else the text.
function link(url) {
  if (!/^https?:\/\//i.test(url)) return url;
  return el('a', { href: url, textContent: url, target: '_blank', rel: 'noopener noreferrer' });
}

function choice(img, level, version) {
  const keep = level === 'keep';
  const chip = el('span', { className: 'chip', title: keep ? `Keep ${img.current}` : `${version} (${level} update)` },
    el('span', { className: 'ver', textContent: keep ? 'Keep' : version }));
  if (!keep) chip.append(el('span', { className: 'level', textContent: level }));
  const input = el('input', { type: 'radio', name: `version-${img.id}`, value: version, checked: img.selected === version });
  return el('label', { className: `choice ${level}` }, input, chip);
}

function applyFilter() {
  const only = updatesOnly.checked;
  const shownFiles = new Set();
  for (const img of state.images) {
    const shown = !only || hasUpdates(img);
    rows.get(img.id).tr.hidden = !shown;
    if (shown) shownFiles.add(img.file);
  }
  for (const tbody of table.tBodies) tbody.hidden = !shownFiles.has(tbody.dataset.file);

  let message = '';
  if (state.images.length === 0) {
    message = `No images found in compose files under ${state.root}.`;
  } else if (shownFiles.size === 0) {
    message = state.checking ? 'No updates found yet…' : 'No updates available.';
  }
  empty.textContent = message;
  empty.hidden = !message;
  table.hidden = Boolean(message);
}

function renderToolbar() {
  const { images, checking, done, total } = state;
  const selected = images.filter((img) => img.selected).length;
  saveButton.textContent = selected ? `Save ${plural(selected, 'update')}` : 'Save';
  saveButton.disabled = !connected || saving || checking || selected === 0;
  saveButton.title = checking && selected ? 'Wait for the update check to finish' : '';
  refreshButton.disabled = !connected || checking || images.length === 0;

  progress.hidden = !checking;
  progress.firstElementChild.style.width = `${total ? (100 * done) / total : 0}%`;
  progress.setAttribute('aria-valuemax', total);
  progress.setAttribute('aria-valuenow', done);

  if (images.length === 0) {
    summary.textContent = '';
    return;
  }
  const parts = [`${plural(images.length, 'service')} in ${plural(new Set(images.map((img) => img.file)).size, 'file')}`];
  if (checking) {
    parts.push(`Checking for updates… ${done} of ${total}`);
  } else {
    const withUpdates = images.filter(hasUpdates).length;
    const failed = images.filter((img) => img.status === 'failed').length;
    const breaking = images.filter((img) => img.breaking?.risk === 'breaking').length;
    parts.push(withUpdates ? `${plural(withUpdates, 'service')} with updates` : 'no updates');
    if (breaking) parts.push(`${plural(breaking, 'selected update')} breaking`);
    if (failed) parts.push(`${plural(failed, 'check')} failed`);
    parts.push(`checked ${ago(state.checkedAgo + (Date.now() - receivedAt) / 1000)}`);
  }
  summary.textContent = parts.join(' · ');
}

function ago(seconds) {
  const minutes = Math.floor(seconds / 60);
  const hours = Math.floor(minutes / 60);
  if (minutes < 1) return 'just now';
  if (hours < 1) return `${minutes} min ago`;
  if (hours < 48) return `${plural(hours, 'hour')} ago`;
  return `${plural(Math.floor(hours / 24), 'day')} ago`;
}

function toast(message, isError = false) {
  toastBox.textContent = message;
  toastBox.classList.toggle('error', isError);
  toastBox.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { toastBox.hidden = true; }, isError ? 8000 : 4000);
}

async function api(method, path, body) {
  const options = { method };
  if (body !== undefined) {
    options.headers = { 'Content-Type': 'application/json' };
    options.body = JSON.stringify(body);
  }
  const res = await fetch(path, options);
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || `${res.status} ${res.statusText}`.trim());
  return data;
}

table.addEventListener('click', async (event) => {
  const button = event.target.closest('button[value="breaking"]');
  if (!button) return;
  const id = Number(button.closest('tr').dataset.id);
  button.disabled = true;
  try {
    await selections; // check the version the server has selected
    await api('POST', `api/images/${id}/breaking`);
  } catch (err) {
    toast(`Couldn't check for breaking changes: ${err.message}`, true);
    button.disabled = false;
  }
});

table.addEventListener('change', (event) => {
  const id = Number(event.target.closest('tr').dataset.id);
  const selected = event.target.value;
  busy.set(id, (busy.get(id) ?? 0) + 1);
  selections = selections.then(async () => {
    try {
      await api('PUT', `api/images/${id}`, { selected });
      const img = state.images.find((i) => i.id === id);
      if (img) img.selected = selected; // the event stream confirms it shortly
    } catch (err) {
      toast(`Couldn't select ${selected || 'the current version'}: ${err.message}`, true);
      const row = rows.get(id);
      if (row) row.sig = ''; // redraw the row to undo the click
    }
    const left = busy.get(id) - 1;
    if (left > 0) {
      busy.set(id, left);
    } else {
      busy.delete(id);
      render(state);
    }
  });
});

// refresh scans the compose files again and checks all images.
async function refresh() {
  refreshButton.disabled = true;
  try {
    await selections;
    await api('POST', 'api/check');
  } catch (err) {
    toast(`Couldn't refresh: ${err.message}`, true);
    renderToolbar();
  }
}

refreshButton.addEventListener('click', refresh);
setInterval(() => state && renderToolbar(), 15 * 1000); // keeps "checked … ago" current

saveButton.addEventListener('click', async () => {
  saving = true;
  renderToolbar();
  try {
    await selections; // save the choices still on their way
    const { saved } = await api('POST', 'api/save');
    toast(`Saved ${plural(saved, 'update')}.`);
  } catch (err) {
    toast(`Couldn't save: ${err.message}`, true);
  } finally {
    saving = false;
    renderToolbar();
  }
});

updatesOnly.addEventListener('change', () => {
  if (state) applyFilter();
});

const events = new EventSource('api/events');
events.onopen = () => {
  connected = true;
  banner.hidden = true;
};
events.onmessage = (event) => {
  render(JSON.parse(event.data));
  // Results that are older than the registry cache keeps them get refreshed
  // when the page opens, but not when it reconnects.
  if (openedPage) {
    openedPage = false;
    if (state.stale) refresh();
  }
};
events.onerror = () => {
  connected = false;
  banner.textContent = events.readyState === EventSource.CLOSED
    ? 'Disconnected from dcum. Reload the page to try again.'
    : "Can't reach dcum. Is it still running? Retrying…";
  banner.hidden = false;
  if (state) renderToolbar();
};
