/* Energon — driver-driven solar inverter controller dashboard */
const f = n => n == null ? '—' : n;
var lastLines = [], TICKN = 0, RULES = null, RULE_EDIT = null, VIEW = 'dash', AUTH = null;
var STATE = null, HIST = null, HISTDAY = null, HCURVE = null, HZOOM = [0, 1440], HSPAN = 14, HDRAG = null, _HWIN = false;
var ALERTS = null, CALIB = null, SHOW_ALL_PARAMS = false, REFRESHING = false;

const MODE = m => m === '0101' || m === 'mains' ? 'mains'
  : m === '0102' || m === 'eco' ? 'eco'
  : m === '0103' || m === 'battery' ? 'battery'
  : (m || '?');
const MODE_PILL = m => {
  const c = MODE(m);
  if (c === 'mains') return ['Mains', 'p-mains'];
  if (c === 'battery') return ['Battery', 'p-batt'];
  if (c === 'eco') return ['Eco', 'p-eco'];
  return ['—', 'p-off'];
};
const invIds = s => (s && Array.isArray(s.inverter_ids) && s.inverter_ids.length)
  ? s.inverter_ids : Object.keys((s && s.inverters) || {});
const esc = t => String(t).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
const apiFetch = (u, o) => fetch(
  (typeof location !== 'undefined' && location.origin && location.origin !== 'null' ? location.origin : '') + u,
  Object.assign({ credentials: 'same-origin' }, o || {})
);

var toastT = null;
function toast(msg, err) {
  const t = document.getElementById('toast');
  t.textContent = msg;
  t.className = (err ? 'err ' : '') + 'show';
  clearTimeout(toastT);
  toastT = setTimeout(() => { t.className = ''; }, 2600);
}
function togSetting(id) { document.getElementById(id).classList.toggle('open'); }
function logout() { location.href = '/logout'; }
function showView(v) {
  VIEW = (v === 'settings' || v === 'samples') ? v : 'dash';
  const d = document.getElementById('view_dash'), s = document.getElementById('view_set'), sp = document.getElementById('view_samples');
  const b = document.getElementById('setbtn'), b2 = document.getElementById('sampbtn');
  d.classList.toggle('hide', VIEW !== 'dash');
  s.classList.toggle('hide', VIEW !== 'settings');
  sp.classList.toggle('hide', VIEW !== 'samples');
  b.classList.toggle('on', VIEW === 'settings');
  b.textContent = VIEW === 'settings' ? 'Dashboard' : 'Settings';
  b2.classList.toggle('on', VIEW === 'samples');
  if (VIEW === 'settings') { loadAuth(); loadCalib(); loadAlerts(); }
  if (VIEW === 'samples') { smpPrime(); loadSamples(); }
  if (typeof location !== 'undefined') {
    const want = VIEW === 'dash' ? '' : '#' + VIEW;
    if (location.hash !== want && typeof history !== 'undefined' && history.replaceState)
      history.replaceState(null, '', location.pathname + location.search + want);
  }
}

/* ---------- event feed ---------- */
function fmtEvent(e) {
  let o; try { o = JSON.parse(e); } catch (_) { return { c: 'c-sys', tag: '?', t: '', html: esc(e) }; }
  const t = (o.ts || '').slice(11, 19) || '--:--:--';
  const inv = o.inv ? `<b>${esc(o.inv)}</b> ` : '';
  if (o.ev === 'hb') {
    const gTxt = o.gear != null ? ` &middot; C${f(o.gear)}` : '';
    return {
      c: 'c-hb', tag: 'hb', t, skip: !document.getElementById('hbt').checked,
      html: `${inv}${f(o.soc)}% &middot; ${f(o.load_w)} W &middot; ${MODE(o.mode)}${gTxt} &middot; grid ${f(o.ac_v)} V &middot; slope ${f(o.slope)}%/30m`
    };
  }
  if (o.ev === 'rule_change') return { c: 'c-change', tag: 'rules', t, html: `rule ${esc(o.op)} ${esc(o.id || '')}` };
  if (o.rule === 'clear') return { c: 'c-sys', tag: 'clear', t, html: `${inv}condition cleared <span class="dim">(${esc(o.prev || '')})</span>` };
  if (o.rule === 'GRID_EVENT' || o.rule === 'grid_event')
    return { c: 'c-warn', tag: 'Grid out', t, html: `${inv}<b>grid event</b> ${esc(o.detail || '')} &mdash; writing nothing` };
  if (o.ev === 'exec') {
    const r = o.result || {};
    const wm = o.wrote_mode || o.wrote_4000;
    return {
      c: 'c-exec', tag: 'EXEC', t,
      html: `${inv}<b>executed ${esc(o.name || o.rule)}</b>: mode &rarr; <b>${MODE(wm)}</b> &mdash; ${r.verified ? '&#10003; verified by re-read' : '&#10007; VERIFY FAILED' + (r.error ? ' (' + esc(r.error) + ')' : '')}`
    };
  }
  if (o.rule) {
    const blocked = o.blocked ? `<b>blocked</b> (${esc(o.blocked)}) &mdash; ` : '';
    let would = esc(o.would || '');
    const mm = would.match(/4000=([0-9a-f]{4})/);
    if (mm) would = would.replace(/[a-z_]*4000=[0-9a-f]{4}/, `set mode &rarr; <b>${MODE(mm[1])}</b>`);
    return {
      c: o.blocked ? 'c-warn' : 'c-rule', tag: o.name || o.rule, t,
      html: `${inv}${blocked}${would}${o.detail ? ` <span class="dim">&mdash; ${esc(o.detail)}</span>` : ''}`
    };
  }
  if (o.ev === 'mode_change')
    return { c: 'c-change', tag: 'mode', t, html: `${inv}mode changed ${MODE(o.frm)} &rarr; <b>${MODE(o.to)}</b>${o.soc != null ? ` @ ${o.soc}%` : ''}` };
  if (o.ev === 'gear_change')
    return { c: 'c-change', tag: 'gear', t, html: `${inv}charging gear changed C${f(o.frm)} &rarr; C${f(o.to)}` };
  if (o.ev === 'refresh')
    return {
      c: 'c-sys', tag: 'refresh', t,
      html: `manual refresh &mdash; ${esc((o.refreshed || []).join(' + ') || o.inv || 'nothing')} telemetry &amp; settings re-read${o.ok === false ? ' <b>failed</b>' : ''}`
    };
  if (o.ev === 'param_write') {
    const reg = o.reg ? ` <span class="dim">(${esc(o.reg)})</span>` : '';
    if (o.error) return { c: 'c-warn', tag: 'param', t, html: `${inv}<b>${esc(o.param)}</b> refused &mdash; ${esc(o.error)}` };
    if (o.unchanged) return { c: 'c-sys', tag: 'param', t, html: `${inv}${esc(o.param)} already at ${esc(String(o.value))} &mdash; nothing written` };
    return { c: 'c-exec', tag: 'param', t, html: `${inv}<b>wrote ${esc(o.param)} = ${esc(String(o.value))}</b>${reg} &mdash; ${o.verified ? '&#10003; verified by re-read' : '&#10007; NOT verified'}` };
  }
  if (o.ev === 'alert_sent') return { c: 'c-exec', tag: 'alert', t, html: `${esc(o.chan)} delivered${o.by === 'test' ? ' (test message)' : ''}` };
  if (o.ev === 'alert_fail') return { c: 'c-warn', tag: 'alert', t, html: `${esc(o.chan)} <b>FAILED</b> &mdash; ${esc(o.err || '')} (backing off 5 min)` };
  if (o.ev === 'alert_drop') return { c: 'c-warn', tag: 'alert', t, html: `alert queue full &mdash; dropped ${esc(o.chan)}` };
  if (o.ev === 'alert_change') return { c: 'c-change', tag: 'alert', t, html: 'alert settings saved' };
  if (o.ev === 'calib_start')
    return { c: o.simulated ? 'c-rule' : 'c-exec', tag: 'calib', t, html: `${o.simulated ? '[sim] ' : ''}<b>weekly calibration started</b> for ${esc((o.targets || []).join(', '))} (up to ${f(o.max_days)}d)` };
  if (o.ev === 'calib_reached')
    return { c: 'c-change', tag: 'calib', t, html: `${inv}${o.simulated ? '[sim] ' : ''}reached <b>100% SoC</b> in ${f(o.elapsed_h)}h` };
  if (o.ev === 'calib_restored')
    return { c: 'c-exec', tag: 'calib', t, html: `${inv}restored charge cut-off &rarr; <b>${f(o.value)}%</b>${o.reason ? ' (' + esc(o.reason) + ')' : ''}` };
  if (o.ev === 'calib_progress')
    return { c: 'c-sys', tag: 'calib', t, html: `${o.simulated ? '[sim] ' : ''}day ${f(o.day)}/${f(o.max_days)} retry &mdash; ${esc(o.detail || '')}` };
  if (o.ev === 'calib_done')
    return { c: 'c-exec', tag: 'calib', t, html: `${o.simulated ? '[sim] ' : ''}<b>calibration complete</b> &mdash; ${esc(o.summary || '')}` };
  if (o.ev === 'calib_fail')
    return { c: 'c-warn', tag: 'calib', t, html: `${o.simulated ? '[sim] ' : ''}<b>calibration incomplete</b> &mdash; ${esc(o.summary || '')}` };
  if (o.ev === 'calib_abort')
    return { c: 'c-warn', tag: 'calib', t, html: `${o.simulated ? '[sim] ' : ''}calibration aborted by user` };
  if (o.ev === 'calib_change')
    return { c: 'c-change', tag: 'calib', t, html: `calibration settings saved (${o.enabled ? (o.scope === 'all' ? 'all inverters' : esc((o.inverters || []).join(', '))) : 'disabled'})` };
  if (o.ev === 'pv_drop')
    return { c: 'c-warn', tag: 'PV', t, html: `${inv}<b>PV voltage dropped</b> to ${f(o.pv_v)} V for ${f(o.streak)} min${o.sibling ? ` <span class="dim">(${esc(o.sibling)})</span>` : ''} &mdash; check PV MCB` };
  if (o.ev === 'pv_back')
    return { c: 'c-exec', tag: 'PV', t, html: `${inv}<b>PV voltage back</b> at ${f(o.pv_v)} V` };
  if (o.ev === 'auth_change') return { c: 'c-change', tag: 'auth', t, html: `admin login updated (user <b>${esc(o.user || '')}</b>)` };
  if (o.ev === 'auth_fail') return { c: 'c-warn', tag: 'auth', t, html: `failed login from <b>${esc(o.ip || '?')}</b> <span class="dim">(${esc(o.path || '')})</span>` };
  if (o.ev === 'auth_login') return { c: 'c-change', tag: 'auth', t, html: `signed in from <b>${esc(o.ip || '?')}</b>` };
  if (o.ev === 'real_actions')
    return { c: o.enabled ? 'c-exec' : 'c-sys', tag: 'switch', t, html: o.enabled ? '<b>REAL ACTIONS ENABLED</b> &mdash; mode flips now execute' : 'real actions disabled &mdash; back to simulation' };
  if (o.ev === 'start')
    return { c: 'c-sys', tag: 'start', t, html: `controller started &mdash; rainy season: ${o.rainy ? 'yes' : 'no'} &middot; sunrise ${esc(o.sunrise)} &middot; sunset ${esc(o.sunset)} &middot; charge cut-off ${f(o.charge_cut)}%` };
  if (o.ev === 'read_fail' || o.ev === 'set_read_fail' || o.ev === 'settings_read_fail')
    return { c: 'c-warn', tag: 'read', t, html: `${inv}${o.ev.replace('_read_fail', ' read failed')} &times;${f(o.fails != null ? o.fails : o.n)}` };
  return { c: 'c-sys', tag: o.ev || '?', t, html: esc(e) };
}
function renderFeed(lines) {
  lastLines = lines;
  const rows = [];
  for (const l of lines) {
    const r = fmtEvent(l);
    if (r.skip) continue;
    rows.push(`<div class="e"><span class="t">${esc(r.t)}</span><span class="chip ${r.c}">${esc(r.tag)}</span><span class="d">${r.html}</span></div>`);
    if (rows.length >= 60) break;
  }
  document.getElementById('feed').innerHTML = rows.join('') || '<div class="e"><span class="d dim">no events yet</span></div>';
  document.getElementById('fcount').textContent = rows.length + ' shown';
}

/* ---------- header + inverter table ---------- */
function syncHistInvSelect(s) {
  const sel = document.getElementById('histinv');
  if (!sel) return;
  const ids = invIds(s);
  if (!ids.length) return;
  const cur = sel.value;
  const existing = Array.from(sel.options || []).map(o => o.value);
  if (existing.length === ids.length && existing.every((x, i) => x === ids[i])) return;
  sel.innerHTML = ids.map(id => `<option value="${esc(id)}">${esc(id)}</option>`).join('');
  sel.value = ids.includes(cur) ? cur : ids[0];
}
function renderHeader(s) {
  const btn = document.getElementById('realbtn');
  btn.className = 'tgl' + (s.real ? ' on' : '');
  document.getElementById('realbtn_tx').textContent = s.real ? 'Real actions ON' : 'Real actions off';
  document.getElementById('dot').className = 'dot ' + (s.real ? 'real' : 'off');
  document.getElementById('stext').innerHTML = s.real
    ? '<b>Real actions</b> <small>&mdash; controller may write to inverters</small>'
    : '<b>Simulation</b> <small>&mdash; no writes</small>';
  document.getElementById('clock').textContent = 'updated ' + (s.now || '').slice(11, 16) + ' · rainy season: ' + (s.rainy ? 'yes' : 'no');
  if (s.auth_default != null) {
    const db = document.getElementById('defbar');
    if (s.auth_default) db.classList.remove('hide'); else db.classList.add('hide');
  }
  if (s.calib) {
    const cb = document.getElementById('calbar');
    if (s.calib.state && s.calib.state.active) {
      cb.classList.remove('hide');
      document.getElementById('calbar_tx').textContent = 'Weekly 100% calibration: ' + s.calib.status_line;
    } else cb.classList.add('hide');
    const cs = document.getElementById('calstate');
    if (cs && s.calib.status_line) cs.textContent = s.calib.status_line;
    const ab = document.getElementById('cal_abort');
    if (ab) { if (s.calib.state && s.calib.state.active) ab.classList.remove('hide'); else ab.classList.add('hide'); }
  }
  syncHistInvSelect(s);
}
function renderInverters(s) {
  function one(k, v) {
    const m = MODE_PILL(v.mode);
    const stale = v.data_age_s == null || v.data_age_s > 180;
    const cls = v.soc == null ? '' : v.soc < 30 ? 'vlo' : v.soc < 50 ? 'lo' : '';
    const last = v.last_rule ? `<b>${esc(v.last_rule[0])}</b> ${esc(v.last_rule[1] || '')}` : '<span class="dimtx">—</span>';
    const supportsGear = !v.capabilities || v.capabilities.supports_charge_gear !== false;
    const gear = !supportsGear ? '<span class="dimtx">n/a</span>'
      : v.gear == null ? '—' : 'C' + v.gear + (v.gear === 0 ? ' <span class="dimtx">(no AC charge)</span>' : '');
    const pv = v.pv_w != null && v.pv_w > 0 ? esc(String(Math.round(v.pv_w))) + ' W' : '<span class="dimtx">—</span>';
    const brand = v.brand ? `<span class="brandtag">${esc(v.brand)}</span>` : '';
    const fault = v.batt_fault
      ? `<span class="pill bfault" title="${v.fault_w ? 'fault regs ' + esc(JSON.stringify(v.fault_w)) : 'battery voltage collapsed while running'}">BATT FAULT</span>`
      : '';
    const battv = v.batt_v != null ? ` <i class="dimtx">${f(v.batt_v)}V</i>` : '';
    // Live operating state (1 = on grid, 2 = on battery); shown only when it
    // disagrees with the programmed work mode, e.g. battery priority but the
    // inverter is passing through the grid below its back-gate SoC.
    const opSrc = v.op_state === 1 ? 'grid' : v.op_state === 2 ? 'batt' : null;
    const mm = opSrc && ((MODE(v.mode) === 'battery' && opSrc === 'grid') || (MODE(v.mode) === 'mains' && opSrc === 'batt'))
      ? ` <i class="dimtx" title="inverter reports it is running on ${opSrc === 'grid' ? 'grid' : 'battery'} while its programmed work mode is ${MODE(v.mode)}">on ${opSrc}</i>`
      : '';
    return `<tr><td class="name">${esc(k)}${brand}</td><td><span class="pill ${m[1]}">${m[0]}</span>${mm}${fault}</td>` +
      `<td><div class="soc"><div class="bar"><i class="${cls}" style="width:${Math.min(v.soc || 0, 100)}%"></i></div><span>${f(v.soc)}%${battv}</span></div></td>` +
      `<td class="num">${f(v.load_w)} W</td><td class="num">${pv}</td><td class="num">${f(v.ac_v)} V</td>` +
      `<td class="hide-s">${gear}</td><td class="last hide-s">${last}</td>` +
      `<td class="num hide-s ${stale ? 'stale' : 'dimtx'}">${f(v.data_age_s)} s</td></tr>`;
  }
  document.getElementById('invb').innerHTML = invIds(s).map(k => one(k, s.inverters[k])).join('');
}

/* ---------- energy flow diagram ---------- */
function flowSvg(k, v, gridLabel, gridVMin) {
  const soc = f(v.soc), gmin = gridVMin || 180, gridOk = v.ac_v != null && v.ac_v >= gmin;
  const batt = v.batt_flow || 'idle', pv = v.pv || 'night', loadW = v.load_w || 0;
  const mode = MODE_PILL(v.mode)[0];
  const P = {
    pv: 'M60,104 V136 Q60,160 84,160 H122',
    grid: 'M280,104 V136 Q280,160 256,160 H218',
    batt: 'M122,178 H84 Q60,178 60,202 V236',
    load: 'M218,178 H256 Q280,178 280,202 V236'
  };
  const seg = (n, on, rev) => `<path class="track" d="${P[n]}"/><path class="flow${on ? '' : ' off'}${on && rev ? ' rev' : ''}" d="${P[n]}"/>`;
  const pvOn = pv === 'charging' || (v.pv_w != null && v.pv_w > 50);
  const isMains = MODE(v.mode) === 'mains';
  const gridOn = v.grid_feed != null ? !!v.grid_feed : (isMains && gridOk);
  const feeding = v.grid_feed === true && !isMains;
  const loadOn = loadW > 0;
  const disch = batt === 'discharge' || batt === 'discharging';
  const battOn = batt === 'charge' || disch;
  const pvTxt = (v.pv_w != null && v.pv_w > 0) ? Math.round(v.pv_w) + ' W'
    : pv === 'charging' ? 'charging' : pv === 'idle' ? 'no charge' : 'night';
  const gridTxt = gridOk ? (f(v.ac_v) + ' V') : 'GRID OUT';
  const battTxt = batt === 'charge' ? 'charging' : disch ? 'discharging' : batt === 'warming' ? 'warming up' : 'idle';
  const battLab = v.batt_fault ? 'BATT FAULT' : battTxt;
  const sw = 56 * Math.max(0, Math.min(v.soc || 0, 100)) / 100, B = '#0e1619', C = '#3aa4ec';
  const lab = (x, y, txt, on, anchor, cls) => `<text class="vlab${cls ? ' ' + cls : ''}${on ? '' : ' dim'}" x="${x}" y="${y}"${anchor ? ' text-anchor="' + anchor + '"' : ''}>${esc(txt)}</text>`;
  return `<div class="flowbox"><svg viewBox="0 0 340 320" role="img" aria-label="Energy flow ${esc(k)}">
  ${seg('pv', pvOn)}${seg('grid', gridOn)}${seg('batt', battOn, disch)}${seg('load', loadOn)}
  ${lab(72, 150, pvTxt, pvOn)}${lab(268, feeding ? 135 : 150, gridTxt, gridOn, 'end')}${feeding ? lab(268, 150, 'feeding', true, 'end') : ''}
  ${lab(batt === 'warming' ? 14 : 72, 214, battLab, battOn || v.batt_fault, '', v.batt_fault ? 'bfault' : '')}${lab(268, 214, loadW + ' W', loadOn, 'end')}
  <g class="node${pvOn ? '' : pv === 'idle' ? ' stby' : ' off'}" transform="translate(60,44)">
   <rect x="-32" y="-26" width="64" height="44" rx="5" fill="${C}"/>
   <path d="M-32,-12 H32 M-32,2 H32 M-11,-26 V18 M11,-26 V18" stroke="${B}" stroke-width="2.4" fill="none"/>
   <rect x="-4" y="18" width="8" height="7" fill="${C}"/><rect x="-15" y="25" width="30" height="5" rx="2.5" fill="${C}"/></g>
  <text class="nlab" x="60" y="88" text-anchor="middle">PV</text>
  <g class="node${gridOn ? '' : gridOk ? ' stby' : ' off'}" transform="translate(280,44)" stroke="${C}" stroke-width="3.4" fill="none" stroke-linecap="round" stroke-linejoin="round">
   <path d="M-11,28 L-5,-24 H5 L11,28 Z M-18,-12 H18 M-15,-1 H15 M-10,11 H10 M-5,-24 L-18,-12 M5,-24 L18,-12"/></g>
  <text class="nlab" x="280" y="88" text-anchor="middle">${esc(gridLabel || 'Grid')}</text>
  <g transform="translate(170,169)">
   <rect x="-34" y="-24" width="68" height="48" rx="8" fill="${C}"/>
   <rect x="-27" y="-17" width="54" height="15" rx="3" fill="${B}"/>
   <text x="0" y="-5" text-anchor="middle" font-size="11.5" font-weight="700" fill="#7fd0ff">${esc(k)}</text>
   <text x="0" y="17" text-anchor="middle" font-size="13" font-weight="700" fill="${B}">${esc(mode)}</text></g>
  <g class="node${battOn ? '' : ' stby'}" transform="translate(60,262)">
   <rect x="-32" y="-17" width="64" height="34" rx="6" fill="${C}"/>
   <rect x="-17" y="-23" width="10" height="7" rx="1.5" fill="${C}"/><rect x="7" y="-23" width="10" height="7" rx="1.5" fill="${C}"/>
   <rect x="-28" y="-13" width="56" height="26" rx="4" fill="${B}"/>
   <rect x="-28" y="-13" width="${sw}" height="26" rx="4" fill="${C}"/></g>
  <text class="nlab" x="60" y="304" text-anchor="middle">Battery</text>
  ${lab(102, 267, soc + '%', v.soc != null)}
  <g class="node${loadOn ? '' : ' off'}" transform="translate(280,262)">
   <path d="M-28,-2 L0,-25 L28,-2 Z" fill="${C}"/>
   <rect x="-22" y="-3" width="44" height="28" rx="2" fill="${C}"/>
   <rect x="-6" y="10" width="12" height="15" rx="1.5" fill="${B}"/></g>
  <text class="nlab" x="280" y="304" text-anchor="middle">Load</text>
 </svg></div>`;
}
function renderFlow(s) {
  document.getElementById('flow').innerHTML = invIds(s).map(k => flowSvg(k, s.inverters[k], s.grid_label, s.grid_v_min)).join('');
}

/* ---------- rule editor (form) ---------- */
const DOWS = ['Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun'];
const COND_DEFS = {
  mode_is: { label: 'Work mode is', mk: () => ({ type: 'mode_is', value: 'battery' }), inputs: [{ k: 'value', type: 'sel', opts: ['battery', 'mains'] }] },
  soc_below: { label: 'SoC below', mk: () => ({ type: 'soc_below', pct: 50 }), inputs: [{ k: 'pct', type: 'num', suf: '%' }] },
  soc_above: { label: 'SoC above', mk: () => ({ type: 'soc_above', pct: 90 }), inputs: [{ k: 'pct', type: 'num', suf: '%' }] },
  load_above_pct: { label: 'Load above', mk: () => ({ type: 'load_above_pct', pct: 70, for_min: 5 }), inputs: [{ k: 'pct', type: 'num', suf: '% rated' }, { k: 'for_min', type: 'num', suf: 'min' }] },
  load_below_pct: { label: 'Load below', mk: () => ({ type: 'load_below_pct', pct: 40, for_min: 10 }), inputs: [{ k: 'pct', type: 'num', suf: '% rated' }, { k: 'for_min', type: 'num', suf: 'min' }] },
  time_between: { label: 'Time between', mk: () => ({ type: 'time_between', start: 'sunset+15', end: 'sunrise' }), inputs: [{ k: 'start', type: 'tok' }, { k: 'x', type: 'plain', txt: 'and' }, { k: 'end', type: 'tok' }] },
  grid_out: { label: 'Grid is out (AC-in low)', mk: () => ({ type: 'grid_out' }), inputs: [] },
  rainy_season: { label: 'Rainy season', mk: () => ({ type: 'rainy_season' }), inputs: [] },
  slope_above: { label: 'SoC rising faster than', mk: () => ({ type: 'slope_above', pct: 1.0 }), inputs: [{ k: 'pct', type: 'num', suf: '%/30min' }] },
  forecast_soc_below: { label: 'Forecast SoC at sunset below', mk: () => ({ type: 'forecast_soc_below', pct: 90 }), inputs: [{ k: 'pct', type: 'num', suf: '%' }] },
  energy_covers: { label: 'Battery covers overnight load until', mk: () => ({ type: 'energy_covers', until: 'sunrise+120' }), inputs: [{ k: 'until', type: 'tok' }] },
  gear_is: { label: 'Charging gear is', mk: () => ({ type: 'gear_is', value: 0 }), inputs: [{ k: 'value', type: 'sel', opts: ['C0', 'C1', 'C2', 'C3', 'C4', 'C5', 'C6'], num: true }] },
  dow_is: { label: 'Weekday is', mk: () => ({ type: 'dow_is', dow: 6 }), inputs: [{ k: 'dow', type: 'sel', opts: DOWS, num: true }] }
};
const ACTION_DEFS = {
  set_mode: { label: 'Switch work mode to', mk: () => ({ type: 'set_mode', value: 'mains' }), inputs: [{ k: 'value', type: 'sel', opts: ['mains', 'battery'] }] },
  notify: { label: 'Event only (never writes):', mk: () => ({ type: 'notify', message: 'what happened' }), inputs: [{ k: 'message', type: 'txt', ph: 'what happened' }] },
  propose: { label: 'Proposal (needs your approval):', mk: () => ({ type: 'propose', message: 'what to do' }), inputs: [{ k: 'message', type: 'txt', ph: 'what to do' }] },
  propose_gear: { label: 'Propose charging gear', mk: () => ({ type: 'propose_gear', value: 1 }), inputs: [{ k: 'value', type: 'sel', opts: ['C1', 'C2', 'C3', 'C4', 'C5', 'C6'], num: true }] }
};
const slugify = s => s.toLowerCase().replace(/[^a-z0-9]+/g, '_').replace(/^_+|_+$/g, '').slice(0, 24) || 'rule';
function cK(i, k, v, num) { if (num) { v = parseFloat(v); if (isNaN(v)) return; } RULE_EDIT.when[i][k] = v; }
function aK(i, k, v, num) { if (num) { v = parseFloat(v); if (isNaN(v)) return; } RULE_EDIT.actions[i][k] = v; }
function ruleScope(id, on) {
  const arr = RULE_EDIT.inverters || (RULE_EDIT.inverters = []);
  if (on) { if (!arr.includes(id)) arr.push(id); }
  else RULE_EDIT.inverters = arr.filter(x => x !== id);
}
function addCond(t) { RULE_EDIT.when.push(COND_DEFS[t].mk()); renderEditor(); }
function delCond(i) { RULE_EDIT.when.splice(i, 1); renderEditor(); }
function chgCondType(i, t) { RULE_EDIT.when[i] = COND_DEFS[t].mk(); renderEditor(); }
function addAction(t) { RULE_EDIT.actions.push(ACTION_DEFS[t].mk()); renderEditor(); }
function delAct(i) { RULE_EDIT.actions.splice(i, 1); renderEditor(); }
function chgActType(i, t) { RULE_EDIT.actions[i] = ACTION_DEFS[t].mk(); renderEditor(); }
function rowCtl(kind, i, d, c) {
  const v = c[d.k];
  const h = `${kind}K(${i},'${d.k}',this.value${(d.num || d.type === 'num') ? ',1' : ''})`;
  if (d.type === 'sel') return `<select onchange="${h}">` + d.opts.map((o, oi) => {
    const ov = d.num ? (d.opts[0] === 'C1' ? oi + 1 : oi) : o;
    return `<option value="${ov}" ${v == ov ? 'selected' : ''}>${esc(String(o))}</option>`;
  }).join('') + `</select>`;
  if (d.type === 'num') return `<input type="number" step="any" style="width:72px" value="${v == null ? '' : v}" oninput="${h}">` + (d.suf ? ` <span class="suf">${esc(d.suf)}</span>` : '');
  if (d.type === 'txt') return `<input type="text" class="msg" value="${esc(v == null ? '' : v)}" placeholder="${esc(d.ph || '')}" oninput="${h}">`;
  if (d.type === 'tok') return `<input type="text" class="tok" list="timetok" value="${esc(v == null ? '' : v)}" placeholder="10:00 or sunset-240" oninput="${h}">`;
  if (d.type === 'plain') return `<span class="suf">${esc(d.txt)}</span>`;
  return '';
}
function condRowHtml(i) {
  const c = RULE_EDIT.when[i];
  return `<div class="erow"><select class="tsel" onchange="chgCondType(${i},this.value)">` +
    Object.keys(COND_DEFS).map(t => `<option value="${t}" ${t === c.type ? 'selected' : ''}>${esc(COND_DEFS[t].label)}</option>`).join('') +
    `</select>` + COND_DEFS[c.type].inputs.map(d => rowCtl('c', i, d, c)).join('') +
    ` <button class="xbtn" title="remove condition" onclick="delCond(${i})">&times;</button></div>`;
}
function actRowHtml(i) {
  const a = RULE_EDIT.actions[i];
  return `<div class="erow"><select class="tsel" onchange="chgActType(${i},this.value)">` +
    Object.keys(ACTION_DEFS).map(t => `<option value="${t}" ${t === a.type ? 'selected' : ''}>${esc(ACTION_DEFS[t].label)}</option>`).join('') +
    `</select>` + ACTION_DEFS[a.type].inputs.map(d => rowCtl('a', i, d, a)).join('') +
    ` <button class="xbtn" title="remove action" onclick="delAct(${i})">&times;</button></div>`;
}
function renderEditor() {
  const el = document.getElementById('editorBox');
  if (!RULE_EDIT) { el.innerHTML = ''; return; }
  const e = RULE_EDIT;
  el.innerHTML = `<div class="panel acc">
  <div class="frow"><label>Rule name <input type="text" style="width:220px" value="${esc(e.name)}" oninput="RULE_EDIT.name=this.value"></label>
  <label><input type="checkbox" ${e.once ? 'checked' : ''} onchange="RULE_EDIT.once=this.checked"> run once per day</label>
  <label><input type="checkbox" ${e.alert ? 'checked' : ''} onchange="RULE_EDIT.alert=this.checked"> send Telegram alert</label></div>
  <div class="frow"><span class="dimtx">Apply to:</span>${invIds(STATE).map(id =>
    `<label style="margin-right:10px"><input type="checkbox" ${(e.inverters || []).includes(id) ? 'checked' : ''} onchange="ruleScope('${esc(id)}',this.checked)"> ${esc(id)}</label>`).join('')}
  <span class="hint">none checked = all inverters</span></div>
  <div class="esec">WHEN &mdash; all must match</div>
  ${e.when.map((c, i) => condRowHtml(i)).join('') || '<div class="hint">no conditions yet</div>'}
  <select class="addsel" onchange="if(this.value){addCond(this.value);}this.selectedIndex=0">
   <option value="">+ add condition&hellip;</option>
   ${Object.keys(COND_DEFS).map(t => `<option value="${t}">${esc(COND_DEFS[t].label)}</option>`).join('')}</select>
  <div class="esec">THEN</div>
  ${e.actions.map((a, i) => actRowHtml(i)).join('') || '<div class="hint">no actions yet</div>'}
  <select class="addsel" onchange="if(this.value){addAction(this.value);}this.selectedIndex=0">
   <option value="">+ add action&hellip;</option>
   ${Object.keys(ACTION_DEFS).map(t => `<option value="${t}">${esc(ACTION_DEFS[t].label)}</option>`).join('')}</select>
  <div class="frow" style="margin-top:12px"><button class="pri" onclick="saveEdit()">Save rule</button>
  <button onclick="RULE_EDIT=null;renderEditor()">Cancel</button></div>
 </div>`;
}
function editRule(i) {
  const r = RULES.rules[i];
  if (RULE_EDIT && RULE_EDIT.old_id === r.id) { RULE_EDIT = null; renderEditor(); return; }
  const cp = o => JSON.parse(JSON.stringify(o));
  RULE_EDIT = {
    id: r.id, old_id: r.id, name: r.name || r.id, enabled: r.enabled, alert: !!r.alert, once: r.once,
    inverters: cp(r.raw.inverters || []),
    when: cp(r.raw.when), actions: cp(r.raw.actions)
  };
  renderEditor();
  if (document.getElementById('editorBox').scrollIntoView)
    document.getElementById('editorBox').scrollIntoView({ behavior: 'smooth', block: 'start' });
}
function addRule() {
  RULE_EDIT = {
    id: null, old_id: null, name: '', enabled: true, alert: true, once: false, inverters: [],
    when: [COND_DEFS.soc_below.mk()], actions: [ACTION_DEFS.set_mode.mk()]
  };
  renderEditor();
  if (document.getElementById('editorBox').scrollIntoView)
    document.getElementById('editorBox').scrollIntoView({ behavior: 'smooth', block: 'start' });
}
async function saveEdit() {
  const e = RULE_EDIT;
  const name = (e.name || '').trim();
  if (!name) { toast('Give the rule a name first', true); return; }
  if (!e.when.length) { toast('Add at least one condition (WHEN)', true); return; }
  if (!e.actions.length) { toast('Add at least one action (THEN)', true); return; }
  const rule = {
    id: e.id || slugify(name), name: name, enabled: e.enabled, alert: !!e.alert,
    when: e.when, actions: e.actions
  };
  if (e.once) rule.once_per_day = true;
  if (e.inverters && e.inverters.length) rule.inverters = e.inverters;
  const j = await apiRules({ op: 'save_rule', rule: rule, old_id: e.old_id });
  if (j.ok !== false) { RULE_EDIT = null; toast(e.old_id ? 'Rule updated' : 'Rule created'); loadRules(); }
}

/* ---------- rules table ---------- */
function renderRules() {
  if (!RULES) return;
  const s = RULES.settings;
  document.getElementById('setrow').innerHTML =
    `<label>Sunrise <input id="g_sunrise" value="${esc(s.sunrise)}"></label>` +
    `<label>Sunset <input id="g_sunset" value="${esc(s.sunset)}"></label>` +
    `<label>Rainy months <input id="g_rainy" class="wide" value="${esc((s.rainy_months || []).join(','))}"></label>` +
    `<label>Charge cut-off <input id="g_cc" value="${esc(s.charge_cut)}"> %</label>` +
    `<button class="sm pri" onclick="saveSettings()">Save</button>`;
  const n = RULES.rules.length;
  document.getElementById('ruleList').innerHTML = RULES.rules.map((r, i) => {
    const editing = RULE_EDIT && RULE_EDIT.old_id === r.id;
    const up = i > 0 ? `<button class="sm" title="move up" onclick="apiRules({op:'move',id:'${esc(r.id)}',dir:'up'}).then(loadRules)">&uarr;</button>` : '<button class="sm" disabled>&uarr;</button>';
    const dn = i < n - 1 ? `<button class="sm" title="move down" onclick="apiRules({op:'move',id:'${esc(r.id)}',dir:'down'}).then(loadRules)">&darr;</button>` : '<button class="sm" disabled>&darr;</button>';
    const alBtn = `<button class="alpill ${r.alert ? 'on' : ''}" title="${r.alert ? 'Telegram alert ON — click to mute' : 'Telegram alert OFF — click to enable'}" onclick="apiRules({op:'toggle_alert',id:'${esc(r.id)}',alert:${r.alert ? 'false' : 'true'}}).then(loadRules)">${r.alert ? '&#x1F514; alert' : '&#x1F515; muted'}</button>`;
    return `<tr class="${r.enabled ? '' : 'rdis'}">
   <td class="en"><input type="checkbox" ${r.enabled ? 'checked' : ''} onchange="apiRules({op:'toggle',id:'${esc(r.id)}',enabled:this.checked}).then(loadRules)"></td>
   <td><div class="rname">${esc(r.name || r.id)}<span class="rid">#${esc(r.id)}</span>${alBtn}${r.once ? '<span class="once">once a day</span>' : ''}${r.raw && r.raw.inverters && r.raw.inverters.length ? `<span class="rid">&#x1F3F0; ${esc(r.raw.inverters.join(', '))}</span>` : ''}</div>
   <div class="rdesc">${esc(r.summary)}</div></td>
   <td class="rstat" id="rs_${esc(r.id)}"><span class="hint">&hellip;</span></td>
   <td class="hide-s"><div class="ops">${up}${dn}
    <button class="sm" onclick="editRule(${i})">${editing ? 'Close' : 'Edit'}</button>
    <button class="sm danger" onclick="delRule(${i})">Delete</button></div></td></tr>`;
  }).join('');
}
function renderRuleStatus(s) {
  if (!s || !s.rule_status) return;
  const ids = invIds(s);
  const map = {};
  for (const inv of Object.keys(s.rule_status))
    for (const e of s.rule_status[inv] || []) (map[e.id] = map[e.id] || {})[inv] = e;
  for (const id of Object.keys(map)) {
    const el = document.getElementById('rs_' + id);
    if (!el) continue;
    el.innerHTML = ids.map(inv => {
      const e = map[id][inv];
      if (!e) return `<div class="rs rs-wait"><b>${esc(inv)}</b> no data</div>`;
      const tag = !e.enabled ? 'off' : e.done ? 'done today' : e.matched ? 'FIRES NOW' : 'armed';
      const cls = !e.enabled ? 'rs-dis' : e.done ? 'rs-done' : e.matched ? 'rs-on' : 'rs-wait';
      const tip = (e.conds || []).map(c => (c.ok ? '\u2713 ' : '\u2717 ') + c.text).join('\n');
      return `<div class="rs ${cls}"><b>${esc(inv)}</b> ${tag}` +
        (e.matched && e.would ? `<div class="rsw">would: ${esc(e.would)}</div>` : '') +
        (e.next_at ? `<div class="rsn">window from ${esc(e.next_at)}</div>` : '') +
        ` <button class="rsdet" onclick="showRuleStatus('${esc(inv)}','${esc(id)}')" title="${esc(tip)}">why?</button></div>`;
    }).join('');
  }
}
function showRuleStatus(inv, id) {
  const list = STATE && STATE.rule_status && STATE.rule_status[inv];
  const e = list && list.find(x => x.id === id);
  if (!e) return;
  document.getElementById('mbox').innerHTML = `<h3>${esc(e.name)} &mdash; ${esc(inv)}</h3>
  <div class="frow"><span class="${e.matched ? 'rs-tag-on' : 'dimtx'}">${e.matched ? 'ALL CONDITIONS MATCH' : 'not all conditions match'}</span></div>
  ${(e.conds || []).map(c => `<div class="frow"><span class="${c.ok ? 'rs-ck' : 'rs-x'}">${c.ok ? '\u2713' : '\u2717'}</span> ${esc(c.text)}</div>`).join('')}
  ${e.matched && e.would ? `<div class="frow"><span class="dimtx">would do:</span> <b>${esc(e.would)}</b></div>` : ''}
  ${e.next_at ? `<div class="frow"><span class="dimtx">earliest window opens</span> ${esc(e.next_at)}</div>` : ''}
  <div class="hint" style="margin:9px 0">Live evaluation against current inverter data, refreshes every 5 s, never writes.</div>
  <div class="frow"><button onclick="closeModal()">Close</button></div>`;
  document.getElementById('modal').classList.add('open');
}
async function apiRules(body) {
  let j = {};
  try {
    const r = await apiFetch('/rules', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
    j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) { toast(j.error || ('HTTP ' + r.status), true); return j; }
  } catch (e) { toast('Cannot reach controller', true); return { ok: false }; }
  if (body.op === 'toggle') toast('Rule ' + (body.enabled ? 'enabled' : 'disabled'));
  if (body.op === 'toggle_alert') toast('Rule alert ' + (body.alert ? 'ON' : 'muted'));
  if (body.op === 'move') toast('Order updated');
  return j;
}
async function loadRules() {
  try { const r = await apiFetch('/rules'); RULES = await r.json(); renderRules(); } catch (e) {}
}
async function delRule(i) {
  const r = RULES.rules[i];
  if (!confirm('Delete rule "' + (r.name || r.id) + '"?')) return;
  const j = await apiRules({ op: 'delete', id: r.id });
  if (j.ok !== false) { toast('Rule deleted'); loadRules(); }
}
async function saveSettings() {
  const g = id => document.getElementById(id).value;
  const rainy = g('g_rainy').split(',').map(x => parseInt(x.trim(), 10)).filter(x => !isNaN(x));
  const j = await apiRules({
    op: 'save_settings', settings: {
      sunrise: g('g_sunrise').trim(), sunset: g('g_sunset').trim(),
      rainy_months: rainy, charge_cut: parseFloat(g('g_cc'))
    }
  });
  if (j.ok !== false) { toast('Settings saved'); loadRules(); }
}

/* ---------- alerts ---------- */
async function apiPost(url, body) {
  let j = {};
  try {
    const r = await apiFetch(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
    j = await r.json().catch(() => ({}));
    if (!r.ok || j.ok === false) { toast(j.error || ('HTTP ' + r.status), true); return j; }
  } catch (e) { toast('Cannot reach controller', true); return { ok: false }; }
  return j;
}
function renderAlerts() {
  if (!ALERTS) return;
  const g = id => document.getElementById(id);
  const t = ALERTS.channels.telegram, ev = ALERTS.events;
  g('alstate').textContent = t.enabled ? 'telegram on' : 'off';
  g('alerts_box').innerHTML =
    `<div class="frow"><label><input type="checkbox" id="al_en" ${t.enabled ? 'checked' : ''}> Telegram enabled</label>
   <label><input type="checkbox" id="al_silent" ${t.silent ? 'checked' : ''}> silent (no sound)</label></div>
  <div class="frow"><label>Bot token <input id="al_tok" type="password" class="wide" placeholder="${t.token ? 'saved ' + esc(t.token) + ' - leave empty to keep' : 'paste the BotFather token'}"></label></div>
  <div class="frow"><label>Chat ID <input id="al_chat" class="wide" value="${esc(t.chat_id)}" placeholder="message the bot once, then Find my chat"></label>
   <button class="sm" onclick="alLookup()">Find my chat</button></div>
  <div class="frow" id="al_chats"></div>
  <div class="frow">notify on:
   <label><input type="checkbox" id="al_e_grid_out" ${ev.grid_out ? 'checked' : ''}> grid out</label>
   <label><input type="checkbox" id="al_e_grid_clear" ${ev.grid_clear ? 'checked' : ''}> grid back</label>
   <label><input type="checkbox" id="al_e_exec" ${ev.exec ? 'checked' : ''}> real writes</label>
   <label><input type="checkbox" id="al_e_rule_match" ${ev.rule_match !== false ? 'checked' : ''}> rule matches (per-rule)</label>
   <label><input type="checkbox" id="al_e_read_fail" ${ev.read_fail ? 'checked' : ''}> telemetry lost</label>
   <label><input type="checkbox" id="al_e_calib" ${ev.calib !== false ? 'checked' : ''}> calibration</label>
   <label><input type="checkbox" id="al_e_pv_drop" ${ev.pv_drop !== false ? 'checked' : ''}> PV drop (MCB)</label></div>
  <div class="frow"><button class="sm pri" onclick="alSave()">Save</button>
   <span class="hint">token is stored on the gateway only (alerts.json, chmod 600)</span></div>`;
}
async function loadAlerts() {
  try { const r = await apiFetch('/alerts'); ALERTS = await r.json(); renderAlerts(); } catch (e) {}
}
async function alSave() {
  const g = id => document.getElementById(id);
  const j = await apiPost('/alerts', {
    op: 'save', config: {
      events: {
        grid_out: g('al_e_grid_out').checked, grid_clear: g('al_e_grid_clear').checked,
        exec: g('al_e_exec').checked, rule_match: g('al_e_rule_match').checked,
        read_fail: g('al_e_read_fail').checked,
        calib: g('al_e_calib').checked, pv_drop: g('al_e_pv_drop').checked
      },
      channels: {
        telegram: {
          enabled: g('al_en').checked, silent: g('al_silent').checked,
          token: g('al_tok').value.trim(), chat_id: g('al_chat').value.trim()
        }
      }
    }
  });
  if (j.ok !== false) { ALERTS = j.config; renderAlerts(); toast('Alert settings saved'); }
}
async function alLookup() {
  const j = await apiPost('/alerts', { op: 'lookup' });
  if (j.ok === false) return;
  const ids = Object.keys(j.chats || {});
  if (!ids.length) { toast('No chats found - send the bot any message (e.g. "hi"), then retry', true); return; }
  document.getElementById('al_chats').innerHTML = ids.map(id =>
    `<button class="sm" onclick="alPick('${esc(id)}','${esc(j.chats[id] || '')}')">${esc(id)} ${esc(j.chats[id] || '')}</button>`).join(' ');
}
function alPick(id, name) { document.getElementById('al_chat').value = id; toast('Chat id set: ' + (name || id)); }
async function alTest() { const j = await apiPost('/alerts', { op: 'test' }); if (j.ok !== false) toast('Test sent - check Telegram'); }

/* ---------- weekly 100% calibration ---------- */
const CAL_DAYS = ['Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun'];
function renderCalib() {
  if (!CALIB || !CALIB.config) return;
  const g = id => document.getElementById(id);
  const c = CALIB.config, st = CALIB.state || {}, av = CALIB.available_inverters || invIds(STATE);
  const sel = c.scope === 'selected', invs = c.inverters || [];
  g('calstate').textContent = CALIB.status_line || '';
  const ab = g('cal_abort');
  if (st.active) ab.classList.remove('hide'); else ab.classList.add('hide');
  const invCbs = av.map(k => `<label><input type="checkbox" id="cal_inv_${esc(k)}" ${invs.includes(k) ? 'checked' : ''} ${sel ? '' : 'disabled'}> ${esc(k)}</label>`).join('');
  const dayOpts = CAL_DAYS.map((d, i) => `<option value="${i}"${i === c.dow ? ' selected' : ''}>${d}</option>`).join('');
  let detail = '';
  if (st.active && st.targets) {
    const items = Object.keys(st.targets).sort().map(k => {
      const t = st.targets[k];
      const s = t.reached && t.restored ? `&#10003; reached 100% &amp; restored &rarr; ${t.prev_cut}%`
        : t.reached ? `&#10003; reached 100% &middot; restoring &rarr; ${t.prev_cut}%`
        : `charging to 100% (max ${t.max_soc != null ? t.max_soc + '%' : '—'}, restore &rarr; ${t.prev_cut}%)`;
      return `<span class="dchip on"><b>${esc(k)}</b>: ${s}</span>`;
    }).join('');
    detail = `<div class="frow" style="margin:6px 0">${items}</div>`;
  } else if (st.last_run) {
    detail = `<div class="frow"><span class="hint">Last run (${esc(st.last_run.started_day || '?')}): ${esc(st.last_run.summary || '')}</span></div>`;
  }
  g('calib_box').innerHTML =
    `<div class="frow"><label><input type="checkbox" id="cal_en" ${c.enabled ? 'checked' : ''}> Enabled</label></div>
  <div class="frow">Apply to:
   <label><input type="radio" name="cal_scope" id="cal_sc_all" value="all" ${!sel ? 'checked' : ''} onchange="calScopeChange()"> All inverters (global)</label>
   <label><input type="radio" name="cal_scope" id="cal_sc_sel" value="selected" ${sel ? 'checked' : ''} onchange="calScopeChange()"> Selected inverters:</label>
   <span id="cal_invs" style="display:inline-flex;gap:10px;opacity:${sel ? '1' : '.45'}">${invCbs}</span></div>
  <div class="frow">
   <label>Day <select id="cal_dow">${dayOpts}</select></label>
   <label>Time <input id="cal_time" style="width:74px" value="${esc(c.time || '10:00')}" placeholder="10:00"></label>
   <label>Retry cap <input id="cal_days" type="number" min="1" max="7" value="${c.max_days || 3}"> days</label>
   <label>Fallback restore <input id="cal_rest" type="number" min="50" max="99" value="${c.restore_pct || 95}"> %</label></div>
  ${detail}
  <div class="frow"><button class="sm pri" onclick="calSave()">Save</button>
   <span class="hint">Raises charge cut-off to 100% and retries daily until each target reaches 100% SoC, then restores its previous cut-off. Only writes when Real actions is ON.</span></div>`;
}
function calScopeChange() {
  if (!CALIB) return;
  const g = id => document.getElementById(id);
  const sel = g('cal_sc_sel').checked;
  const av = CALIB.available_inverters || invIds(STATE);
  av.forEach(k => { const el = g('cal_inv_' + k); if (el) el.disabled = !sel; });
  const wrap = g('cal_invs');
  if (wrap && wrap.style) wrap.style.opacity = sel ? '1' : '.45';
}
async function loadCalib() {
  try { const r = await apiFetch('/calib'); if (r.ok) { CALIB = await r.json(); renderCalib(); } } catch (e) {}
}
async function calSave() {
  if (!CALIB) return;
  const g = id => document.getElementById(id);
  const enabled = g('cal_en').checked;
  const scope = g('cal_sc_sel').checked ? 'selected' : 'all';
  const av = CALIB.available_inverters || invIds(STATE);
  const inverters = av.filter(k => { const el = g('cal_inv_' + k); return el && el.checked; });
  if (scope === 'selected' && enabled && !inverters.length) { toast('Pick at least one inverter', true); return; }
  const j = await apiPost('/calib', {
    op: 'save', config: {
      enabled, scope, inverters,
      dow: parseInt(g('cal_dow').value, 10),
      time: g('cal_time').value.trim(),
      max_days: parseInt(g('cal_days').value, 10),
      restore_pct: parseInt(g('cal_rest').value, 10)
    }
  });
  if (j.ok !== false && j.calib) { CALIB = j.calib; renderCalib(); toast('Calibration settings saved'); }
}
async function calAbort() {
  if (!confirm('Abort active calibration and restore charge cut-off on all targets now?')) return;
  const j = await apiPost('/calib', { op: 'abort', go: true });
  if (j.ok !== false && j.calib) { CALIB = j.calib; renderCalib(); toast('Calibration aborted — charge cut-off restored'); tick(); }
}

/* ---------- web admin login ---------- */
function renderAuth() {
  if (!AUTH) return;
  const g = id => document.getElementById(id);
  g('auth_state').textContent = AUTH.default ? 'default password active' : 'user: ' + AUTH.user;
  if (AUTH.default) g('defbar').classList.remove('hide'); else g('defbar').classList.add('hide');
  g('auth_box').innerHTML =
    (AUTH.default ? '<div class="hint" style="color:#ffd58a;margin-bottom:8px">Still using the default login (admin / admin). Pick a new password below.</div>' : '') +
    `<div class="authgrid">
   <label for="au_user">Username</label><input id="au_user" autocomplete="username" value="${esc(AUTH.user)}">
   <label for="au_cur">Current password</label><input id="au_cur" type="password" autocomplete="current-password" placeholder="required to save">
   <label for="au_new">New password</label><input id="au_new" type="password" autocomplete="new-password" placeholder="leave empty to keep current">
   <label for="au_new2">Confirm new password</label><input id="au_new2" type="password" autocomplete="new-password" placeholder="repeat new password">
  </div>
  <div class="frow"><button class="sm pri" onclick="authSave()">Save login</button>
   <span class="hint">Stored salted + PBKDF2-hashed on the gateway (auth.json, chmod 600). Saving signs out all sessions on every device.</span></div>`;
}
async function loadAuth() {
  try { const r = await apiFetch('/auth'); if (r.ok) { AUTH = await r.json(); renderAuth(); } } catch (e) {}
}
async function authSave() {
  const g = id => document.getElementById(id);
  const user = g('au_user').value.trim(), cur = g('au_cur').value, pw = g('au_new').value, pw2 = g('au_new2').value;
  if (!cur) { toast('Enter current password', true); return; }
  if (!user || user.includes(':') || /\s/.test(user)) { toast('Username cannot be empty, contain spaces, or :', true); return; }
  if (pw && pw.length < 4) { toast('New password must be at least 4 characters', true); return; }
  if (pw !== pw2) { toast('New passwords do not match', true); return; }
  if (!pw && AUTH && user === AUTH.user) { toast('Enter a new username or new password', true); return; }
  const j = await apiPost('/auth', { op: 'change', current: cur, user, password: pw });
  if (j.ok === false) return;
  AUTH = j.auth; renderAuth();
  toast('Login updated - all sessions signed out, redirecting to the login screen');
  setTimeout(() => { location.href = '/login'; }, 900);
}

/* ---------- energy history ---------- */
const PCOL = { soc: '#3aa4ec', load: '#e8a13a', pv: '#7ec86a', dis: '#cdb0f0' };
const fmtT = m => { const x = Math.max(0, Math.min(1440, Math.round(m))); return String(Math.floor(x / 60)).padStart(2, '0') + ':' + String(x % 60).padStart(2, '0'); };
function histClamp(a, b) { let sp = Math.max(30, Math.min(1440, b - a)); a = Math.max(0, Math.min(1440 - sp, a)); return [Math.round(a), Math.round(a + sp)]; }
function histSetZoom(a, b) { HZOOM = histClamp(a, b); renderCurve(); }
function histZoomBy(fac, center) {
  const [a, b] = HZOOM, sp = b - a, c = center != null ? center : (a + b) / 2;
  const ns = Math.max(30, Math.min(1440, sp * fac)), r = (c - a) / sp;
  histSetZoom(c - ns * r, c + ns * (1 - r));
}
function histPanBy(frac) { const [a, b] = HZOOM, d = (b - a) * frac; histSetZoom(a + d, b + d); }
function histResetZoom() { HZOOM = [0, 1440]; renderCurve(); }
function pickSpan(v) { HSPAN = parseInt(v, 10) || 14; loadHist(); }
function niceMax(v) {
  if (!v || v <= 0) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v))), m = v / p;
  return (m <= 1 ? 1 : m <= 2 ? 2 : m <= 4 ? 4 : m <= 5 ? 5 : m <= 8 ? 8 : 10) * p;
}
function renderHistory() {
  if (!HIST) return;
  const days = (HIST.stats || []).map(x => x.d);
  if (HISTDAY == null && days.length) HISTDAY = days[days.length - 1];
  document.getElementById('histdays').innerHTML = days.length
    ? days.map(d => `<span class="dchip${d === HISTDAY ? ' on' : ''}" onclick="pickDay('${d}')">${d.slice(5)}</span>`).join('')
    : '<span class="hint">no history yet &mdash; it starts collecting as samples arrive</span>';
  document.getElementById('kwhbars').innerHTML = barsSvg(HIST.stats || []);
}
function renderCurve() {
  document.getElementById('daycurves').innerHTML = curveSvg(HCURVE && HCURVE.rows, HCURVE && HCURVE.stats);
  wireCurve();
}
function curveSvg(rows, st) {
  if (!rows || rows.length < 2) return '<div class="hint" style="margin:8px 0">not enough samples for this day</div>';
  const W = 720, H = 196, L = 34, R = 686, T = 12, B = 160;
  const [t0, t1] = histClamp(HZOOM[0], HZOOM[1]), span = t1 - t0, zoomed = span < 1440;
  const X = t => L + ((t - t0) / span) * (R - L), Ys = s => B - (s / 100) * (B - T);
  let vis = rows, inWin = rows;
  if (zoomed) {
    let lo = rows.length, hi = -1;
    for (let i = 0; i < rows.length; i++) { if (rows[i][0] >= t0 && rows[i][0] <= t1) { if (i < lo) lo = i; hi = i; } }
    inWin = lo <= hi ? rows.slice(lo, hi + 1) : [];
    vis = lo <= hi ? rows.slice(Math.max(0, lo - 1), Math.min(rows.length, hi + 2)) : [];
  }
  const srcW = inWin.length ? inWin : rows;
  const maxW = niceMax(Math.max(...srcW.map(r => Math.max(r[2] || 0, r[3] || 0))));
  const Yw = w => B - (w / maxW) * (B - T);
  const pl = (ci, fy) => vis.filter(r => r[ci] != null).map(r => X(r[0]).toFixed(1) + ',' + fy(r[ci]).toFixed(1)).join(' ');
  let g = '';
  for (const yy of [T, B]) g += `<line x1="${L}" y1="${yy}" x2="${R}" y2="${yy}" stroke="var(--line)"/>`;
  if (!zoomed) {
    for (let h = 0; h <= 24; h += 3) {
      const x = X(h * 60).toFixed(1);
      g += `<line x1="${x}" y1="${T}" x2="${x}" y2="${B}" stroke="var(--mut)"/>` +
        `<text class="axis" x="${x}" y="${H - 16}" text-anchor="middle">${h}h</text>`;
    }
  } else {
    const step = span > 480 ? 120 : span > 240 ? 60 : span > 120 ? 30 : span > 60 ? 15 : 5;
    const first = Math.ceil(t0 / step) * step;
    for (let m = first; m <= t1; m += step) {
      const x = X(m).toFixed(1);
      g += `<line x1="${x}" y1="${T}" x2="${x}" y2="${B}" stroke="var(--mut)"/>` +
        `<text class="axis" x="${x}" y="${H - 16}" text-anchor="middle">${fmtT(m)}</text>`;
    }
  }
  for (const p of [25, 50, 75]) g += `<line x1="${L}" y1="${Ys(p)}" x2="${R}" y2="${Ys(p)}" stroke="var(--mut)"/>`;
  for (const p of [0, 50, 100]) g += `<text class="axis" x="${L - 4}" y="${(Ys(p) + 3).toFixed(1)}" text-anchor="end">${p}</text>`;
  for (const p of [0, maxW / 2, maxW]) g += `<text class="axis" x="${R + 4}" y="${(Yw(p) + 3).toFixed(1)}">${Math.round(p)}</text>`;
  const rngLbl = zoomed ? (fmtT(t0) + '–' + fmtT(t1)) : 'Full day (00:00–24:00)';
  const hntLbl = zoomed ? 'drag to pan · shift+drag to zoom · scroll · dbl-click reset' : 'scroll or drag to zoom · hover for values';
  return `<div class="chartbox"><div class="chartbar">
  <span class="zread" id="cv_readout">${rngLbl}</span>
  <span class="hint">${hntLbl}</span><span class="sp" style="flex:1"></span>
  <button class="ghost sm" title="Pan earlier" ${t0 <= 0 ? 'disabled' : ''} onclick="histPanBy(-0.25)">&larr;</button>
  <button class="ghost sm" title="Pan later" ${t1 >= 1440 ? 'disabled' : ''} onclick="histPanBy(0.25)">&rarr;</button>
  <button class="ghost sm" title="Zoom in" ${span <= 30 ? 'disabled' : ''} onclick="histZoomBy(0.5)">+</button>
  <button class="ghost sm" title="Zoom out" ${!zoomed ? 'disabled' : ''} onclick="histZoomBy(2)">&minus;</button>
  ${zoomed ? '<button class="sm" onclick="histResetZoom()">Reset</button>' : ''}
 </div><svg id="cv_svg" class="zsvg${zoomed ? ' zoomed' : ''}${HDRAG && HDRAG.mode === 'pan' ? ' dragging' : ''}" viewBox="0 0 ${W} ${H}" data-t0="${t0}" data-t1="${t1}" data-mw="${maxW}">
  <defs><clipPath id="cvclip"><rect x="${L}" y="${T}" width="${R - L}" height="${B - T}"/></clipPath></defs>
  ${g}<g clip-path="url(#cvclip)">
  <polyline class="cv" points="${pl(3, Yw)}" stroke="${PCOL.pv}"/>
  <polyline class="cv" points="${pl(2, Yw)}" stroke="${PCOL.load}"/>
  <polyline class="cv" points="${pl(1, Ys)}" stroke="${PCOL.soc}"/></g>
  <rect id="cv_sel" x="0" y="${T}" width="0" height="${B - T}" fill="rgba(58,164,236,.18)" stroke="rgba(58,164,236,.7)" stroke-width="1" style="display:none"/>
  <line id="cv_xh" x1="0" y1="${T}" x2="0" y2="${B}" stroke="rgba(255,255,255,.35)" stroke-dasharray="3,3" style="display:none"/>
  <circle id="cv_ds" r="3" fill="${PCOL.soc}" style="display:none"/>
  <circle id="cv_dp" r="3" fill="${PCOL.pv}" style="display:none"/>
  <circle id="cv_dl" r="3" fill="${PCOL.load}" style="display:none"/>
 </svg><div class="lgd"><span><i style="background:${PCOL.soc}"></i>SoC %</span>
  <span><i style="background:${PCOL.pv}"></i>PV W</span>
  <span><i style="background:${PCOL.load}"></i>Load W</span><span class="sp" style="flex:1"></span>
  <span class="hint">PV ${f(st && st.pv_kwh)} kWh &middot; load ${f(st && st.load_kwh)} kWh &middot; charge ${f(st && st.chg_kwh)} kWh &middot; discharge &asymp;${f(st && st.dis_kwh_est)} kWh (est.)</span></div></div>`;
}
function _cvToVx(svg, cx) { const rc = svg.getBoundingClientRect(); return rc.width ? ((cx - rc.left) / rc.width) * 720 : 34; }
function _cvWinBind() {
  if (_HWIN || typeof window === 'undefined' || !window.addEventListener) return;
  _HWIN = true;
  const L = 34, R = 686;
  window.addEventListener('mousemove', e => {
    if (!HDRAG) return;
    const svg = document.getElementById('cv_svg');
    if (!svg) return;
    const vx = _cvToVx(svg, e.clientX);
    if (HDRAG.mode === 'sel') {
      const sel = document.getElementById('cv_sel'), ro = document.getElementById('cv_readout');
      const x1 = Math.max(L, Math.min(R, HDRAG.vx0)), x2 = Math.max(L, Math.min(R, vx));
      const tOf = x => HDRAG.a0 + ((x - L) / (R - L)) * (HDRAG.b0 - HDRAG.a0);
      if (sel) { sel.setAttribute('x', Math.min(x1, x2).toFixed(1)); sel.setAttribute('width', Math.abs(x2 - x1).toFixed(1)); sel.style.display = ''; }
      if (ro) ro.textContent = `Zoom ${fmtT(tOf(Math.min(x1, x2)))}–${fmtT(tOf(Math.max(x1, x2)))}`;
    } else if (HDRAG.mode === 'pan') {
      const dt = -((vx - HDRAG.vx0) / (R - L)) * (HDRAG.b0 - HDRAG.a0);
      const [na, nb] = histClamp(HDRAG.a0 + dt, HDRAG.b0 + dt);
      if (na !== HZOOM[0] || nb !== HZOOM[1]) { HZOOM = [na, nb]; renderCurve(); }
    }
  });
  window.addEventListener('mouseup', e => {
    if (!HDRAG) return;
    const d = HDRAG; HDRAG = null;
    const svg = document.getElementById('cv_svg');
    if (svg) svg.classList.remove('dragging');
    if (d.mode === 'sel') {
      const sel = document.getElementById('cv_sel');
      if (sel) sel.style.display = 'none';
      if (svg) {
        const vx = Math.max(L, Math.min(R, _cvToVx(svg, e.clientX)));
        if (Math.abs(vx - d.vx0) >= 10) {
          const tOf = x => d.a0 + ((x - L) / (R - L)) * (d.b0 - d.a0);
          histSetZoom(tOf(Math.min(d.vx0, vx)), tOf(Math.max(d.vx0, vx)));
        }
      }
    }
  });
}
function wireCurve() {
  const svg = document.getElementById('cv_svg');
  if (!svg || !svg.addEventListener || !HCURVE || !HCURVE.rows || HCURVE.rows.length < 2) return;
  _cvWinBind();
  const L = 34, R = 686, T = 12, B = 160;
  const t0 = parseFloat(svg.getAttribute('data-t0')) || 0, t1 = parseFloat(svg.getAttribute('data-t1')) || 1440;
  const maxW = parseFloat(svg.getAttribute('data-mw')) || 1, span = t1 - t0, zoomed = span < 1440;
  const rngLbl = zoomed ? (fmtT(t0) + '–' + fmtT(t1)) : 'Full day (00:00–24:00)';
  const toT = vx => t0 + ((Math.max(L, Math.min(R, vx)) - L) / (R - L)) * span;
  const toX = t => L + ((t - t0) / span) * (R - L);
  const ro = document.getElementById('cv_readout'), xh = document.getElementById('cv_xh');
  const ds = document.getElementById('cv_ds'), dp = document.getElementById('cv_dp'), dl = document.getElementById('cv_dl');
  const hideHover = () => { [xh, ds, dp, dl].forEach(el => { if (el) el.style.display = 'none'; }); if (ro && !HDRAG) ro.textContent = rngLbl; };
  const showHover = vx => {
    if (vx < L || vx > R) { hideHover(); return; }
    const tm = toT(vx), rows = HCURVE.rows;
    let best = rows[0], bd = Math.abs(rows[0][0] - tm);
    for (let i = 1; i < rows.length; i++) { const d = Math.abs(rows[i][0] - tm); if (d < bd) { bd = d; best = rows[i]; } }
    const bx = toX(best[0]);
    if (bx < L || bx > R) { hideHover(); return; }
    if (xh) { xh.setAttribute('x1', bx.toFixed(1)); xh.setAttribute('x2', bx.toFixed(1)); xh.style.display = ''; }
    const setDot = (el, val, fy) => {
      if (!el) return; if (val == null) { el.style.display = 'none'; return; }
      el.setAttribute('cx', bx.toFixed(1)); el.setAttribute('cy', fy(val).toFixed(1)); el.style.display = '';
    };
    setDot(ds, best[1], s => B - (s / 100) * (B - T));
    setDot(dp, best[3], w => B - (w / maxW) * (B - T));
    setDot(dl, best[2], w => B - (w / maxW) * (B - T));
    if (ro) ro.textContent = `${fmtT(best[0])} · SoC ${f(best[1])}% · PV ${f(best[3])} W · Load ${f(best[2])} W`;
  };
  svg.addEventListener('wheel', e => { e.preventDefault(); histZoomBy(e.deltaY < 0 ? 0.72 : 1.38, toT(_cvToVx(svg, e.clientX))); }, { passive: false });
  svg.addEventListener('dblclick', () => histResetZoom());
  svg.addEventListener('mousedown', e => {
    if (e.button !== 0) return;
    const vx = _cvToVx(svg, e.clientX);
    if (vx < L || vx > R) return;
    const mode = (zoomed && !e.shiftKey) ? 'pan' : 'sel';
    HDRAG = { mode, vx0: vx, a0: t0, b0: t1 };
    if (mode === 'pan') svg.classList.add('dragging');
    hideHover();
  });
  svg.addEventListener('mousemove', e => { if (!HDRAG) showHover(_cvToVx(svg, e.clientX)); });
  svg.addEventListener('mouseleave', () => { if (!HDRAG) hideHover(); });
  let touch = null;
  svg.addEventListener('touchstart', e => {
    if (e.touches.length === 2) {
      const dx = Math.abs(e.touches[0].clientX - e.touches[1].clientX);
      const mid = (e.touches[0].clientX + e.touches[1].clientX) / 2;
      touch = { mode: 'pinch', d0: Math.max(10, dx), c: toT(_cvToVx(svg, mid)), a0: t0, b0: t1 };
    } else if (e.touches.length === 1 && zoomed) {
      touch = { mode: 'pan', vx0: _cvToVx(svg, e.touches[0].clientX), a0: t0, b0: t1 };
    }
  }, { passive: true });
  svg.addEventListener('touchmove', e => {
    if (!touch) return;
    if (touch.mode === 'pinch' && e.touches.length === 2) {
      e.preventDefault();
      const dx = Math.max(10, Math.abs(e.touches[0].clientX - e.touches[1].clientX));
      const fac = touch.d0 / dx, sp = touch.b0 - touch.a0, r = (touch.c - touch.a0) / sp;
      const ns = Math.max(30, Math.min(1440, sp * fac));
      HZOOM = histClamp(touch.c - ns * r, touch.c + ns * (1 - r));
      if (ro) ro.textContent = fmtT(HZOOM[0]) + '–' + fmtT(HZOOM[1]);
    } else if (touch.mode === 'pan' && e.touches.length === 1) {
      e.preventDefault();
      const vx = _cvToVx(svg, e.touches[0].clientX);
      const dt = -((vx - touch.vx0) / (R - L)) * (touch.b0 - touch.a0);
      HZOOM = histClamp(touch.a0 + dt, touch.b0 + dt);
      if (ro) ro.textContent = fmtT(HZOOM[0]) + '–' + fmtT(HZOOM[1]);
    }
  }, { passive: false });
  svg.addEventListener('touchend', () => { if (touch) { touch = null; renderCurve(); } });
}
function barsSvg(stats) {
  if (!stats || !stats.length) return '';
  const W = 720, H = 150, L = 30, R = 700, T = 10, B = 118, n = stats.length, bw = (R - L) / n;
  const maxK = niceMax(Math.max(...stats.map(s => Math.max(s.pv_kwh || 0, s.load_kwh || 0, s.dis_kwh_est || 0))));
  const Y = v => B - (v / maxK) * (B - T);
  let g = '';
  for (const p of [0, maxK / 2, maxK])
    g += `<line x1="${L}" y1="${Y(p).toFixed(1)}" x2="${R}" y2="${Y(p).toFixed(1)}" stroke="var(--mut)"/>` +
      `<text class="axis" x="${L - 4}" y="${(Y(p) + 3).toFixed(1)}" text-anchor="end">${+p.toFixed(1)}</text>`;
  const bars = [['pv_kwh', PCOL.pv, 'PV'], ['load_kwh', PCOL.load, 'load'], ['dis_kwh_est', PCOL.dis, 'discharge (est)']];
  stats.forEach((s, i) => {
    const x0 = L + i * bw;
    bars.forEach((b, j) => {
      const v = s[b[0]] || 0; if (v <= 0) return;
      const w = bw * 0.22, x = (x0 + bw * 0.12 + j * w * 1.3).toFixed(1), hh = (B - Y(v)).toFixed(1);
      g += `<rect x="${x}" y="${Y(v).toFixed(1)}" width="${w.toFixed(1)}" height="${hh}" fill="${b[1]}" rx="1.5" style="cursor:pointer" onclick="pickDay('${s.d}')"><title>${s.d} ${b[2]}: ${v} kWh</title></rect>`;
    });
    g += `<text class="axis" x="${(x0 + bw / 2).toFixed(1)}" y="${H - 26}" text-anchor="middle">${s.d.slice(8)}</text>`;
  });
  return `<div class="chartbox"><svg viewBox="0 0 ${W} ${H}">${g}</svg>
 <div class="lgd"><span><i style="background:${PCOL.pv}"></i>PV kWh</span>
  <span><i style="background:${PCOL.load}"></i>load kWh</span>
  <span><i style="background:${PCOL.dis}"></i>discharge kWh (est.)</span>
  <span class="hint">last ${stats.length} day${stats.length === 1 ? '' : 's'}</span></div></div>`;
}
async function loadHist() {
  try {
    const sel = document.getElementById('histinv');
    const inv = (sel && sel.value) || invIds(STATE)[0];
    if (!inv) return;
    const sp = document.getElementById('histspan');
    const days = (sp && parseInt(sp.value, 10)) || HSPAN || 14;
    const s = await (await apiFetch('/history?inv=' + encodeURIComponent(inv) + '&days=' + days)).json();
    s.stats = s.stats || []; HIST = s;
    if (HISTDAY == null || !s.stats.some(x => x.d === HISTDAY))
      HISTDAY = s.stats.length ? s.stats[s.stats.length - 1].d : null;
    renderHistory();
    if (HISTDAY) loadCurve(inv, HISTDAY); else renderCurve();
  } catch (e) {}
}
async function loadCurve(inv, day) {
  try {
    const j = await (await apiFetch('/history?inv=' + encodeURIComponent(inv) + '&day=' + encodeURIComponent(day))).json();
    if (j.day === day) { HCURVE = j; renderCurve(); }
  } catch (e) {}
}
function pickDay(d) { HISTDAY = d; HZOOM = [0, 1440]; renderHistory(); loadCurve(document.getElementById('histinv').value, d); }
function pickInv() { HISTDAY = null; HIST = null; HZOOM = [0, 1440]; loadHist(); }

/* ---------- driver-driven parameters ---------- */
function paramDefsFor(v) { return (v && Array.isArray(v.param_defs)) ? v.param_defs : []; }
function findParamDef(v, key) { return paramDefsFor(v).find(d => d.key === key) || null; }
function toggleAllParams() {
  SHOW_ALL_PARAMS = !SHOW_ALL_PARAMS;
  if (STATE) renderParams(STATE);
}
function curVal(v, k) {
  if (v && v.params && v.params[k] !== undefined && v.params[k] !== null) return v.params[k];
  return ({
    work_mode: v.mode ? MODE(v.mode) : null,
    charge_gear: v.gear == null ? null : 'C' + v.gear,
    charge_cut: v.charge_cut,
    discharge_cut: v.discharge_cut,
    back_gate: v.back_gate,
    away_gate: v.away_gate
  })[k] ?? null;
}
function fmtParamVal(d, cur) {
  if (cur == null) return '—';
  const s = (d.step && d.step < 1 && typeof cur === 'number') ? cur.toFixed(1) : String(cur);
  return esc(s) + (d.unit ? ' ' + esc(d.unit) : '');
}
function renderParams(s) {
  const ids = invIds(s);
  let maxExtra = 0;
  for (const inv of ids) {
    const extra = paramDefsFor(s.inverters[inv]).filter(d => !d.primary).length;
    if (extra > maxExtra) maxExtra = extra;
  }
  const btn = document.getElementById('params_more_btn');
  if (btn) {
    if (maxExtra > 0) {
      btn.classList.remove('hide');
      btn.textContent = SHOW_ALL_PARAMS ? 'Hide extra parameters' : ('Show all parameters (' + maxExtra + ' more)');
    } else {
      btn.classList.add('hide');
    }
  }
  document.getElementById('params').innerHTML = ids.map(inv => {
    const v = s.inverters[inv];
    const defs = paramDefsFor(v).filter(d => SHOW_ALL_PARAMS || d.primary);
    let lastGrp = null;
    const rows = defs.map(d => {
      const cur = curVal(v, d.key);
      let hdr = '';
      if (!d.primary && d.group && d.group !== lastGrp) {
        lastGrp = d.group;
        hdr = `<tr class="pgrp"><td colspan="4">${esc(d.group)}</td></tr>`;
      }
      const act = cur == null ? '<span class="hint">no data</span>'
        : (d.readonly ? '<span class="hint">read-only</span>'
        : `<button class="sm" onclick="openParam('${esc(inv)}','${esc(d.key)}')">Set</button>`);
      return hdr + `<tr><td>${esc(d.label)}</td>` +
        `<td class="num">${fmtParamVal(d, cur)}</td>` +
        `<td class="hide-s dimtx">${esc(d.reg || '—')}</td>` +
        `<td>${act}</td></tr>`;
    }).join('') || '<tr><td colspan="4" class="hint">no parameters declared by driver</td></tr>';
    const age = v.set_age_s == null ? '—' : (Math.round(v.set_age_s) + ' s ago');
    const brand = v.brand ? `<span class="brandtag">${esc(v.brand)}</span>` : '';
    return `<div class="phead">${esc(inv)}${brand} <span class="hint">settings read ${esc(age)}</span></div>` +
      `<table><thead><tr><th>Parameter</th><th class="num">Current</th><th class="hide-s">Register / Source</th><th style="width:70px"></th></tr></thead><tbody>${rows}</tbody></table>`;
  }).join('');
}
function openParam(inv, k) {
  const s = STATE && STATE.inverters[inv], d = findParamDef(s, k);
  if (!s || !d || d.readonly) return;
  const cur = curVal(s, k);
  const stepAttr = d.step ? ` step="${d.step}"` : '';
  const isEnum = d.kind === 'enum' || (Array.isArray(d.options) && d.options.length > 0);
  const inp = isEnum
    ? `<select id="pinp">` + (d.options || []).map(o => `<option ${String(cur) === o ? 'selected' : ''}>${esc(o)}</option>`).join('') + `</select>`
    : `<input id="pinp" type="number" min="${d.min != null ? d.min : ''}" max="${d.max != null ? d.max : ''}"${stepAttr} value="${cur == null ? '' : cur}">` + (d.unit ? ` <span class="suf">${esc(d.unit)}</span>` : '');
  const isByte = (d.reg || '').includes('byte');
  const note = d.help || (isByte
    ? 'The controller re-reads the register first and merges only the byte it owns, then writes and verifies by re-read.'
    : 'The controller writes the new value through the inverter driver and verifies by re-read.');
  document.getElementById('mbox').innerHTML = `<h3>Set ${esc(d.label)} &mdash; ${esc(inv)}</h3>
  ${d.reg ? `<div class="frow"><span class="dimtx">register</span> <span class="dimtx">${esc(d.reg)}</span></div>` : ''}
  <div class="frow"><span class="dimtx">current</span> <b>${fmtParamVal(d, cur)}</b></div>
  <div class="frow"><span class="dimtx">new value</span> ${inp}</div>
  <div class="hint" style="margin:9px 0">${esc(note)}</div>
  <div class="frow"><button class="pri" onclick="sendParam('${esc(inv)}','${esc(k)}')">Confirm write</button>
  <button onclick="closeModal()">Cancel</button></div>`;
  document.getElementById('modal').classList.add('open');
}
function closeModal() { document.getElementById('modal').classList.remove('open'); }
function sendParam(inv, k) {
  const s = STATE && STATE.inverters[inv], d = findParamDef(s, k), el = document.getElementById('pinp');
  if (!d || d.readonly || !el) return;
  const isEnum = d.kind === 'enum' || (Array.isArray(d.options) && d.options.length > 0);
  const val = isEnum ? el.value : parseFloat(el.value);
  const cur = curVal(s || {}, k);
  const u = d.unit ? (' ' + d.unit) : '';
  if (!isEnum && (isNaN(val) || (d.min != null && val < d.min) || (d.max != null && val > d.max))) {
    toast('Value out of range (' + d.min + '–' + d.max + u + ')', true); return;
  }
  if (!confirm('Write ' + d.label + ' on ' + inv + '?\n\n' + (cur == null ? '?' : cur) + u + '  ->  ' + el.value + u +
    (d.reg ? '\nRegister ' + d.reg + '.' : '') + '\nVerified by re-read; the inverter applies it immediately.')) return;
  closeModal();
  toast(d.label + ' write sent — verifying by re-read…');
  apiFetch('/params', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ inv, param: k, value: val, go: true })
  })
    .then(r => r.json()).then(j => {
      if (j.verified) toast(d.label + ' written — verified by re-read');
      else if (j.unchanged) toast(d.label + ' already at requested value');
      else toast(j.error || 'write not verified', true);
      tick();
    })
    .catch(() => toast('Cannot reach controller', true));
}

/* ---------- manual refresh ---------- */
async function doRefresh() {
  if (REFRESHING) return;
  REFRESHING = true;
  const b = document.getElementById('refreshbtn');
  b.disabled = true; b.textContent = 'Refreshing…';
  try {
    const j = await (await apiFetch('/refresh', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' })).json();
    if (j.ok && j.state) {
      STATE = j.state;
      renderHeader(j.state); renderFlow(j.state); renderInverters(j.state);
      renderParams(j.state); renderRuleStatus(j.state); renderFeed(j.state.recent || []);
      toast('Refreshed — data pulled from the inverters just now');
    } else toast(j.error || 'Refresh failed', true);
  } catch (e) { toast('Cannot reach controller', true); }
  b.disabled = false; b.textContent = 'Refresh now'; REFRESHING = false;
}

/* ---------- main loop ---------- */
async function tick() {
  TICKN++;
  try {
    const s = await (await apiFetch('/state')).json();
    STATE = s;
    renderHeader(s); renderFlow(s); renderInverters(s); renderParams(s); renderRuleStatus(s); renderFeed(s.recent || []);
  } catch (e) { document.getElementById('clock').textContent = 'cannot reach controller'; }
  if (TICKN % 6 === 1 && RULE_EDIT == null) loadRules();
  if (TICKN % 12 === 3) loadAlerts();
  if (TICKN % 12 === 1) loadHist();
}
async function setReal() {
  const on = document.getElementById('realbtn').classList.contains('on');
  const ok = confirm(on
    ? 'Turn OFF real actions?\n\nThe controller returns to simulation: rules only raise events, nothing is written.'
    : 'Turn ON real actions?\n\nRules with a "Switch work mode" action will change the inverter work mode by themselves.\nSafety: fresh data, no grid event, cooldown between writes.');
  if (!ok) return;
  try {
    await apiFetch('/real', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ enabled: !on }) });
    toast(!on ? 'Real actions ON — rules can now write' : 'Simulation — no writes');
    tick();
  } catch (e) { toast('Cannot reach controller', true); }
}

/* ---------- samples browser ---------- */
var SMP = null, SMP_PAGE = 0, SMP_INV_KEY = null, SMP_SORT = 'time_asc', SMP_FULL = false;
const SMP_PAGESIZE = 500;
// Extended columns beyond the basic 8; indices into the flattened
// sample-result rows [ts, inv, soc, load, pv, chg, gen, mode, ac_v,
// ac_out_v, batt_v, pv_v, op_state, fault_w].
const SMP_XCOLS = [
  ['ac_v', 'AC-in V', true], ['ac_out_v', 'AC-out V', true], ['batt_v', 'Batt V', true],
  ['pv_v', 'PV V', true], ['op_state', 'Op', true], ['fault_w', 'Fault', false],
];
function smpFull(on) { SMP_FULL = on; renderSamples(); }

function smpPrime() {
  const ids = invIds(STATE) || [];
  const key = ids.join(',');
  const sel = document.getElementById('smp_inv');
  if (SMP_INV_KEY === key && sel.options.length) return;
  SMP_INV_KEY = key;
  const cur = sel.value;
  sel.innerHTML = '<option value="all">All</option>' +
    ids.map(id => `<option value="${esc(id)}">${esc(id)}</option>`).join('');
  sel.value = cur && (cur === 'all' || ids.includes(cur)) ? cur : 'all';
}
function smpRange() {
  const v = document.getElementById('smp_range').value;
  const cust = document.getElementById('smp_custom');
  if (v !== 'custom') { cust.classList.add('hide'); return; }
  cust.classList.remove('hide');
  const from = document.getElementById('smp_from'), to = document.getElementById('smp_to');
  const today = (STATE && STATE.now ? STATE.now : '').slice(0, 10);
  if (!from.value && today) {
    const d = new Date(today + 'T00:00:00');
    d.setDate(d.getDate() - 2);
    const pad = n => String(n).padStart(2, '0');
    from.value = d.getFullYear() + '-' + pad(d.getMonth() + 1) + '-' + pad(d.getDate());
    to.value = today;
  }
}
function smpQuery() {
  const q = [];
  const add = (k, v) => { if (v !== '' && v != null) q.push(k + '=' + encodeURIComponent(v)); };
  const inv = document.getElementById('smp_inv').value;
  if (inv && inv !== 'all') add('inv', inv);
  const range = document.getElementById('smp_range').value;
  if (range === 'custom') {
    add('from', document.getElementById('smp_from').value);
    add('to', document.getElementById('smp_to').value);
  } else add('days', range || '3');
  add('tstart', document.getElementById('smp_tstart').value);
  add('tend', document.getElementById('smp_tend').value);
  add('mode', document.getElementById('smp_mode').value);
  add('sort', SMP_SORT || 'time_asc');
  add('soc_min', document.getElementById('smp_socmin').value);
  add('soc_max', document.getElementById('smp_socmax').value);
  add('load_min', document.getElementById('smp_loadmin').value);
  add('load_max', document.getElementById('smp_loadmax').value);
  return q.length ? '?' + q.join('&') : '';
}
async function loadSamples() {
  try {
    const j = await (await apiFetch('/samples' + smpQuery())).json();
    if (j && j.error) { toast(String(j.error) + (j.inv ? ' (' + j.inv + ')' : ''), true); return; }
    SMP = j; SMP_PAGE = 0;
    renderSamples();
  } catch (e) { toast('Cannot load samples', true); }
}
function renderSamples() {
  const el = document.getElementById('smp_tbl'), meta = document.getElementById('smp_meta');
  if (!SMP) { el.innerHTML = ''; meta.textContent = ''; return; }
  const rows = SMP.rows || [];
  const pages = Math.max(1, Math.ceil(rows.length / SMP_PAGESIZE));
  if (SMP_PAGE >= pages) SMP_PAGE = pages - 1;
  if (SMP_PAGE < 0) SMP_PAGE = 0;
  const off = SMP_PAGE * SMP_PAGESIZE;
  const slice = rows.slice(off, off + SMP_PAGESIZE);
  const xcells = r => SMP_FULL
    ? SMP_XCOLS.map(([id, , num], xi) => {
        const v = r[8 + xi];
        const txt = id === 'fault_w' ? (Array.isArray(v) ? v.join(';') : '') : f(v);
        return `<td${num ? ' class="num"' : ''}>${esc(txt)}</td>`;
      }).join('')
    : '';
  const body = slice.map(r =>
    `<tr><td>${esc(r[0])}</td><td><b>${esc(r[1])}</b></td>` +
    `<td class="num">${f(r[2])}</td><td class="num">${f(r[3])}</td><td class="num">${f(r[4])}</td>` +
    `<td class="num">${f(r[5])}</td><td class="num">${f(r[6])}</td><td>${esc(r[7] || '')}</td>${xcells(r)}</tr>`
  ).join('');
  const sarr = id => SMP_SORT === id + '_asc' ? '&nbsp;<span class="sarr">&uarr;</span>'
    : SMP_SORT === id + '_desc' ? '&nbsp;<span class="sarr">&darr;</span>' : '';
  const th = (id, label, num) =>
    `<th${num ? ' class="num"' : ''} onclick="smpSort('${id}')">${label}${sarr(id)}</th>`;
  const xhead = SMP_FULL
    ? SMP_XCOLS.map(([id, label, num]) => th(id, label, num)).join('')
    : '';
  el.innerHTML =
    `<table id="smpt"><thead><tr>` +
    th('time', 'Time') + th('inv', 'Inverter') + th('soc', 'SoC %', true) + th('load', 'Load W', true) +
    th('pv', 'PV W', true) + th('chg', 'Charge W', true) + th('gen', 'Gen kWh (counter)', true) + th('mode', 'Mode') +
    xhead +
    `</tr></thead>` +
    `<tbody>${body}</tbody></table>` +
    (pages > 1
      ? `<div class="smpnav"><button class="sm" onclick="smpPage(-1)">&larr; Prev</button>` +
        `<span class="hint">page ${SMP_PAGE + 1} / ${pages} &middot; rows ${off + 1}&ndash;${off + slice.length}</span>` +
        `<button class="sm" onclick="smpPage(1)">Next &rarr;</button></div>`
      : '');
  meta.textContent = `${SMP.count} rows &middot; ${SMP.from} &rarr; ${SMP.to}` +
    (SMP.truncated ? ' &middot; showing first 20,000 &mdash; narrow the filters' : '');
}
function slice0Len(rows, off) { return Math.min(SMP_PAGESIZE, rows.length - off); }
function smpPage(d) { SMP_PAGE += d; renderSamples(); }
function smpSort(field) {
  SMP_SORT = SMP_SORT === field + '_asc' ? field + '_desc' : field + '_asc';
  SMP_PAGE = 0;
  loadSamples();
}
function smpCSVText() {
  if (!SMP) return '';
  const cell = v => { const s = v == null ? '' : String(v); return /[",\n]/.test(s) ? '"' + s.replace(/"/g, '""') + '"' : s; };
  const lines = ['time,inverter,soc_pct,load_w,pv_w,charge_w,gen_kwh,mode,ac_v,ac_out_v,batt_v,pv_v,op_state,fault_w'];
  (SMP.rows || []).forEach(r => lines.push([
    r[0], r[1], r[2], r[3], r[4], r[5], r[6], r[7] == null ? '' : r[7],
    r[8], r[9], r[10], r[11], r[12],
    Array.isArray(r[13]) ? r[13].join(';') : (r[13] == null ? '' : r[13]),
  ].map(cell).join(',')));
  return lines.join('\n');
}
function smpCSV() {
  if (!SMP || !(SMP.rows || []).length) { toast('No samples loaded'); return; }
  if (typeof Blob === 'undefined' || typeof URL === 'undefined' || !URL.createObjectURL) {
    toast('CSV export needs a browser'); return;
  }
  const a = document.createElement('a');
  a.href = URL.createObjectURL(new Blob([smpCSVText()], { type: 'text/csv' }));
  a.download = 'samples_' + SMP.from + '_' + SMP.to + '.csv';
  document.body.appendChild(a); a.click(); a.remove();
  toast('Exported ' + SMP.count + ' rows to ' + a.download);
}

if (typeof window !== 'undefined' && !window.__ENERGON_TEST__) {
  setInterval(tick, 5000);
  tick(); loadRules(); loadAuth(); loadCalib(); loadAlerts();
  if (typeof location !== 'undefined' && (location.hash === '#settings' || location.hash === '#samples'))
    showView(location.hash.slice(1));
  document.getElementById('hbt').onchange = () => renderFeed(lastLines);
  document.getElementById('modal').onclick = e => { if (e.target.id === 'modal') closeModal(); };
}
