/* Billsplit frontend: plain JS, no build step.
 *
 * Flow: upload photo → server extracts items in the background (we poll) →
 * meanwhile the user types names → items appear → drag (or tap-select then tap)
 * items onto people → per-person totals.
 *
 * Money model:
 *  - "assignable" items (products, deposits, cover charges) are split equally
 *    among their sharers. Discounts/deposits that apply to a specific product
 *    are folded into that product as adjustments.
 *  - "extras" (service charge, tip, tax, fees, rounding, bill-level discounts,
 *    and any gap to the printed total) are spread proportionally to what
 *    people ate, or equally if the user switches the line to "equal". By
 *    default that's over the whole table; if the extra is assigned to some
 *    people (drag/tap, like items), only over those people.
 *  - Per-person totals are rounded to the currency's minor unit with the
 *    largest-remainder method, so they always add up.
 */
(() => {
  'use strict';

  const STORE_KEY = 'billsplit:v1';
  const COLORS = ['#e4572e', '#2e86ab', '#7b2cbf', '#2a9d8f', '#e9a03b', '#d6336c', '#4361ee', '#6a994e', '#b5651d', '#5f0f40', '#0081a7', '#c1121f'];
  const ZERO_DEC = new Set(['HUF', 'JPY', 'KRW', 'ISK', 'CLP', 'IDR', 'VND', 'PYG', 'UGX', 'XOF', 'XAF']);
  const ASSIGNABLE_KINDS = new Set(['product', 'deposit', 'cover_charge']);
  const SHARED_WORDS = [
    // water / carafes / bottles for the table
    'water', 'víz', 'viz', 'ásványvíz', 'acqua', 'wasser', 'agua', 'eau', 'woda', 'voda', 'vand', 'vatten',
    'carafe', 'karaffe', 'caraffa', 'pitcher', 'jug', 'kancsó', 'krug', 'jarra', 'bottle of', 'üveg bor', 'bottiglia', 'flasche wein',
    // bread & nibbles
    'bread', 'kenyér', 'kenyérkosár', 'pane', 'brot', 'brotkorb', 'pain', 'chleb', 'grissini', 'olive', 'olív', 'couvert', 'coperto', 'cubierto',
    // platters
    'platter', 'tál', 'tagliere', 'board', 'mezze', 'meze', 'tapas', 'to share', 'for sharing', 'sharing', 'for 2', 'for two', 'for 4', '2 személyes', 'családi', 'family',
  ].map((w) => w.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).join('|');
  // Whole words only (Unicode-aware), so "tál" doesn't match inside "gyrostál".
  const SHARED_RE = new RegExp(`(?<!\\p{L})(?:${SHARED_WORDS})(?!\\p{L})`, 'iu');
  const BIG_BOTTLE = /(?:^|[^\d])(0[.,]75|0[.,]7|1|1[.,]0|1[.,]5|2)\s?(l|ltr|liter|litre)\b/i;

  // ---------- state ----------

  const blank = () => ({
    v: 1,
    phase: 'upload', // upload | processing | split | error
    jobId: null,
    error: null,
    startedAt: null,
    people: [],
    bill: null,
    items: [],
    sharePrompt: 'pending', // pending | done
    nextId: 1,
  });

  let state = load() || blank();
  let selected = new Set(); // item ids (not persisted)
  let imageURL = null; // object URL of the current photo (session only)
  let lastFile = null; // for retry
  let pollTimer = null;
  let tickTimer = null;

  function load() {
    try {
      const s = JSON.parse(localStorage.getItem(STORE_KEY));
      return s && s.v === 1 ? s : null;
    } catch { return null; }
  }
  function save() {
    try { localStorage.setItem(STORE_KEY, JSON.stringify(state)); } catch { /* private mode etc. */ }
  }
  const uid = (p) => `${p}${state.nextId++}`;

  // ---------- helpers ----------

  const $ = (sel, root = document) => root.querySelector(sel);
  const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
  const minor = () => (ZERO_DEC.has((state.bill?.currency || '').toUpperCase()) ? 1 : 0.01);
  const roundTo = (x, u = minor()) => Math.round(x / u) * u;

  let fmtCache = { key: null, f: null };
  function money(x) {
    const cur = (state.bill?.currency || '').toUpperCase();
    const dec = minor() === 1 ? 0 : 2;
    const key = cur + dec;
    if (fmtCache.key !== key) {
      let f;
      try {
        f = cur ? new Intl.NumberFormat(undefined, { style: 'currency', currency: cur, minimumFractionDigits: dec, maximumFractionDigits: dec })
          : new Intl.NumberFormat(undefined, { minimumFractionDigits: dec, maximumFractionDigits: dec });
      } catch {
        f = new Intl.NumberFormat(undefined, { minimumFractionDigits: dec, maximumFractionDigits: dec });
      }
      fmtCache = { key, f };
    }
    const v = Math.abs(x) < minor() / 2 ? 0 : x;
    return fmtCache.f.format(v);
  }
  const num = (x) => (Number.isInteger(x) ? String(x) : String(+x.toFixed(3)));

  const initials = (name) => {
    const parts = name.trim().split(/\s+/).filter(Boolean);
    if (!parts.length) return '?';
    if (parts.length === 1) return [...parts[0]].slice(0, 2).join('').toUpperCase();
    return ([...parts[0]][0] + [...parts[parts.length - 1]][0]).toUpperCase();
  };
  const person = (id) => state.people.find((p) => p.id === id);
  const avatar = (p, cls = '') => `<span class="avatar ${cls}" style="--c:${p.color}" title="${esc(p.name)}">${esc(initials(p.name))}</span>`;
  const itemById = (id) => state.items.find((i) => i.id === id);
  const effective = (it) => it.price + (it.adjustments || []).reduce((a, b) => a + b.price, 0);
  const sharersOf = (it) => (it.everyone ? state.people.map((p) => p.id) : it.assignees.filter((id) => person(id)));
  const isAssigned = (it) => it.extra || sharersOf(it).length > 0;

  let toastTimer;
  function toast(msg) {
    const t = $('#toast');
    t.textContent = msg;
    t.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { t.hidden = true; }, 2200);
  }
  const buzz = () => { try { navigator.vibrate?.(12); } catch { /* ignore */ } };

  // ---------- receipt → items ----------

  function looksShared(raw, kind) {
    if (kind === 'cover_charge') return true;
    const text = [raw.raw_text, raw.name, raw.name_en].filter(Boolean).join(' ');
    if (SHARED_RE.test(text)) return true;
    // Big bottles (0.75 l+) of anything drinkable are usually for the table.
    return BIG_BOTTLE.test(text) && /(water|víz|wine|bor|wein|vino|vin|acqua|wasser|agua|eau|soda|szóda|lemonade|limonádé|juice|üdítő)/i.test(text);
  }

  function importReceipt(rc, issues) {
    const raw = Array.isArray(rc.items) ? rc.items : [];
    const byIndex = new Map(raw.map((r, pos) => [r.index ?? pos, r]));
    const rootOf = (r, seen = new Set()) => {
      const p = r.applies_to_index;
      if (p == null || seen.has(r) || !byIndex.has(p) || byIndex.get(p) === r) return r;
      seen.add(r);
      return rootOf(byIndex.get(p), seen);
    };

    const items = [];
    const map = new Map();
    for (const r of raw) {
      if (rootOf(r) !== r) continue; // attached to another line, handled below
      const price = Number(r.total_price) || 0;
      const kind = r.kind || 'product';
      const nm = (r.name || r.raw_text || 'Item').trim();
      const it = {
        id: uid('i'),
        name: nm,
        sub: r.name_en && r.name_en.trim().toLowerCase() !== nm.toLowerCase() ? r.name_en.trim() : '',
        kind,
        qty: r.quantity ?? null,
        unit: r.unit ?? null,
        unitPrice: r.unit_price ?? null,
        price,
        adjustments: [],
        assignees: [],
        everyone: false,
        extra: !ASSIGNABLE_KINDS.has(kind),
        mode: 'prop',
        shared: false,
      };
      if (!it.extra) it.shared = Boolean(r.likely_shared) || looksShared(r, kind);
      items.push(it);
      map.set(r, it);
    }
    for (const r of raw) {
      const root = rootOf(r);
      if (root === r) continue;
      const parent = map.get(root);
      if (!parent) continue;
      parent.adjustments.push({ name: (r.name || r.raw_text || r.kind).trim(), kind: r.kind, price: Number(r.total_price) || 0 });
    }

    const sum = items.reduce((a, it) => a + effective(it), 0);
    const total = typeof rc.total === 'number' ? rc.total : null;
    const u = ZERO_DEC.has((rc.currency || '').toUpperCase()) ? 1 : 0.01;
    if (total != null && Math.abs(total - sum) >= u / 2) {
      items.push({
        id: uid('i'), name: 'Difference to printed total', sub: 'Rounding or a line the scan missed', kind: 'difference',
        qty: null, unit: null, unitPrice: null, price: +(total - sum).toFixed(4), adjustments: [], assignees: [], everyone: false,
        extra: true, mode: 'prop', shared: false,
      });
    }

    state.bill = {
      merchant: rc.merchant_name || rc.merchant_legal_name || 'Receipt',
      date: rc.date || null,
      time: rc.time || null,
      currency: rc.currency || null,
      total: total ?? sum,
      warnings: [...(rc.warnings || []), ...(issues || []).map((s) => `Check: ${s}`)],
      confidence: rc.confidence,
      scanned: true,
    };
    state.items = items;
    state.sharePrompt = items.some((i) => i.shared) ? 'pending' : 'done';
    fmtCache.key = null;
  }

  // ---------- upload & polling ----------

  async function prepareImage(file) {
    // Downscale big phone photos before upload: faster on mobile data, and
    // the model doesn't need 12 MP. Also bakes in EXIF orientation.
    try {
      const bmp = await createImageBitmap(file, { imageOrientation: 'from-image' });
      const MAX = 3000;
      const scale = Math.min(1, MAX / Math.max(bmp.width, bmp.height));
      if (scale === 1 && file.size < 4e6 && /jpe?g|png|webp/.test(file.type)) { bmp.close?.(); return file; }
      const c = document.createElement('canvas');
      c.width = Math.round(bmp.width * scale);
      c.height = Math.round(bmp.height * scale);
      c.getContext('2d').drawImage(bmp, 0, 0, c.width, c.height);
      bmp.close?.();
      const blob = await new Promise((res) => c.toBlob(res, 'image/jpeg', 0.87));
      return blob || file;
    } catch {
      return file;
    }
  }

  async function startUpload(file) {
    if (!file) return;
    lastFile = file;
    if (imageURL) URL.revokeObjectURL(imageURL);
    imageURL = URL.createObjectURL(file);
    state.phase = 'processing';
    state.error = null;
    state.jobId = null;
    state.startedAt = Date.now();
    state.bill = null;
    state.items = [];
    selected.clear();
    render();
    try {
      const img = await prepareImage(file);
      const fd = new FormData();
      fd.append('image', img, 'receipt.jpg');
      const resp = await fetch('api/receipts', { method: 'POST', body: fd });
      const body = await resp.json().catch(() => ({}));
      if (resp.status === 429) return fail(body.error || 'Too many bills. Please try again later.', 'rate');
      if (!resp.ok) throw new Error(body.error || `Upload failed (HTTP ${resp.status})`);
      state.jobId = body.id;
      save();
      poll();
    } catch (e) {
      fail(e.message || String(e));
    }
  }

  function fail(msg, kind = 'extract') {
    state.phase = 'error';
    state.error = msg;
    state.errorKind = kind;
    stopPolling();
    render();
  }

  function stopPolling() {
    clearTimeout(pollTimer);
    pollTimer = null;
  }

  let pollFailures = 0;
  async function poll() {
    stopPolling();
    if (state.phase !== 'processing' || !state.jobId) return;
    try {
      const resp = await fetch(`api/receipts/${state.jobId}`, { cache: 'no-store' });
      if (resp.status === 404) return fail('The server lost track of this receipt (it may have restarted). Please upload it again.');
      const j = await resp.json();
      pollFailures = 0;
      if (j.status === 'done') {
        importReceipt(j.result.receipt, j.result.validation_issues);
        state.phase = 'split';
        state.jobId = null;
        buzz();
        render();
        return;
      }
      if (j.status === 'error') return fail(j.error || 'Extraction failed.');
    } catch {
      pollFailures++; // flaky mobile network: keep trying
    }
    pollTimer = setTimeout(poll, Math.min(2000 + pollFailures * 1000, 8000));
  }

  // ---------- mutations ----------

  function addPerson(name) {
    name = name.trim().replace(/\s+/g, ' ');
    if (!name) return false;
    for (const part of name.split(/\s*[,;]\s*/).filter(Boolean)) { // "Anna, Béla, Csilla" works too
      const used = new Set(state.people.map((p) => p.color));
      const color = COLORS.find((c) => !used.has(c)) || COLORS[state.people.length % COLORS.length];
      state.people.push({ id: uid('p'), name: part.slice(0, 40), color });
    }
    return true;
  }

  function removePerson(id) {
    state.people = state.people.filter((p) => p.id !== id);
    for (const it of state.items) it.assignees = it.assignees.filter((a) => a !== id);
  }

  function assign(ids, target) {
    const its = ids.map(itemById).filter(Boolean);
    if (!its.length) return;
    if (target === 'all') {
      if (state.people.length === 0) { toast('Add some people first'); return; }
      // Items: "everyone" (includes people added later). Extras: back to the whole table.
      its.forEach((it) => { it.everyone = !it.extra; it.assignees = []; });
      toast(its.length === 1 ? `“${its[0].name}” split between everyone` : `${its.length} items split between everyone`);
    } else {
      const p = person(target);
      if (!p) return;
      const allHave = its.every((it) => sharersOf(it).includes(target));
      if (allHave && its.some((it) => !it.everyone)) {
        // Tapping the same person again removes them (toggle).
        its.forEach((it) => {
          if (it.everyone) return;
          it.assignees = it.assignees.filter((a) => a !== target);
        });
        toast(`Removed ${p.name}`);
      } else {
        its.forEach((it) => {
          if (it.everyone) return; // already includes this person
          if (!it.assignees.includes(target)) it.assignees.push(target);
        });
        const shared = its.length === 1 && sharersOf(its[0]).length > 1;
        toast(shared ? `“${its[0].name}” shared by ${sharersOf(its[0]).length}` : `→ ${p.name}`);
      }
    }
    buzz();
    selected.clear();
    save();
    render();
    if (target !== 'all') flashPerson(target);
  }

  function clearItems(ids) {
    ids.forEach((id) => { const it = itemById(id); if (it) { it.assignees = []; it.everyone = false; } });
    selected.clear();
    save();
    render();
  }

  function canSplitUnits(it) {
    return !it.extra && it.qty && Number.isInteger(it.qty) && it.qty >= 2 && it.qty <= 50 && !/^(kg|g|l|lb|oz|ml)$/i.test(it.unit || '');
  }

  function splitUnits(id) {
    const it = itemById(id);
    if (!it || !canSplitUnits(it)) return;
    const q = it.qty;
    const u = minor();
    const each = Math.floor(it.price / q / u) * u;
    const units = [];
    for (let k = 0; k < q; k++) {
      const price = k === q - 1 ? +(it.price - each * (q - 1)).toFixed(4) : each;
      units.push({
        ...it,
        id: uid('i'),
        name: `${it.name} (${k + 1}/${q})`,
        qty: 1,
        unitPrice: price,
        price,
        adjustments: it.adjustments.map((a) => ({ ...a, price: a.price / q })),
        assignees: [],
        everyone: false,
      });
    }
    state.items.splice(state.items.indexOf(it), 1, ...units);
    selected.clear();
    save();
    render();
    toast(`Split into ${q} separate items`);
  }

  // ---------- split computation ----------

  function compute() {
    const exact = new Map(state.people.map((p) => [p.id, 0]));
    const lines = new Map(state.people.map((p) => [p.id, []]));
    const sub = new Map(state.people.map((p) => [p.id, 0]));
    let unassigned = 0;
    let unassignedCount = 0;

    for (const it of state.items) {
      if (it.extra) continue;
      const eff = effective(it);
      const who = sharersOf(it);
      if (!who.length) { unassigned += eff; unassignedCount++; continue; }
      const share = eff / who.length;
      for (const pid of who) {
        sub.set(pid, sub.get(pid) + share);
        exact.set(pid, exact.get(pid) + share);
        lines.get(pid).push({ name: it.name, frac: who.length > 1 ? `1/${who.length}` : '', amount: share });
      }
    }

    let extrasUnassigned = 0;
    for (const it of state.items) {
      if (!it.extra) continue;
      const amt = effective(it);
      // Assigned to some people → only them; otherwise the whole table.
      const chosen = it.assignees.filter((id) => person(id));
      const group = chosen.length ? chosen : state.people.map((p) => p.id);
      if (!group.length) { extrasUnassigned += amt; continue; }
      const groupSub = group.reduce((a, id) => a + sub.get(id), 0);
      let useEqual = it.mode === 'equal';
      if (!useEqual && Math.abs(groupSub) < 1e-9) {
        if (!chosen.length) { extrasUnassigned += amt; continue; } // nothing assigned to anyone yet
        useEqual = true; // the chosen people have no items: proportional is undefined, split equally
      }
      for (const id of group) {
        const share = useEqual ? amt / group.length : amt * (sub.get(id) / groupSub);
        if (Math.abs(share) < 1e-9) continue;
        exact.set(id, exact.get(id) + share);
        lines.get(id).push({ name: it.name, frac: useEqual ? `1/${group.length}` : 'prop.', amount: share, extra: true });
      }
    }

    // Largest remainder rounding to the currency's minor unit.
    const u = minor();
    const ids = state.people.map((p) => p.id);
    const target = Math.round(ids.reduce((a, id) => a + exact.get(id), 0) / u);
    const floors = ids.map((id) => Math.floor(exact.get(id) / u + 1e-9));
    let left = target - floors.reduce((a, b) => a + b, 0);
    const order = ids.map((id, k) => [k, exact.get(id) / u - floors[k]]).sort((a, b) => b[1] - a[1]);
    for (let k = 0; left > 0 && k < order.length; k++, left--) floors[order[k][0]]++;
    const rounded = new Map(ids.map((id, k) => [id, floors[k] * u]));

    return { rounded, lines, unassigned: unassigned + extrasUnassigned, unassignedCount };
  }

  // ---------- rendering ----------

  function render() {
    const active = document.activeElement;
    const focusId = active && active.id && $('#app').contains(active) ? active.id : null;
    const app = $('#app');
    $('#newBill').hidden = state.phase === 'upload';
    clearInterval(tickTimer);

    if (state.phase === 'upload') app.innerHTML = viewUpload();
    else if (state.phase === 'processing') {
      app.innerHTML = viewProcessing();
      tickTimer = setInterval(() => {
        const el = $('#elapsed');
        if (el) el.textContent = elapsedText();
      }, 1000);
    } else if (state.phase === 'error') app.innerHTML = viewError();
    else app.innerHTML = viewSplit();

    placeSide();
    if (focusId) {
      const el = document.getElementById(focusId);
      if (el) el.focus();
    }
    save();
  }

  function elapsedText() {
    const s = Math.max(0, Math.round((Date.now() - (state.startedAt || Date.now())) / 1000));
    return s < 5 ? 'Uploading…' : `${s}s · usually 20–60s`;
  }

  function viewUpload() {
    return `
      <section class="hero">
        <h1>Split the bill, not the friendship</h1>
        <p class="muted">Snap the receipt, add who was there, drag each item to whoever had it.</p>
        <div class="upload-actions">
          <label class="btn primary big">📷 Take a photo of the bill
            <input type="file" accept="image/*" capture="environment" data-upload hidden>
          </label>
          <label class="btn big">🖼️ Choose from gallery
            <input type="file" accept="image/*" data-upload hidden>
          </label>
          <button class="linkish" data-act="manual">No photo? Enter items by hand</button>
        </div>
        <div class="steps">
          <div><b>1</b>Upload the bill</div>
          <div><b>2</b>Add names while it reads</div>
          <div><b>3</b>Drag items to people</div>
        </div>
      </section>`;
  }

  function viewPeopleEntry(title = 'Who’s splitting?') {
    return `
      <div class="card stack">
        <div>
          <h2>${esc(title)}</h2>
          <p class="muted small" style="margin:4px 0 0">Add everyone at the table. Tip: “Anna, Béla, Csilla” adds three at once.</p>
        </div>
        <form class="add-person" data-form="person">
          <input id="personName" name="name" placeholder="Name" autocomplete="off" autocapitalize="words" enterkeyhint="done" maxlength="120">
          <button class="btn primary" type="submit">Add</button>
        </form>
        <div class="people-list">
          ${state.people.map((p) => `<span class="pchip">${avatar(p)}<span>${esc(p.name)}</span><button class="x" data-act="rmperson" data-id="${p.id}" aria-label="Remove ${esc(p.name)}">×</button></span>`).join('') || '<span class="muted small">Nobody yet</span>'}
        </div>
      </div>`;
  }

  function viewProcessing() {
    return `
      <section class="processing">
        <div class="scan">${imageURL ? `<img src="${imageURL}" alt="Your receipt">` : '<div class="placeholder">🧾</div>'}
          <div class="scan-status"><span class="spinner" aria-hidden="true"></span><div><b>Reading your receipt…</b><div class="small" id="elapsed">${elapsedText()}</div></div></div>
        </div>
        <div class="stack">
          ${viewPeopleEntry('While you wait: who’s splitting?')}
          <button class="linkish" data-act="cancel">Cancel</button>
        </div>
      </section>`;
  }

  function viewError() {
    return `
      <section class="error-box card">
        <h2>${state.errorKind === 'rate' ? '⏳ Bill limit reached' : 'Couldn’t read that receipt'}</h2>
        <div class="msg">${esc(state.error)}</div>
        <div class="upload-actions">
          ${lastFile ? '<button class="btn primary big" data-act="retry">Try again</button>' : ''}
          <label class="btn big">Upload a different photo<input type="file" accept="image/*" data-upload hidden></label>
          <button class="linkish" data-act="manual">Enter items by hand instead</button>
        </div>
      </section>`;
  }

  function viewSplit() {
    const res = compute();
    const b = state.bill || { merchant: 'Bill', total: 0, warnings: [] };
    const assignables = state.items.filter((i) => !i.extra);
    const extras = state.items.filter((i) => i.extra);
    const remaining = assignables.filter((i) => !isAssigned(i)).length;

    const head = `
      <div class="card stack">
        <div class="billhead">
          ${imageURL ? `<img class="thumb" src="${imageURL}" alt="Receipt photo" data-act="photo">` : ''}
          <div style="min-width:0">
            <h2>${esc(b.merchant)}</h2>
            <div class="muted small">${esc([b.date, b.time].filter(Boolean).join(' '))}${b.currency ? ` · ${esc(b.currency)}` : ''}</div>
          </div>
          <div class="total"><span class="muted small">Total</span><b>${money(b.total)}</b></div>
        </div>
        ${b.warnings?.length ? `<details class="warn"><summary>⚠️ ${b.warnings.length} thing${b.warnings.length > 1 ? 's' : ''} to double-check</summary><ul>${b.warnings.map((w) => `<li>${esc(w)}</li>`).join('')}</ul></details>` : ''}
      </div>`;

    const tray = `
      <div class="tray" id="tray">
        <p class="tray-hint">${state.people.length ? (selected.size ? `Tap a person to give them the ${selected.size} selected item${selected.size > 1 ? 's' : ''}` : 'Drag items here, or tap items and then a person') : 'Add the people splitting this bill'}</p>
        <div class="targets">
          ${state.people.length > 1 ? `<div class="target ${selected.size ? 'armed' : ''}" data-drop="all" role="button" tabindex="0"><span class="avatar all">ALL</span><span class="tlabel"><span class="tname">All</span><span class="tamt">split evenly</span></span></div>` : ''}
          ${state.people.map((p) => `<div class="target ${selected.size ? 'armed' : ''}" data-drop="${p.id}" role="button" tabindex="0">${avatar(p)}<span class="tlabel"><span class="tname">${esc(p.name)}</span><span class="tamt">${money(res.rounded.get(p.id))}</span></span></div>`).join('')}
          <button class="target addp" data-act="addperson">＋ Person</button>
        </div>
      </div>`;

    const prompt = sharePromptView() + (b.scanned && !assignables.length ? `
      <div class="card prompt">
        <h3>😕 Couldn’t make out the individual items</h3>
        <p class="small" style="margin:0">${b.total ? `Only the total (${money(b.total)}) was readable. ` : ''}This usually means the photo is too small, blurry or cut off. A sharp, close-up photo taken straight on works best.</p>
        <div class="row">
          ${lastFile ? '<button class="btn primary" data-act="retry">Try again</button>' : ''}
          <label class="btn">📷 New photo<input type="file" accept="image/*" capture="environment" data-upload hidden></label>
          <button class="btn" data-act="additem">Add items by hand</button>
        </div>
      </div>` : '');

    const shown = state.hideAssigned ? assignables.filter((i) => !isAssigned(i) || selected.has(i.id)) : assignables;
    const hiddenCount = assignables.length - shown.length;
    const itemsHtml = (shown.map(itemView).join('') || `<p class="muted">${assignables.length ? 'All items are assigned.' : 'No items yet. Add one with “＋ Add”.'}</p>`)
      + (hiddenCount ? `<button class="linkish small" data-act="hideassigned">${hiddenCount} assigned item${hiddenCount > 1 ? 's' : ''} hidden. Show</button>` : '');
    const extrasHtml = extras.map(extraView).join('');

    const summary = summaryView(res, remaining);

    return `
      <section class="split">
        <div class="stack">
          ${head}
          ${tray}
          ${prompt}
          <div>
            <div class="section-title"><h3>Items · ${remaining ? `${remaining} left` : 'all assigned ✓'}</h3>
              <span>${assignables.length - remaining ? `<button class="btn ghost small" data-act="hideassigned" aria-pressed="${!!state.hideAssigned}">${state.hideAssigned ? 'Show' : 'Hide'} assigned</button>` : ''}<button class="btn ghost small" data-act="additem">＋ Add</button></span></div>
            <div class="items" id="items">${itemsHtml}</div>
          </div>
          ${extras.length ? `
          <div class="extras">
            <div class="section-title"><h3>Charges &amp; adjustments</h3></div>
            <p class="muted small" style="margin:-4px 2px 8px">Split across the whole table, unless you drag them to someone.</p>
            <div class="items">${extrasHtml}</div>
          </div>` : ''}
          <div class="mobile-summary">${summary}</div>
          <div class="space-bottom"></div>
        </div>
        <aside class="side stack desktop-summary"></aside>
      </section>
      ${selected.size ? actionBarView() : ''}`;
  }

  function sharePromptView() {
    if (state.sharePrompt !== 'pending') return '';
    const cands = state.items.filter((i) => !i.extra && i.shared && !isAssigned(i));
    if (!cands.length) return '';
    if (state.people.length < 2) {
      return `<div class="card prompt"><h3>🍽️ Some items look shared</h3><p class="small" style="margin:0">Like ${esc(cands.slice(0, 2).map((c) => c.name).join(' and '))}. Add the people at the table and I’ll offer to split those evenly.</p></div>`;
    }
    return `
      <form class="card prompt" data-form="share">
        <h3>🍽️ Split these evenly between all ${state.people.length}?</h3>
        <p class="small muted" style="margin:0 0 4px">These look like things the whole table usually shares.</p>
        ${cands.map((c) => `<label><input type="checkbox" name="s" value="${c.id}" checked><span style="flex:1">${esc(c.name)}${c.qty && c.qty !== 1 ? ` <span class="muted">× ${num(c.qty)}</span>` : ''}</span><b>${money(effective(c))}</b></label>`).join('')}
        <div class="row">
          <button class="btn primary" type="submit">Yes, split evenly</button>
          <button class="btn" type="button" data-act="dismissshare">No, I’ll assign them</button>
        </div>
      </form>`;
  }

  function whoView(it) {
    const who = sharersOf(it);
    if (it.everyone && state.people.length) {
      return `<span class="pill all">Everyone</span><span class="each">${money(effective(it) / state.people.length)} each</span>`;
    }
    if (!who.length) return it.shared ? '<span class="pill shared">Usually shared</span>' : '<span class="pill">Unassigned</span>';
    return who.map((id) => avatar(person(id), 'sm')).join('') + (who.length > 1 ? `<span class="each">${money(effective(it) / who.length)} each</span>` : '');
  }

  function itemView(it) {
    const qtyLine = it.qty != null && it.unitPrice != null && !(it.qty === 1 && Math.abs(it.unitPrice - it.price) < 1e-9)
      ? `${num(it.qty)}${it.unit && it.unit !== 'pcs' ? ` ${esc(it.unit)}` : ''} × ${money(it.unitPrice)}` : '';
    const sub = [it.sub, qtyLine].filter(Boolean).map(esc).join(' · ');
    const adj = (it.adjustments || []).map((a) => `<div class="iadj"><span>↳ ${esc(a.name)}</span><span>${money(a.price)}</span></div>`).join('');
    const cls = ['item', selected.has(it.id) ? 'selected' : '', isAssigned(it) ? 'assigned' : ''].join(' ');
    return `
      <div class="${cls}" data-item="${it.id}" tabindex="0" aria-pressed="${selected.has(it.id)}">
        <div class="iname">${esc(it.name)}</div>
        <div class="iprice">${money(effective(it))}</div>
        ${sub ? `<div class="isub">${sub}</div>` : ''}
        ${adj}
        <div class="who">${whoView(it)}</div>
      </div>`;
  }

  function extraView(it) {
    const label = { service_charge: 'Service', tip: 'Tip', tax: 'Tax', fee: 'Fee', rounding: 'Rounding', discount: 'Discount', deposit_return: 'Deposit return', difference: 'Adjustment' }[it.kind] || it.kind;
    const chosen = it.assignees.filter((id) => person(id));
    const how = it.mode === 'equal' ? 'equally' : 'by what each had';
    const who = chosen.length
      ? chosen.map((id) => avatar(person(id), 'sm')).join('') + `<span class="each">${chosen.length > 1 ? `split ${how}` : 'pays all of it'}</span>`
      : `<span class="pill">Whole table · ${how}</span>`;
    const cls = ['item', selected.has(it.id) ? 'selected' : '', chosen.length ? 'assigned' : ''].join(' ');
    return `
      <div class="${cls}" data-item="${it.id}" tabindex="0" aria-pressed="${selected.has(it.id)}">
        <div class="iname">${esc(it.name)}</div>
        <div class="iprice">${money(effective(it))}</div>
        <div class="isub">${esc(label)}${it.sub ? ` · ${esc(it.sub)}` : ''}</div>
        <div class="who">${who}</div>
      </div>`;
  }

  function summaryView(res, remaining) {
    if (!state.people.length) return '';
    const cards = state.people.map((p) => {
      const ls = res.lines.get(p.id).filter((l) => Math.abs(l.amount) >= minor() / 2);
      return `
        <div class="card person-card" id="pc-${p.id}">
          <div class="ph">${avatar(p)}<b>${esc(p.name)}</b><span class="amt">${money(res.rounded.get(p.id))}</span></div>
          ${ls.length ? `<ul>${ls.map((l) => `<li><span>${esc(l.name)}${l.frac && !l.extra ? ` <span class="muted">(${l.frac})</span>` : ''}</span><span>${money(l.amount)}</span></li>`).join('')}</ul>` : '<p class="muted small" style="margin:6px 0 0">Nothing yet</p>'}
        </div>`;
    }).join('');
    const note = remaining
      ? `<div class="unassigned-note">⏳ ${res.unassignedCount} item${res.unassignedCount > 1 ? 's' : ''} (${money(res.unassigned)}) not assigned yet.</div>`
      : `<div class="done-note">✅ Everything’s assigned. Totals add up to ${money(state.bill?.total ?? 0)}.</div>`;
    return `
      <div class="summary">
        <div class="section-title"><h3>Who pays what</h3><button class="btn small primary" data-act="share">Share</button></div>
        ${note}
        ${cards}
      </div>`;
  }

  function actionBarView() {
    const ids = [...selected];
    const one = ids.length === 1 ? itemById(ids[0]) : null;
    return `
      <div class="actionbar" role="toolbar" aria-label="Selected items">
        <span class="count">${ids.length} selected</span>
        ${state.people.length > 1 ? '<button class="btn" data-act="selall">Everyone</button>' : ''}
        ${one && canSplitUnits(one) ? `<button class="btn" data-act="units">Split ×${one.qty}</button>` : ''}
        ${one ? '<button class="btn" data-act="edit">Edit</button>' : ''}
        <button class="btn" data-act="clear">Unassign</button>
        <button class="btn" data-act="deselect" aria-label="Deselect">✕</button>
      </div>`;
  }

  // On wide screens, move tray + summary into the sticky side column.
  const wide = window.matchMedia('(min-width: 900px)');
  function placeSide() {
    const side = $('.desktop-summary');
    if (!side) return;
    const tray = $('#tray');
    const sum = $('.mobile-summary');
    if (wide.matches) {
      if (tray) side.appendChild(tray);
      if (sum) side.appendChild(sum);
    }
  }
  wide.addEventListener?.('change', () => render());

  function flashPerson(id) {
    const el = document.getElementById(`pc-${id}`);
    if (!el) return;
    el.classList.remove('flash');
    void el.offsetWidth;
    el.classList.add('flash');
  }

  // ---------- sheets (dialogs) ----------

  const sheet = $('#sheet');
  function openSheet(html, onSubmit) {
    sheet.innerHTML = html;
    const form = sheet.querySelector('form');
    form.addEventListener('submit', (e) => {
      e.preventDefault();
      const action = e.submitter?.value || 'save';
      if (onSubmit(action, new FormData(form)) !== false) sheet.close();
    });
    sheet.querySelectorAll('[data-close]').forEach((b) => b.addEventListener('click', () => sheet.close()));
    sheet.showModal();
    const first = sheet.querySelector('input[autofocus]');
    if (first && window.matchMedia('(hover: hover)').matches) first.focus();
  }
  sheet.addEventListener('click', (e) => { if (e.target === sheet) sheet.close(); });
  // "Everyone"/"Whole table" and individual people exclude each other.
  sheet.addEventListener('change', (e) => {
    const t = e.target;
    if (!t.checked) return;
    if (t.name === 'who') { const all = sheet.querySelector('input[name=everyone]'); if (all) all.checked = false; }
    if (t.name === 'everyone') sheet.querySelectorAll('input[name=who]').forEach((c) => { c.checked = false; });
  });

  const isDiscount = (a) => a.kind === 'discount' || a.price < 0;

  function discountsField(it) {
    const rows = (it.adjustments || []).map((a, k) => (isDiscount(a) ? `
      <div class="adjrow"><span class="adjname">${esc(a.name)}</span><span class="adjprice">${money(a.price)}</span>
        <button class="btn small" type="button" data-sep="${k}" title="Make this a separate line that can be assigned to other people">Separate</button></div>` : '')).join('');
    return rows ? `<div class="field"><span>Discounts on this item</span><div class="adjrows">${rows}</div></div>` : '';
  }

  // Turns a discount folded into an item into its own assignable line, placed right after the item.
  // It keeps the item's sharers, so nobody's total changes until it is reassigned.
  function separateAdjustment(it, k) {
    const a = it.adjustments?.[k];
    if (!a || !isDiscount(a)) return;
    it.adjustments.splice(k, 1);
    const line = {
      id: uid('i'), name: a.name, sub: `Discount on ${it.name}`, kind: 'discount',
      qty: null, unit: null, unitPrice: null, price: a.price, adjustments: [],
      assignees: [...it.assignees], everyone: it.everyone, extra: false, mode: 'prop', shared: false,
    };
    state.items.splice(state.items.indexOf(it) + 1, 0, line);
    selected.clear();
    save();
    render();
    toast('Discount is now a separate line');
  }

  function editItemSheet(it) {
    const isNew = !it;
    it = it || { id: null, name: '', price: 0, assignees: [], everyone: false, extra: false, mode: 'prop', adjustments: [] };
    const who = new Set(it.everyone ? [] : it.assignees);
    openSheet(`
      <form>
        <h2>${isNew ? 'Add item' : it.extra ? 'Edit charge' : 'Edit item'}</h2>
        <label class="field"><span>Name</span><input name="name" value="${esc(it.name)}" required maxlength="120" autofocus></label>
        <label class="field"><span>Price ${(it.adjustments || []).length ? '(before discounts/deposits)' : ''}</span><input name="price" type="number" step="any" inputmode="decimal" value="${isNew ? '' : +it.price.toFixed(4)}" required></label>
        ${discountsField(it)}
        ${it.extra ? `
        ${state.people.length ? `
        <div class="field"><span>Who pays it</span>
          <div class="checks">
            <label class="check"><input type="checkbox" name="everyone" ${who.size ? '' : 'checked'}><span class="avatar all sm">ALL</span>Whole table</label>
            ${state.people.map((p) => `<label class="check"><input type="checkbox" name="who" value="${p.id}" ${who.has(p.id) ? 'checked' : ''}>${avatar(p, 'sm')}${esc(p.name)}</label>`).join('')}
          </div>
        </div>` : ''}
        <label class="field"><span>How to split between them</span>
          <select name="mode">
            <option value="prop" ${it.mode !== 'equal' ? 'selected' : ''}>By what each person had (proportional)</option>
            <option value="equal" ${it.mode === 'equal' ? 'selected' : ''}>Equally</option>
          </select></label>` : state.people.length ? `
        <div class="field"><span>Who shares it</span>
          <div class="checks">
            ${state.people.length > 1 ? `<label class="check"><input type="checkbox" name="everyone" ${it.everyone ? 'checked' : ''}><span class="avatar all sm">ALL</span>Everyone</label>` : ''}
            ${state.people.map((p) => `<label class="check"><input type="checkbox" name="who" value="${p.id}" ${who.has(p.id) ? 'checked' : ''}>${avatar(p, 'sm')}${esc(p.name)}</label>`).join('')}
          </div>
        </div>` : ''}
        <div class="row">
          ${isNew ? '' : '<button class="btn danger" value="delete" formnovalidate>Delete</button>'}
          ${!isNew && canSplitUnits(it) ? `<button class="btn" value="units" formnovalidate>Split into ${it.qty}</button>` : ''}
          <span class="spacer"></span>
          <button class="btn" type="button" data-close>Cancel</button>
          <button class="btn primary" value="save">Save</button>
        </div>
      </form>`, (action, fd) => {
      if (action === 'delete') {
        state.items = state.items.filter((x) => x.id !== it.id);
        selected.delete(it.id);
      } else if (action === 'units') {
        splitUnits(it.id);
        return true;
      } else {
        const price = parseFloat(String(fd.get('price')).replace(',', '.'));
        if (!Number.isFinite(price)) { toast('Enter a valid price'); return false; }
        it.name = String(fd.get('name')).trim() || 'Item';
        it.price = price;
        if (it.extra) {
          it.mode = fd.get('mode') === 'equal' ? 'equal' : 'prop';
          it.everyone = false;
          it.assignees = fd.get('everyone') === 'on' ? [] : fd.getAll('who').map(String);
        } else {
          it.everyone = fd.get('everyone') === 'on';
          it.assignees = it.everyone ? [] : fd.getAll('who').map(String);
        }
        if (isNew) {
          Object.assign(it, { id: uid('i'), sub: '', kind: 'product', qty: null, unit: null, unitPrice: null, shared: false });
          state.items.push(it);
        } else if (it.unitPrice != null && it.qty) {
          it.unitPrice = price / it.qty;
        }
      }
      selected.clear();
      save();
      render();
      return true;
    });
    // type="button", not submit: Enter in the name field must still mean Save.
    sheet.querySelectorAll('[data-sep]').forEach((b) => b.addEventListener('click', () => {
      sheet.close();
      separateAdjustment(it, Number(b.dataset.sep));
      if (it.adjustments.some(isDiscount)) editItemSheet(it); // more left to separate
    }));
  }

  function addPersonSheet() {
    openSheet(`
      <form>
        <h2>Add people</h2>
        <label class="field"><span>Name (or several, separated by commas)</span><input name="name" required autocomplete="off" autocapitalize="words" autofocus enterkeyhint="done"></label>
        <div class="row"><button class="btn" type="button" data-close>Cancel</button><button class="btn primary" value="save">Add</button></div>
      </form>`, (_a, fd) => {
      if (addPerson(String(fd.get('name')))) { save(); render(); }
    });
    // Focus even on touch devices: the user explicitly tapped "+ Person".
    setTimeout(() => sheet.querySelector('input')?.focus(), 50);
  }

  function photoSheet() {
    if (!imageURL) return;
    openSheet(`<form><img class="full" src="${imageURL}" alt="Receipt photo"><div class="row"><button class="btn primary" type="button" data-close>Close</button></div></form>`, () => true);
  }

  // ---------- share ----------

  async function shareSummary() {
    const res = compute();
    const b = state.bill || {};
    const lines = [`🧾 ${b.merchant || 'Bill'}${b.date ? ` (${b.date})` : ''}: ${money(b.total ?? 0)}`, ''];
    for (const p of state.people) lines.push(`${p.name}: ${money(res.rounded.get(p.id))}`);
    if (res.unassignedCount) lines.push('', `Not assigned yet: ${money(res.unassigned)}`);
    const text = lines.join('\n');
    try {
      if (navigator.share && window.matchMedia('(pointer: coarse)').matches) {
        await navigator.share({ text });
        return;
      }
    } catch (e) {
      if (e && e.name === 'AbortError') return;
    }
    try {
      await navigator.clipboard.writeText(text);
      toast('Summary copied to clipboard');
    } catch {
      openSheet(`<form><h2>Summary</h2><textarea style="width:100%;min-height:200px" readonly>${esc(text)}</textarea><div class="row"><button class="btn primary" type="button" data-close>Close</button></div></form>`, () => true);
    }
  }

  // ---------- events ----------

  document.addEventListener('change', (e) => {
    if (e.target.matches('input[data-upload]')) {
      const f = e.target.files && e.target.files[0];
      e.target.value = '';
      startUpload(f);
    }
  });

  document.addEventListener('submit', (e) => {
    const form = e.target.closest('[data-form]');
    if (!form) return;
    e.preventDefault();
    if (form.dataset.form === 'person') {
      const input = form.querySelector('input');
      if (addPerson(input.value)) { input.value = ''; save(); render(); $('#personName')?.focus(); }
    } else if (form.dataset.form === 'share') {
      const ids = new FormData(form).getAll('s').map(String);
      ids.forEach((id) => { const it = itemById(id); if (it) { it.everyone = true; it.assignees = []; } });
      state.sharePrompt = 'done';
      save();
      render();
      if (ids.length) toast(`${ids.length} item${ids.length > 1 ? 's' : ''} split between everyone`);
    }
  });

  $('#newBill').addEventListener('click', () => {
    if (state.phase === 'split' && state.items.some((i) => isAssigned(i) && !i.extra) && !confirm('Start a new bill? The current split will be cleared (names are kept).')) return;
    const people = state.people;
    const nextId = state.nextId;
    stopPolling();
    state = blank();
    state.people = people;
    state.nextId = nextId;
    selected.clear();
    if (imageURL) URL.revokeObjectURL(imageURL);
    imageURL = null;
    lastFile = null;
    render();
  });

  document.addEventListener('click', (e) => {
    if (Date.now() < suppressClickUntil) return; // the click that ends a drag
    const act = e.target.closest('[data-act]');
    if (act) {
      const a = act.dataset.act;
      if (a === 'rmperson') { removePerson(act.dataset.id); save(); render(); }
      else if (a === 'manual') {
        stopPolling();
        state.phase = 'split';
        state.bill = state.bill || { merchant: 'Bill', currency: null, total: 0, warnings: [] };
        render();
        editItemSheet(null);
      } else if (a === 'cancel') { stopPolling(); state.phase = 'upload'; state.jobId = null; render(); }
      else if (a === 'retry') startUpload(lastFile);
      else if (a === 'addperson') addPersonSheet();
      else if (a === 'additem') editItemSheet(null);
      else if (a === 'hideassigned') { state.hideAssigned = !state.hideAssigned; render(); }
      else if (a === 'dismissshare') { state.sharePrompt = 'done'; save(); render(); }
      else if (a === 'selall') assign([...selected], 'all');
      else if (a === 'units') splitUnits([...selected][0]);
      else if (a === 'edit') editItemSheet(itemById([...selected][0]));
      else if (a === 'clear') clearItems([...selected]);
      else if (a === 'deselect') { selected.clear(); render(); }
      else if (a === 'share') shareSummary();
      else if (a === 'photo') photoSheet();
      return;
    }
    const tgt = e.target.closest('[data-drop]');
    if (tgt) {
      if (selected.size) assign([...selected], tgt.dataset.drop);
      else if (tgt.dataset.drop !== 'all') {
        const card = document.getElementById(`pc-${tgt.dataset.drop}`);
        card?.scrollIntoView({ behavior: 'smooth', block: 'center' });
        flashPerson(tgt.dataset.drop);
      } else toast('Select or drag items first');
      return;
    }
    const card = e.target.closest('[data-item]');
    if (card) toggleSelect(card.dataset.item);
  });

  document.addEventListener('keydown', (e) => {
    if ((e.key === 'Enter' || e.key === ' ') && e.target.matches('[data-item], [data-drop], [data-extra]')) {
      e.preventDefault();
      e.target.click();
    }
    if (e.key === 'Escape' && selected.size && !sheet.open) { selected.clear(); render(); }
  });

  function toggleSelect(id) {
    if (selected.has(id)) selected.delete(id); else selected.add(id);
    render();
    const el = document.querySelector(`[data-item="${id}"]`);
    if (el && document.activeElement !== el) el.focus({ preventScroll: true });
  }

  // ---------- drag & drop (pointer events: mouse, touch and pen) ----------
  // Mouse: drag starts after a few px of movement.
  // Touch: long-press (~250ms) to pick up, so normal swipes still scroll.
  // A quick tap toggles selection instead.

  let drag = null;
  let suppressClickUntil = 0;
  let ghost = null;
  let hoverEl = null;
  let autoScroll = 0;

  document.addEventListener('pointerdown', (e) => {
    const card = e.target.closest('[data-item]');
    if (!card || e.button > 0 || sheet.open) return;
    drag = {
      id: card.dataset.item, card, x: e.clientX, y: e.clientY, t: Date.now(),
      type: e.pointerType, active: false, moved: false, timer: null,
    };
    if (e.pointerType !== 'mouse') {
      drag.timer = setTimeout(() => { if (drag && !drag.moved) beginDrag(drag.x, drag.y); }, 260);
    }
  });

  function beginDrag(x, y) {
    if (!drag) return;
    drag.active = true;
    const ids = selected.has(drag.id) ? [...selected] : [drag.id];
    drag.ids = ids;
    const it = itemById(drag.id);
    ghost = document.createElement('div');
    ghost.className = 'drag-ghost';
    ghost.textContent = ids.length > 1 ? `${ids.length} items` : `${it.name} · ${money(effective(it))}`;
    document.body.appendChild(ghost);
    document.body.classList.add('dragging');
    ids.forEach((id) => document.querySelector(`[data-item="${id}"]`)?.classList.add('ghosted'));
    moveGhost(x, y);
    buzz();
    if (!state.people.length) toast('Add people first, then drop items on them');
  }

  function moveGhost(x, y) {
    if (!ghost) return;
    ghost.style.left = `${x}px`;
    ghost.style.top = `${y}px`;
    const el = document.elementFromPoint(x, y);
    const tgt = el && el.closest('[data-drop]');
    if (tgt !== hoverEl) {
      hoverEl?.classList.remove('hover');
      tgt?.classList.add('hover');
      if (tgt) buzz();
      hoverEl = tgt;
    }
    // Auto-scroll near the viewport edges when not over a target.
    const edge = 70;
    autoScroll = tgt ? 0 : y > innerHeight - edge ? 1 : y < edge ? -1 : 0;
    if (autoScroll) requestAnimationFrame(scrollStep);
  }
  function scrollStep() {
    if (!drag?.active || !autoScroll) return;
    window.scrollBy(0, autoScroll * 12);
    requestAnimationFrame(scrollStep);
  }

  window.addEventListener('pointermove', (e) => {
    if (!drag) return;
    const dist = Math.hypot(e.clientX - drag.x, e.clientY - drag.y);
    if (!drag.active) {
      if (drag.type === 'mouse' && dist > 5) beginDrag(e.clientX, e.clientY);
      else if (drag.type !== 'mouse' && dist > 10) { drag.moved = true; clearTimeout(drag.timer); } // it's a scroll
      return;
    }
    e.preventDefault();
    moveGhost(e.clientX, e.clientY);
  }, { passive: false });

  // Stop the page from scrolling under a touch drag.
  document.addEventListener('touchmove', (e) => { if (drag?.active) e.preventDefault(); }, { passive: false });
  document.addEventListener('contextmenu', (e) => { if (e.target.closest('[data-item]')) e.preventDefault(); });

  function endDrag(e, cancelled) {
    if (!drag) return;
    clearTimeout(drag.timer);
    const d = drag;
    drag = null;
    autoScroll = 0;
    if (d.active) {
      ghost?.remove();
      ghost = null;
      document.body.classList.remove('dragging');
      hoverEl?.classList.remove('hover');
      const target = hoverEl;
      hoverEl = null;
      suppressClickUntil = Date.now() + 250;
      if (!cancelled && target) assign(d.ids, target.dataset.drop);
      else render();
    }
    // A plain tap is handled by the click listener (toggles selection).
  }
  window.addEventListener('pointerup', (e) => endDrag(e, false));
  window.addEventListener('pointercancel', (e) => endDrag(e, true));

  // ---------- boot ----------

  if (state.phase === 'processing' && !state.jobId) state.phase = 'upload'; // upload interrupted by reload
  render();
  if (state.phase === 'processing') poll();
})();
