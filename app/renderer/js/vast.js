'use strict';
// Vast.ai GPU virtual machines: API key check, nearby VM offer search with live
// ping, renting into Ayis's host pipeline, and Start/Stop/Destroy actions.
// One of the renderer's scripts, loaded in order by index.html into one shared scope.

let vastBusy = false;

function vastSetErr(msg) {
  const e = $('vast-err');
  e.textContent = msg || '';
  e.hidden = !msg;
}

function vastSetBusy(on, text) {
  vastBusy = on;
  $('vast-busy').hidden = !on;
  if (text) $('vast-busy-text').textContent = text;
  $('vast-search-btn').disabled = on;
  $('vast-key-save').disabled = on;
}

async function openVastDialog() {
  if (engineGone) return;
  const dlg = $('vastdlg');
  vastSetErr('');
  $('vast-log').textContent = '';
  $('vast-log').hidden = true;
  $('vast-table-wrap').hidden = true;
  $('vast-table').textContent = '';
  $('vast-acct-status').textContent = 'Checking Vast.ai account…';
  keepOpen(dlg);
  if (!dlg.open) dlg.showModal();
  await vastRefreshStatus();
}

async function vastRefreshStatus() {
  const raw = await runAyis(['vast', 'status', '--json'], { capture: true });
  let d = null;
  try { d = JSON.parse(raw); } catch { d = null; }
  if (!d) {
    $('vast-acct-status').textContent = 'Could not read Vast.ai status.';
    return false;
  }
  if (d.valid) {
    const bal = typeof d.balance_usd === 'number' ? `$${d.balance_usd.toFixed(2)}` : '';
    $('vast-acct-status').textContent = `Connected: ${d.email || 'Vast.ai account'}${bal ? ` · balance ${bal}` : ''}`;
    $('vast-key-input').placeholder = 'Saved in keychain (paste to replace)';
    return true;
  }
  $('vast-acct-status').textContent = d.configured
    ? (d.error || 'Vast.ai API key was rejected.')
    : 'Paste your Vast.ai API key to search and rent nearby GPU VMs.';
  return false;
}

async function vastSaveKey() {
  const key = $('vast-key-input').value.trim();
  if (!key) { vastSetErr('Paste your Vast.ai API key first.'); return; }
  vastSetErr('');
  vastSetBusy(true, 'Verifying Vast.ai API key…');
  const { rc } = await runAyis(['vast', 'key', key], { collect: 'vast-log', wantRc: true });
  $('vast-key-input').value = '';
  vastSetBusy(false);
  if (rc !== 0) {
    $('vast-log').hidden = false;
    vastSetErr('Vast.ai key check failed. See details below.');
    return;
  }
  await vastRefreshStatus();
  await vastSearchOffers();
}

async function vastSearchOffers() {
  if (vastBusy) return;
  vastSetErr('');
  $('vast-table-wrap').hidden = true;
  $('vast-table').textContent = '';
  const args = ['vast', 'search', '--json'];
  const country = $('vast-country').value.trim();
  const gpu = $('vast-gpu').value.trim();
  const maxPrice = $('vast-max-price').value.trim();
  const maxBw = $('vast-max-bw').value.trim();
  const disk = $('vast-disk').value.trim();
  if (country) args.push('--country', country);
  if (gpu) args.push('--gpu', gpu);
  if (maxPrice) args.push('--max-price', maxPrice);
  if (maxBw) args.push('--max-bw-cost', maxBw);
  if (disk) args.push('--disk', disk);

  vastSetBusy(true, 'Searching Vast.ai VM offers and measuring live ping…');
  const raw = await runAyis(args, { capture: true });
  vastSetBusy(false);
  let d = null;
  try { d = JSON.parse(raw); } catch { d = null; }
  if (!d || d.error) {
    vastSetErr((d && d.error) || 'Could not search Vast.ai offers.');
    return;
  }
  const offers = d.offers || [];
  if (!offers.length) {
    vastSetErr('No gaming-ready Vast.ai VM offers matched those filters. Try widening country, max price, or max bandwidth cost.');
    return;
  }
  paintVastOffers(offers);
}

function paintVastOffers(offers) {
  const tbl = $('vast-table');
  tbl.textContent = '';
  const head = el('tr', '');
  for (const h of ['GPU', 'Ping', '$/hr', 'BW $/TB', 'Up', 'Location', '']) head.append(el('th', '', h));
  tbl.append(head);
  for (const o of offers) {
    const tr = el('tr', '');
    const ping = o.ping_ms != null ? `${o.ping_ms} ms` : '—';
    const bw = `$${Number(o.internet_up_cost_per_tb || 0).toFixed(1)}/$${Number(o.internet_down_cost_per_tb || 0).toFixed(1)}`;
    tr.append(
      el('td', '', `${o.gpu_name}${o.vram_gb ? ` (${o.vram_gb}G)` : ''}`),
      el('td', 'font-code-sm text-code-sm', ping),
      el('td', 'font-code-sm text-code-sm', `$${Number(o.dph_total || 0).toFixed(2)}`),
      el('td', 'font-code-sm text-code-sm', bw),
      el('td', 'font-code-sm text-code-sm', `${Math.round(o.inet_up || 0)}M`),
      el('td', '', o.geolocation || '—'),
    );
    const tdAct = el('td', 'text-right');
    const b = el('button', 'btn btn-primary', 'Rent');
    b.onclick = () => vastRentOffer(o);
    tdAct.append(b);
    tr.append(tdAct);
    tbl.append(tr);
  }
  $('vast-table-wrap').hidden = false;
}

async function vastRentOffer(offer) {
  if (vastBusy) return;
  const disk = $('vast-disk').value.trim() || '120';
  const ok = await askConfirm({
    title: `Rent ${offer.gpu_name} on Vast.ai?`,
    body: `Location: ${offer.geolocation || 'unknown'}`
      + `${offer.ping_ms != null ? ` (${offer.ping_ms} ms ping)` : ''}\n`
      + `Rate: $${Number(offer.dph_total || 0).toFixed(2)}/hr · Disk: ${disk} GB · `
      + `Bandwidth: $${Number(offer.internet_up_cost_per_tb || 0).toFixed(1)}/TB out.\n\n`
      + 'Billing starts immediately from your Vast.ai balance until you stop or destroy this VM.',
    yes: 'Rent & set up',
  });
  if (!ok) return;
  vastSetErr('');
  const log = $('vast-log');
  log.textContent = '';
  log.hidden = false;
  vastSetBusy(true, `Renting and setting up ${offer.gpu_name}…`);
  const { rc } = await runAyis(['vast', 'create', String(offer.id), '--disk', disk], { collect: 'vast-log', wantRc: true });
  vastSetBusy(false);
  await refreshHosts();
  if (rc !== 0) {
    vastSetErr('Rent or setup did not finish. Check the log below (if the VM was created, destroy it to stop billing).');
    return;
  }
  note(`Vast.ai VM ready (${offer.gpu_name})`, 'text-primary');
  if ($('vastdlg').open) closeDialog($('vastdlg'));
}

async function startVastHost(name) {
  return runInDialog({
    title: `Start ${name}`,
    args: ['vast', 'start', name],
    starting: 'Starting Vast.ai VM…',
    done: 'Vast.ai VM is running.',
    close: () => true,
    after: async () => { await refreshHosts(name); },
    fail: () => 'Could not start Vast.ai VM. See details above.',
  });
}

async function stopVastHost(name) {
  return runInDialog({
    title: `Stop ${name}`,
    confirm: {
      body: `Stops GPU compute billing on ${name} and saves its VM logs locally.\n`
          + 'Disk storage still bills a small hourly amount until you destroy the VM.',
      yes: 'Stop VM',
    },
    args: ['vast', 'stop', name],
    starting: 'Pulling logs and stopping Vast.ai VM…',
    done: 'Stopped. GPU billing has paused.',
    close: () => false,
    after: async () => { await refreshHosts(name); },
    fail: () => 'Could not stop Vast.ai VM. See details above.',
  });
}

async function destroyVastHost(name) {
  return runInDialog({
    title: `Destroy ${name}`,
    confirm: {
      body: `Permanently deletes this Vast.ai VM (${name}), ending all compute and disk billing.\n`
          + 'Its logs are saved locally first. Any games installed only on this VM will be lost.',
      yes: 'Destroy VM',
      danger: true,
    },
    args: ['vast', 'destroy', name],
    starting: 'Pulling logs and destroying Vast.ai VM…',
    done: 'Destroyed. All Vast.ai billing for this VM has ended.',
    close: () => false,
    stoppable: false,
    after: async () => {
      hostStatus.delete(name);
      hostLogs.delete(name);
      await refreshHosts();
      goView('dashboard');
    },
    fail: () => 'Could not destroy Vast.ai VM. See details above.',
  });
}

$('vast-key-save').onclick = () => vastSaveKey();
$('vast-search-btn').onclick = () => vastSearchOffers();
$('vast-close').onclick = e => { e.preventDefault(); if (!vastBusy && $('vastdlg').open) closeDialog($('vastdlg')); };
$('vast-key-input').addEventListener('keydown', e => { if (e.key === 'Enter') { e.preventDefault(); vastSaveKey(); } });
for (const id of ['vast-country', 'vast-gpu', 'vast-max-price', 'vast-max-bw', 'vast-disk']) {
  $(id).addEventListener('keydown', e => { if (e.key === 'Enter') { e.preventDefault(); vastSearchOffers(); } });
}
