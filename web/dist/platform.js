// Sources, accounts with packages, and the channel builder.
(() => {
  const { $, api, esc, fmtTime, fmtDur, pages, refresh } = window.diffuse;
  const send = (path, method, body) => api(path, { method, ...(body === undefined ? {} : { body: JSON.stringify(body) }) });
  // Runs a dialog's button: disabled while it works, errors shown in the dialog.
  const submit = (button, error, busy, fn) => $(button).addEventListener('click', async (e) => {
    e.preventDefault();
    const b = $(button);
    if (!b.form.reportValidity()) return;
    const label = b.textContent;
    b.disabled = true;
    b.textContent = busy;
    $(error).textContent = '';
    try {
      await fn();
      b.closest('dialog').close();
      refresh();
    } catch (err) {
      $(error).textContent = err.message;
      $(error).scrollIntoView({ block: 'nearest' });
    } finally {
      b.disabled = false;
      b.textContent = label;
    }
  });
  const act = (attribute, fn) => document.body.addEventListener('click', async (e) => {
    const b = e.target.closest(`[data-${attribute}]`);
    if (!b) return;
    try { await fn(b.getAttribute('data-' + attribute), b); } catch (err) { alert(err.message); }
  });

  // MARK: Sources

  let providers = [];
  let kinds = [];
  let editing = null;
  const kindOf = (id) => kinds.find((k) => k.kind === id) || {};

  pages.sources = async () => {
    const data = await api('/providers');
    providers = data.providers;
    kinds = data.kinds;
    $('#sources-open').hidden = !data.open;
    $('#sources').innerHTML = providers.length ? providers.map((p) => {
      const k = kindOf(p.kind);
      const what = k.channels ? `${p.items} channels` : p.kind === 'folder' || p.kind === 'jellyfin' ? `${p.items} videos` : '';
      const state = p.busy ? '<span class="badge gold">READING</span>' : p.error ? '<span class="badge bad">PROBLEM</span>' : '<span class="badge ok">CONNECTED</span>';
      return `<div class="item"><div class="tile">${esc(k.name?.[0] || '?')}</div><div class="grow">
        <div class="title">${esc(p.name)} ${state}</div>
        <div class="sub">${esc([p.name === k.name ? '' : k.name, what, p.url, p.checkedAt && !p.busy ? 'checked ' + fmtTime(p.checkedAt) : ''].filter(Boolean).join(' · '))}</div>
        ${p.error ? `<div class="sub bad">${esc(p.error)}</div>` : ''}</div>
        <button data-refresh-source="${p.id}" ${p.busy ? 'disabled' : ''}>Refresh</button><button data-edit-source="${p.id}">Edit</button><button class="ghost danger" data-remove-source="${p.id}">Remove</button></div>`;
    }).join('') : '<div class="empty">Nothing is connected yet.</div>';
  };

  function showSourceKind() {
    const k = kindOf($('#so-kind').value);
    $('#so-about').textContent = k.about || '';
    $('#so-name').placeholder = k.name || '';
    $('#so-url').placeholder = k.address || '';
    $('#so-url-label').textContent = k.kind === 'folder' ? 'Folder on this server' : k.kind === 'iptv' ? 'Playlist (M3U)' : 'Address';
    $('#so-guide-row').hidden = !k.guide || k.kind === 'xtream';
    $('#so-user-row').hidden = k.signIn !== 'password' && k.signIn !== 'optional';
    $('#so-secret-row').hidden = !k.signIn;
    $('#so-secret-label').textContent = k.signIn === 'key' ? 'API key' : k.signIn === 'optional' ? 'Password (if it has one)' : 'Password';
    $('#so-secret').placeholder = editing?.hasSecret ? 'Unchanged' : '';
    $('#so-channels').hidden = !k.channels;
    $('#so-everyone-row').hidden = !['jellyfin', 'calibre', 'pinepods', 'radio'].includes(k.kind);
    $('#so-packages-row').hidden = $('#so-quotes-row').hidden = k.kind !== 'jellyfin';
  }
  $('#so-kind').addEventListener('change', () => { $('#so-everyone').checked = $('#so-kind').value !== 'pinepods'; showSourceKind(); });

  function openSource(p) {
    editing = p;
    $('#source-form').reset();
    $('#so-error').textContent = '';
    $('#so-title').textContent = p ? 'Edit ' + p.name : 'Add Source';
    $('#so-submit').textContent = p ? 'Save' : 'Connect';
    $('#so-kind').innerHTML = kinds.map((k) => `<option value="${k.kind}">${esc(k.name)}</option>`).join('');
    $('#so-kind-row').hidden = !!p;
    $('#so-everyone').checked = p ? p.everyone : true;
    if (p) {
      $('#so-kind').value = p.kind;
      $('#so-name').value = p.name;
      $('#so-url').value = p.url;
      $('#so-guide').value = p.guide || '';
      $('#so-user').value = p.user || '';
      $('#so-include').value = p.include || '';
      $('#so-exclude').value = p.exclude || '';
      $('#so-first').value = p.firstNumber || '';
      $('#so-packages').checked = !!p.syncPackages;
      $('#so-quotes').checked = !!p.quotes;
    }
    showSourceKind();
    $('#source-dialog').showModal();
  }
  $('#new-source').addEventListener('click', async () => { if (!kinds.length) await pages.sources(); openSource(null); });
  act('edit-source', (id) => openSource(providers.find((p) => p.id === id)));
  act('refresh-source', async (id) => { await send(`/providers/${id}/refresh`, 'POST'); refresh(); });
  act('remove-source', async (id) => {
    const p = providers.find((x) => x.id === id);
    const also = kindOf(p.kind).channels ? ' Its channels go too; recordings stay.' : p.kind === 'jellyfin' ? ' People who sign in with Jellyfin can\'t until it\'s back.' : '';
    if (!confirm(`Remove ${p.name}?${also}`)) return;
    await send(`/providers/${id}`, 'DELETE');
    refresh();
  });
  submit('#so-submit', '#so-error', 'Checking…', async () => {
    const body = {
      name: $('#so-name').value, url: $('#so-url').value, guide: $('#so-guide').value, user: $('#so-user').value, secret: $('#so-secret').value,
      include: $('#so-include').value, exclude: $('#so-exclude').value, firstNumber: parseInt($('#so-first').value, 10) || 0,
      everyone: $('#so-everyone').checked, quotes: $('#so-quotes').checked, syncPackages: $('#so-packages').checked,
    };
    if (editing) await send(`/providers/${editing.id}`, 'PATCH', body); else await send('/providers', 'POST', { kind: $('#so-kind').value, ...body });
  });

  // MARK: Accounts and packages

  let people = { accounts: [], packages: [], managed: false };
  let account = null;

  pages.accounts = async () => {
    people = await api('/accounts');
    $('#edit-packages').hidden = people.managed;
    $('#new-account').disabled = people.open;
    $('#packages').innerHTML = (people.managed ? '<div class="note" style="margin:0">Packages and who has them come from Jellyfin (Dashboard › Live TV Packages). Changes there are here within five minutes.</div>' : '') +
      (people.packages.length ? people.packages.map((p) => `<div class="item"><div class="grow"><div class="title">${esc(p.name)}</div><div class="sub">Channels ${esc(p.channels)}</div></div>
        <span class="muted small">${people.accounts.filter((a) => !a.disabled && (a.admin || a.allChannels || a.packages.some((x) => x.toLowerCase() === p.name.toLowerCase()))).length} people</span></div>`).join('')
        : '<div class="empty">No packages: every account sees every channel.</div>');
    $('#accounts').innerHTML = people.accounts.length ? people.accounts.map((a) => `
      <div class="item"><div class="tile">${esc(a.name.slice(0, 1).toUpperCase())}</div><div class="grow">
        <div class="title">${esc(a.name)} ${a.admin ? '<span class="badge gold">ADMINISTRATOR</span>' : ''} ${a.disabled ? '<span class="badge bad">DISABLED</span>' : ''}</div>
        <div class="sub">${a.jellyfin ? 'Jellyfin · ' : ''}${a.admin || a.allChannels ? 'Every channel' : a.packages.length ? 'Basic + ' + esc(a.packages.join(', ')) : 'Basic'}</div></div>
        <button data-edit-account="${esc(a.id)}">Edit</button>${a.jellyfin && !a.disabled ? '' : `<button class="ghost danger" data-remove-account="${esc(a.id)}">Remove</button>`}</div>`).join('')
      : `<div class="empty">${people.open ? 'Set a password on this server (PASSWORD) to add accounts.' : 'No accounts yet. Add one here, or connect Jellyfin under Sources and its users can sign in.'}</div>`;
  };

  function openAccount(a) {
    account = a;
    $('#account-form').reset();
    $('#ac-error').textContent = '';
    $('#ac-title').textContent = a ? a.name : 'Add Account';
    $('#ac-name-row').hidden = $('#ac-password-row').hidden = !!a?.jellyfin;
    $('#ac-name').value = a ? a.name : '';
    $('#ac-password').required = !a;
    $('#ac-password').placeholder = a ? 'Unchanged' : 'At least 8 characters';
    $('#ac-packages-row').hidden = !people.packages.length || (people.managed && a?.jellyfin);
    $('#ac-packages').innerHTML = people.packages.map((p) => `<label><input type="checkbox" value="${esc(p.name)}" ${a?.packages.includes(p.name) ? 'checked' : ''}> ${esc(p.name)}</label>`).join('');
    $('#ac-admin').checked = !!a?.admin;
    $('#account-dialog').showModal();
  }
  $('#new-account').addEventListener('click', async () => { await pages.accounts(); openAccount(null); });
  act('edit-account', (id) => openAccount(people.accounts.find((a) => a.id === id)));
  act('remove-account', async (id) => {
    if (!confirm(`Remove ${people.accounts.find((a) => a.id === id).name}? They are signed out everywhere.`)) return;
    await send(`/accounts/${encodeURIComponent(id)}`, 'DELETE');
    refresh();
  });
  submit('#ac-submit', '#ac-error', 'Saving…', async () => {
    const body = { admin: $('#ac-admin').checked };
    if (!account?.jellyfin) {
      body.name = $('#ac-name').value;
      if ($('#ac-password').value) body.password = $('#ac-password').value;
    }
    if (!$('#ac-packages-row').hidden) body.packages = [...document.querySelectorAll('#ac-packages input:checked')].map((x) => x.value);
    if (account) await send(`/accounts/${encodeURIComponent(account.id)}`, 'PATCH', body); else await send('/accounts', 'POST', body);
  });

  const packageLine = (p = {}) => {
    const line = document.createElement('div');
    line.className = 'line';
    line.innerHTML = `<input class="name" placeholder="premium" aria-label="Package name" value="${esc(p.name)}"><input class="q" placeholder="200-299, 500-599" aria-label="Channels" value="${esc(p.channels)}"><button type="button" class="ghost danger" data-drop>Remove</button>`;
    $('#pk-lines').append(line);
  };
  $('#edit-packages').addEventListener('click', () => {
    $('#pk-lines').innerHTML = '';
    $('#pk-error').textContent = '';
    people.packages.forEach(packageLine);
    if (!people.packages.length) packageLine();
    $('#packages-dialog').showModal();
  });
  $('#pk-add').addEventListener('click', () => packageLine());
  submit('#pk-submit', '#pk-error', 'Saving…', () => send('/packages', 'PUT', {
    packages: [...document.querySelectorAll('#pk-lines .line')].map((l) => ({ name: l.querySelector('.name').value.trim(), channels: l.querySelector('.q').value.trim() })).filter((p) => p.name || p.channels),
  }));
  document.body.addEventListener('click', (e) => {
    const b = e.target.closest('[data-drop]');
    if (!b) return;
    b.closest('.line').remove();
    if (b.closest('#station-dialog') || $('#station-dialog').open) syncNames();
  });

  // MARK: Channel builder

  const days = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
  let stations = [];
  let station = null;

  pages.builder = async () => {
    stations = await api('/stations');
    $('#stations').innerHTML = stations.length ? stations.map((s) => `
      <div class="item">${s.logo ? `<img src="${esc(s.logo)}" alt="" class="tile" style="object-fit:contain;background:#fff">` : `<div class="tile">${esc(s.number)}</div>`}<div class="grow">
        <div class="title">${esc(s.number)} · ${esc(s.name)} ${s.status.onAir ? '<span class="badge live">WATCHED NOW</span>' : ''}</div>
        <div class="sub">${s.status.now ? 'On now: ' + esc(s.status.now) : 'Nothing on now'}${s.status.until ? ' · planned until ' + fmtTime(s.status.until) : ''}</div>
        ${s.status.error ? `<div class="sub bad">${esc(s.status.error)}</div>` : ''}</div>
        <button data-watch-live="${s.id}">Watch</button><button data-edit-station="${s.id}">Edit</button><button class="ghost" data-reset-station="${s.id}">Start Over</button><button class="ghost danger" data-remove-station="${s.id}">Remove</button></div>`).join('')
      : '<div class="empty">No channels built yet. Connect Jellyfin or a folder of videos under Sources first.</div>';
  };

  const lines = (sel) => [...document.querySelectorAll(sel + ' .line')];
  const names = () => lines('#ch-collections').map((l) => l.querySelector('.name').value.trim()).filter(Boolean);
  const options = (chosen, none) => (none ? `<option value="">${none}</option>` : '') + names().map((n) => `<option ${n === chosen ? 'selected' : ''}>${esc(n)}</option>`).join('');
  // Keeps the collection pickers in step while collections are added, renamed or removed.
  function syncNames(renamed = {}) {
    document.querySelectorAll('#ch-rotation select, #ch-slots select, #ch-filler').forEach((el) => {
      const chosen = renamed[el.value] ?? el.value;
      el.innerHTML = options(chosen, el.id === 'ch-filler' ? 'Nothing' : '');
    });
  }
  function addLine(sel, html) {
    const line = document.createElement('div');
    line.className = 'line';
    line.innerHTML = html + '<button type="button" class="ghost danger" data-drop aria-label="Remove">✕</button>';
    $(sel).append(line);
    return line;
  }
  async function found(line) {
    const query = line.querySelector('.q').value.trim();
    const out = line.querySelector('.found');
    out.classList.remove('bad');
    if (!query) { out.textContent = ''; return; }
    try {
      const x = await api('/library/search?q=' + encodeURIComponent(query));
      if (line.querySelector('.q').value.trim() !== query) return; // typed on
      const shown = [...new Set(x.sample.map((i) => i.show || i.title))].slice(0, 5).join(', ');
      const from = line.querySelector('.order').value === 'shuffle' ? '' : line.querySelector('.start').value.trim();
      const start = from && x.count ? await api(`/library/search?q=${encodeURIComponent(query)}&start=${encodeURIComponent(from)}`) : null;
      out.textContent = x.count ? `${x.count} videos, ${fmtDur(x.seconds)}: ${shown}${x.count > x.sample.length ? '…' : ''}` : 'Finds nothing';
      if (start?.startFound) out.textContent += `. Starts at ${start.start.show ? `${start.start.show} S${start.start.season}E${start.start.episode}, ` : ''}${start.start.title}`;
      else if (start) out.textContent += `. Has no ${from} to start at`;
      out.classList.toggle('bad', !x.count || (start && !start.startFound));
    } catch (err) {
      out.textContent = err.message;
      out.classList.add('bad');
    }
  }
  function addCollection(c = { key: '', query: '', order: 'chronological' }) {
    const line = addLine('#ch-collections', `<input class="name" placeholder="Name" aria-label="Collection name" value="${esc(c.key)}"><input class="q" placeholder='show:"Name of a show"' aria-label="Search" spellcheck="false" value="${esc(c.query)}">
      <select class="order" aria-label="Order"><option value="chronological">In order</option><option value="shuffle" ${c.order === 'shuffle' ? 'selected' : ''}>Shuffled</option></select>
      <input class="start" placeholder="Start at S01E01" aria-label="Start at episode" title="The episode it begins with, like S15E04, or a title. Empty: the first." spellcheck="false" value="${esc(c.start)}">`);
    const order = line.querySelector('.order');
    const showStart = () => { line.querySelector('.start').hidden = order.value === 'shuffle'; };
    order.addEventListener('change', () => { showStart(); found(line); });
    showStart();
    line.insertAdjacentHTML('beforeend', '<div class="found"></div>');
    let before = c.key;
    line.querySelector('.name').addEventListener('input', (e) => { const now = e.target.value.trim(); syncNames(before ? { [before]: now } : {}); before = now; });
    let timer;
    line.querySelectorAll('.q, .start').forEach((el) => el.addEventListener('input', () => { clearTimeout(timer); timer = setTimeout(() => found(line), 350); }));
    found(line);
  }
  const play = (p) => `<select class="pick" aria-label="Collection">${options(p.collection)}</select><label class="times"><input class="count" type="number" min="1" max="50" value="${p.count || 1}"> in a row</label>`;
  const addPlay = (p = { count: 1 }) => addLine('#ch-rotation', play(p));
  function addSlot(s = { weekdays: [1, 2, 3, 4, 5], at: '20:00', count: 1 }) {
    addLine('#ch-slots', `<input type="time" aria-label="Time" value="${esc(s.at)}" required>${play(s)}<span class="days">${days.map((d, i) => `<label><input type="checkbox" value="${i}" ${s.weekdays.includes(i) ? 'checked' : ''}> ${d}</label>`).join('')}</span>`);
  }
  const showExtras = () => { $('#ch-breaks-row').hidden = !$('#ch-breaks').checked; $('#ch-mark-row').hidden = !$('#ch-mark').checked; };
  $('#ch-breaks').addEventListener('change', showExtras);
  $('#ch-mark').addEventListener('change', () => { if (!$('#ch-image').value) $('#ch-image').value = $('#ch-logo').value; showExtras(); });
  $('#ch-add-collection').addEventListener('click', () => addCollection());
  $('#ch-add-play').addEventListener('click', () => addPlay());
  $('#ch-add-slot').addEventListener('click', () => addSlot());

  function openStation(s) {
    station = s;
    $('#station-form').reset();
    $('#ch-error').textContent = '';
    ['#ch-collections', '#ch-rotation', '#ch-slots'].forEach((x) => { $(x).innerHTML = ''; });
    $('#ch-title').textContent = s ? 'Edit ' + s.name : 'Build Channel';
    $('#ch-zone').value = s?.timeZone || Intl.DateTimeFormat().resolvedOptions().timeZone;
    if (s) {
      $('#ch-number').value = s.number;
      $('#ch-name').value = s.name;
      $('#ch-group').value = s.group || '';
      $('#ch-logo').value = s.logo || '';
      s.collections.forEach(addCollection);
      s.rotation.forEach(addPlay);
      (s.slots || []).forEach(addSlot);
      $('#ch-align').value = s.align || 0;
      $('#ch-breaks').checked = !!s.breaks;
      if (s.breaks) { $('#ch-seconds').value = s.breaks.seconds; $('#ch-every').value = s.breaks.every; }
      $('#ch-mark').checked = !!s.watermark;
      if (s.watermark) {
        $('#ch-image').value = s.watermark.image;
        $('#ch-corner').value = s.watermark.position;
        $('#ch-width').value = s.watermark.width;
        $('#ch-opacity').value = Math.round(s.watermark.opacity * 100);
      }
    } else {
      addCollection({ key: 'Shows', query: '', order: 'chronological' });
      addPlay({ collection: 'Shows', count: 1 });
    }
    $('#ch-filler').innerHTML = options(s?.filler, 'Nothing');
    showExtras();
    $('#station-dialog').showModal();
  }
  $('#new-station').addEventListener('click', () => openStation(null));
  act('edit-station', (id) => openStation(stations.find((s) => s.id === id)));
  act('reset-station', async (id) => {
    if (!confirm('Start every collection over, now? Those with a starting episode begin there.')) return;
    await send(`/stations/${id}/reset`, 'POST');
    refresh();
  });
  act('remove-station', async (id) => {
    if (!confirm(`Remove ${stations.find((s) => s.id === id).name}? The videos and any recordings stay.`)) return;
    await send(`/stations/${id}`, 'DELETE');
    refresh();
  });
  submit('#ch-submit', '#ch-error', 'Saving…', async () => {
    const picked = (l) => ({ collection: l.querySelector('.pick').value, count: parseInt(l.querySelector('.count').value, 10) || 1 });
    const body = {
      number: $('#ch-number').value, name: $('#ch-name').value, group: $('#ch-group').value.trim(), logo: $('#ch-logo').value.trim(), timeZone: $('#ch-zone').value.trim(),
      collections: lines('#ch-collections').map((l) => ({ key: l.querySelector('.name').value.trim(), query: l.querySelector('.q').value.trim(), order: l.querySelector('.order').value,
        start: l.querySelector('.order').value === 'shuffle' ? '' : l.querySelector('.start').value.trim() })),
      rotation: lines('#ch-rotation').map(picked),
      slots: lines('#ch-slots').map((l) => ({ ...picked(l), at: l.querySelector('input[type=time]').value, weekdays: [...l.querySelectorAll('.days input:checked')].map((x) => +x.value) })),
      filler: $('#ch-filler').value, align: +$('#ch-align').value,
    };
    if ($('#ch-breaks').checked) body.breaks = { seconds: +$('#ch-seconds').value, every: +$('#ch-every').value };
    if ($('#ch-mark').checked) body.watermark = { image: $('#ch-image').value.trim(), position: $('#ch-corner').value, width: +$('#ch-width').value, opacity: $('#ch-opacity').value / 100 };
    if (station) await send(`/stations/${station.id}`, 'PUT', body); else await send('/stations', 'POST', body);
  });
})();
