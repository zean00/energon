#!/usr/bin/env node
'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');
const assert = require('assert');

const appSrc = fs.readFileSync(path.join(__dirname, 'app.js'), 'utf8');

function makeElement(id) {
  const classes = new Set();
  const listeners = {};
  const attrs = {};
  const el = {
    id,
    innerHTML: '',
    textContent: '',
    value: '',
    checked: false,
    disabled: false,
    options: [],
    style: {},
    className: '',
    classList: {
      add: c => classes.add(c),
      remove: c => classes.delete(c),
      toggle: (c, force) => {
        const on = force === undefined ? !classes.has(c) : !!force;
        if (on) classes.add(c); else classes.delete(c);
        return on;
      },
      contains: c => classes.has(c),
    },
    setAttribute: (k, v) => { attrs[k] = String(v); },
    getAttribute: k => attrs[k] ?? null,
    addEventListener: (ev, fn) => { (listeners[ev] = listeners[ev] || []).push(fn); },
    getBoundingClientRect: () => ({ left: 0, width: 720, top: 0, height: 196 }),
    scrollIntoView: () => {},
    _classes: classes,
    _listeners: listeners,
  };
  return el;
}

function createHarness() {
  const els = new Map();
  const getEl = id => {
    if (!els.has(id)) els.set(id, makeElement(id));
    return els.get(id);
  };
  const fetches = [];
  const confirms = [];
  const sandbox = {
    console,
    Math, JSON, Object, Array, String, Number, Date, parseInt, parseFloat, isNaN,
    encodeURIComponent,
    setTimeout: () => 1,
    clearTimeout: () => {},
    setInterval: () => 1,
    location: { origin: 'http://127.0.0.1:5027', pathname: '/', search: '', hash: '', href: '/' },
    history: { replaceState: () => {} },
    confirm: msg => { confirms.push(msg); return true; },
    fetch: async (url, opts) => {
      fetches.push({ url, opts: opts || {} });
      return { ok: true, status: 200, json: async () => ({ ok: true, verified: true, config: {}, calib: {}, auth: {} }) };
    },
    document: { getElementById: getEl },
    window: { __ENERGON_TEST__: true, addEventListener: () => {} },
  };
  vm.createContext(sandbox);
  const exportsObj = vm.runInContext(appSrc + '\n;({ MODE, MODE_PILL, invIds });', sandbox, { filename: 'web/app.js' });
  Object.assign(sandbox, exportsObj);
  return { ctx: sandbox, els, getEl, fetches, confirms };
}

let passed = 0;
const queue = [];
function test(name, fn) { queue.push({ name, fn }); }
async function runAll() {
  for (const t of queue) {
    await t.fn();
    passed++;
    console.log('  PASS:', t.name);
  }
  console.log(`All ${passed} energon frontend test groups passed.`);
}

const sampleState = {
  now: '2026-12-03T12:30:00',
  real: false,
  rainy: true,
  grid_label: 'PLN grid',
  grid_v_min: 180,
  inverter_ids: ['I1', 'GARAGE'],
  auth_default: true,
  calib: { state: { active: false }, status_line: 'off' },
  inverters: {
    I1: {
      id: 'I1', name: 'Main', brand: 'zamdon_eybond', mode: 'battery', gear: 0,
      soc: 82, load_w: 940, pv_w: 1450, ac_v: 229, grid_feed: false, batt_flow: 'charge',
      pv: 'charging', data_age_s: 12, set_age_s: 45,
      capabilities: { modes: ['mains', 'battery'], supports_mode_write: true, supports_charge_gear: true, supports_charge_cut: true },
      param_defs: [
        { key: 'work_mode', label: 'Work mode', primary: true, kind: 'enum', options: ['mains', 'eco', 'battery'], reg: '0x4000 low byte' },
        { key: 'charge_cut', label: 'Charge cut-off SoC', primary: true, kind: 'int', min: 0, max: 100, unit: '%', reg: '0x401E high byte' },
        { key: 'float_charge_v', label: 'Single battery float charge', group: 'Battery voltage', primary: false, kind: 'float', min: 11, max: 15, step: 0.1, unit: 'V', reg: '0x4009' },
      ],
      params: { work_mode: 'battery', charge_cut: 95, float_charge_v: 13.8 },
    },
    GARAGE: {
      id: 'GARAGE', name: 'Workshop', brand: 'mock', mode: '0101', gear: null,
      soc: 55, load_w: 320, pv_w: 0, ac_v: 230, grid_feed: true, batt_flow: 'idle',
      pv: 'idle', data_age_s: 8, set_age_s: 16,
      capabilities: { modes: ['mains', 'battery'], supports_mode_write: true, supports_charge_gear: false, supports_charge_cut: true },
      param_defs: [
        { key: 'work_mode', label: 'Work mode', primary: true, kind: 'enum', options: ['mains', 'battery'], reg: 'mock:mode' },
      ],
      params: { work_mode: 'mains' },
    },
  },
  rule_status: {
    I1: [{ id: 'grid_event', name: 'Grid outage', enabled: true, matched: false, done: false, conds: [{ ok: false, text: 'AC-in 229V >= 180V' }] }],
    GARAGE: [{ id: 'grid_event', name: 'Grid outage', enabled: true, matched: true, done: false, would: 'notify: Grid out', conds: [{ ok: true, text: 'AC-in 0V < 180V' }] }],
  },
  recent: [
    JSON.stringify({ ts: '2026-12-03T12:29:00', inv: 'I1', ev: 'exec', rule: 'night_low', wrote_mode: 'mains', result: { verified: true } }),
    JSON.stringify({ ts: '2026-12-03T12:28:00', inv: 'I1', ev: 'exec', rule: 'legacy', wrote_4000: '0103', result: { verified: true } }),
  ],
};

console.log('Running energon frontend tests...');

test('canonical and legacy mode mapping', () => {
  const { ctx } = createHarness();
  assert.strictEqual(ctx.MODE('mains'), 'mains');
  assert.strictEqual(ctx.MODE('0101'), 'mains');
  assert.strictEqual(ctx.MODE('0102'), 'eco');
  assert.strictEqual(ctx.MODE('0103'), 'battery');
  assert.deepEqual(ctx.MODE_PILL('battery'), ['Battery', 'p-batt']);
  assert.deepEqual(ctx.MODE_PILL('0101'), ['Mains', 'p-mains']);
});

test('multi-brand inverters table and capability-aware gear', () => {
  const { ctx, getEl } = createHarness();
  ctx.renderInverters(sampleState);
  const html = getEl('invb').innerHTML;
  assert(html.includes('I1') && html.includes('zamdon_eybond'));
  assert(html.includes('GARAGE') && html.includes('mock'));
  assert(html.includes('C0'));
  assert(html.includes('n/a'), 'expected n/a gear for supports_charge_gear=false');
  assert(html.includes('Battery') && html.includes('Mains'));
  assert(!html.includes('BATT FAULT'), 'healthy inverters must not show the fault badge');
  assert(!html.includes('batt_v'), 'no battery voltage when the driver does not report it');
});

test('battery fault badge and voltage render', () => {
  const { ctx, getEl } = createHarness();
  const s = JSON.parse(JSON.stringify(sampleState));
  s.inverters.I1.batt_fault = true;
  s.inverters.I1.batt_v = 12.4;
  s.inverters.I1.fault_w = [7];
  ctx.renderInverters(s);
  const html = getEl('invb').innerHTML;
  assert(html.includes('BATT FAULT'), 'expected the BATT FAULT badge');
  assert(html.includes('[7]'), 'fault regs surfaced in the tooltip');
  assert(html.includes('12.4V'), 'battery voltage shown next to SoC');
  // Flow diagram battery label switches to FAULT.
  const { ctx: ctx2, getEl: getEl2 } = createHarness();
  ctx2.renderFlow(s);
  assert(getEl2('flow').innerHTML.includes('BATT FAULT'), 'flow diagram must label the fault');
});

test('live op-state tag on mode mismatch', () => {
  const { ctx, getEl } = createHarness();
  const s = JSON.parse(JSON.stringify(sampleState));
  s.inverters.I1.mode = 'battery';
  s.inverters.I1.op_state = 1; // inverter actually passing through the grid
  ctx.renderInverters(s);
  const html = getEl('invb').innerHTML;
  assert(html.includes('on grid'), 'battery mode + op_state 1 must show the on-grid tag');

  // Agreement stays quiet, and mains mode running on battery is tagged too.
  const h2 = createHarness();
  s.inverters.I1.op_state = 2;
  h2.ctx.renderInverters(s);
  const html2 = h2.getEl('invb').innerHTML;
  assert(!html2.includes('on grid') && !html2.includes('on batt'),
    'battery mode + op_state 2 (agreeing) must show no tag');

  const h3 = createHarness();
  s.inverters.I1.mode = 'mains';
  h3.ctx.renderInverters(s);
  const html3 = h3.getEl('invb').innerHTML;
  assert(html3.includes('on batt'), 'mains mode + op_state 2 must show the on-batt tag');

  // Flow diagram already keys the grid path off the live grid_feed.
  const h4 = createHarness();
  s.inverters.I1.mode = 'battery';
  s.inverters.I1.grid_feed = true;
  h4.ctx.renderFlow(s);
  const flow = h4.getEl('flow').innerHTML;
  assert(flow.includes('feeding'), 'grid path must be labelled feeding when grid_feed=true and mode is battery');
});

test('energy flow uses dynamic inverters and grid_label', () => {
  const { ctx, getEl } = createHarness();
  ctx.renderFlow(sampleState);
  const html = getEl('flow').innerHTML;
  assert(html.includes('Energy flow I1'));
  assert(html.includes('Energy flow GARAGE'));
  assert(html.includes('PLN grid'));
  assert(html.includes('1450 W'));
});

test('driver-driven parameters collapse/expand and modal write', async () => {
  const { ctx, getEl, fetches } = createHarness();
  ctx.STATE = sampleState;
  ctx.renderParams(sampleState);
  assert(getEl('params_more_btn').textContent.includes('1 more'));
  assert(!getEl('params').innerHTML.includes('float charge'), 'extra param should be hidden by default');
  ctx.toggleAllParams();
  assert(getEl('params').innerHTML.includes('float charge'), 'extra param should appear after toggle');
  assert(getEl('params').innerHTML.includes('Battery voltage'), 'group header should render');

  ctx.openParam('I1', 'charge_cut');
  assert(getEl('modal').classList.contains('open'));
  assert(getEl('mbox').innerHTML.includes('Charge cut-off SoC'));
  getEl('pinp').value = '90';
  ctx.sendParam('I1', 'charge_cut');
  assert.strictEqual(fetches.length, 1);
  const sent = JSON.parse(fetches[0].opts.body);
  assert.deepStrictEqual(sent, { inv: 'I1', param: 'charge_cut', value: 90, go: true });
});

test('rules table per-rule alert pill and dynamic multi-inverter rule status', () => {
  const { ctx, getEl } = createHarness();
  ctx.STATE = sampleState;
  ctx.RULES = {
    settings: { sunrise: '05:25', sunset: '17:50', rainy_months: [11, 12], charge_cut: 95 },
    rules: [{ id: 'grid_event', name: 'Grid outage', enabled: true, alert: true, once: false, summary: 'grid out', raw: { when: [], actions: [] } }],
  };
  ctx.renderRules();
  assert(getEl('ruleList').innerHTML.includes('alpill on'));
  assert(getEl('ruleList').innerHTML.includes('toggle_alert'));

  ctx.renderRuleStatus(sampleState);
  const rsHtml = getEl('rs_grid_event').innerHTML;
  assert(rsHtml.includes('<b>I1</b> armed'));
  assert(rsHtml.includes('<b>GARAGE</b> FIRES NOW'));
});

test('event feed handles both wrote_mode and legacy wrote_4000', () => {
  const { ctx, getEl } = createHarness();
  ctx.renderFeed(sampleState.recent);
  const html = getEl('feed').innerHTML;
  assert(html.includes('mode &rarr; <b>mains</b>'));
  assert(html.includes('mode &rarr; <b>battery</b>'));
});

test('history zoom clamping and curve SVG rendering', () => {
  const { ctx, getEl } = createHarness();
  assert.deepEqual(ctx.histClamp(-50, 100), [0, 150]);
  assert.deepEqual(ctx.histClamp(600, 610), [600, 630]);
  ctx.HCURVE = {
    day: '2026-12-03',
    rows: [[360, 60, 500, 100], [720, 90, 800, 2200], [1080, 75, 900, 0]],
    stats: { pv_kwh: 8.4, load_kwh: 11.2, chg_kwh: 6.1, dis_kwh_est: 3.9 },
  };
  ctx.renderCurve();
  assert(getEl('daycurves').innerHTML.includes('Full day (00:00–24:00)'));
  ctx.histZoomBy(0.5, 720);
  assert(ctx.HZOOM[1] - ctx.HZOOM[0] === 720);
  ctx.histResetZoom();
  assert.deepEqual(ctx.HZOOM, [0, 1440]);
});

test('calibration dynamic inverter selection and go:true abort', async () => {
  const { ctx, getEl, fetches } = createHarness();
  ctx.CALIB = {
    available_inverters: ['I1', 'GARAGE'],
    status_line: 'active',
    config: { enabled: true, scope: 'selected', inverters: ['GARAGE'], dow: 6, time: '10:00', max_days: 3, restore_pct: 95 },
    state: { active: true, targets: { GARAGE: { reached: false, restored: false, prev_cut: 95, max_soc: 88 } } },
  };
  ctx.renderCalib();
  assert(getEl('calib_box').innerHTML.includes('cal_inv_GARAGE'));
  await ctx.calAbort();
  const body = JSON.parse(fetches[0].opts.body);
  assert.deepStrictEqual(body, { op: 'abort', go: true });
});

test('rule editor numeric inputs coerce strings (pct must be 0..200 regression)', async () => {
  const { ctx, getEl, fetches } = createHarness();
  ctx.RULES = { rules: [], settings: {} };
  ctx.RULE_EDIT = {
    id: 'high_load', old_id: 'high_load', name: 'High load -> mains', enabled: true, alert: false, once: false,
    when: [{ type: 'mode_is', value: 'battery' }, { type: 'load_above_pct', pct: 70, for_min: 5 }],
    actions: [{ type: 'set_mode', value: 'mains' }],
  };
  ctx.renderEditor();
  const html = getEl('editorBox').innerHTML;
  // The generated oninput handlers MUST pass the numeric-coercion flag for type:'num' inputs.
  assert(html.includes("cK(1,'pct',this.value,1)"), 'pct input handler missing coercion flag');
  assert(html.includes("cK(1,'for_min',this.value,1)"), 'for_min input handler missing coercion flag');

  // Simulate exactly what the browser does: handler stores this.value ('60') via cK with flag.
  ctx.cK(1, 'pct', '60', true);
  ctx.cK(1, 'for_min', '5', true);
  assert.strictEqual(ctx.RULE_EDIT.when[1].pct, 60);
  assert.strictEqual(ctx.RULE_EDIT.when[1].for_min, 5);

  // saveEdit must POST the rule with pct/for_min as JSON numbers.
  await ctx.saveEdit();
  const sent = JSON.parse(fetches[0].opts.body);
  assert.strictEqual(sent.op, 'save_rule');
  const cond = sent.rule.when.find(c => c.type === 'load_above_pct');
  assert.strictEqual(typeof cond.pct, 'number');
  assert.strictEqual(cond.pct, 60);
  assert.strictEqual(typeof cond.for_min, 'number');
});

test('rule editor per-inverter scope (apply to I1/I2, empty = all)', async () => {
  const { ctx, getEl, fetches } = createHarness();
  ctx.STATE = { inverter_ids: ['I1', 'I2'], inverters: { I1: {}, I2: {} } };
  ctx.RULES = {
    rules: [
      { id: 'scoped', name: 'Scoped rule', enabled: true, alert: false, once: false, summary: 's',
        raw: { id: 'scoped', inverters: ['I1'], when: [{ type: 'mode_is', value: 'battery' }], actions: [{ type: 'notify', message: 'm' }] } },
      { id: 'unscoped', name: 'Global rule', enabled: true, alert: false, once: false, summary: 's',
        raw: { id: 'unscoped', when: [{ type: 'mode_is', value: 'battery' }], actions: [{ type: 'notify', message: 'm' }] } },
    ],
    settings: {},
  };
  ctx.renderRules();
  const listHtml = getEl('ruleList').innerHTML;
  assert(listHtml.includes('&#x1F3F0; I1'), 'scoped rule must show scope pill');
  assert(!listHtml.includes('&#x1F3F0; </span>'), 'unscoped rule must not show an empty scope pill');

  // Editor shows Apply-to checkboxes reflecting the stored scope.
  ctx.RULE_EDIT = {
    id: 'scoped', old_id: 'scoped', name: 'Scoped rule', enabled: true, alert: false, once: false,
    inverters: ['I1'],
    when: [{ type: 'mode_is', value: 'battery' }], actions: [{ type: 'notify', message: 'm' }],
  };
  ctx.renderEditor();
  const editorHtml = getEl('editorBox').innerHTML;
  assert(editorHtml.includes("ruleScope('I1',this.checked)"), 'missing I1 scope checkbox');
  assert(editorHtml.includes('checked'), 'I1 checkbox should be pre-checked');
  assert(editorHtml.includes('none checked = all inverters'), 'missing empty-scope hint');

  // Checking I2 adds it; saveEdit succeeds and closes the editor (RULE_EDIT = null).
  ctx.ruleScope('I2', true);
  await ctx.saveEdit();
  const sent = JSON.parse(fetches[0].opts.body);
  assert.deepStrictEqual(sent.rule.inverters, ['I1', 'I2']);

  // Reopen the editor with both checked, then uncheck both -> field dropped (= all inverters).
  ctx.RULE_EDIT = {
    id: 'scoped', old_id: 'scoped', name: 'Scoped rule', enabled: true, alert: false, once: false,
    inverters: ['I1', 'I2'],
    when: [{ type: 'mode_is', value: 'battery' }], actions: [{ type: 'notify', message: 'm' }],
  };
  ctx.ruleScope('I2', false);
  ctx.ruleScope('I1', false);
  fetches.length = 0;
  await ctx.saveEdit();
  const sentAll = JSON.parse(fetches[0].opts.body);
  assert(!('inverters' in sentAll.rule), 'empty scope must omit inverters (= all inverters)');
});

test('samples browser: view switch, filters, render, pagination, CSV', async () => {
  const { ctx, getEl, fetches } = createHarness();
  ctx.STATE = sampleState;
  let payload = {
    invs: ['I1'], from: '2026-12-01', to: '2026-12-03', count: 3, truncated: true,
    rows: [
      ['2026-12-03 12:00', 'I1', 80, 940, 1450, 500, 12.3, 'battery'],
      ['2026-12-03 12:01', 'I1', 80, null, 1450, null, 12.32, 'battery'],
      ['2026-12-03 12:02', 'I1', 79, 300, 0, 0, 12.32, 'eco'],
    ],
  };
  ctx.fetch = async url => { fetches.push({ url, opts: {} }); return { ok: true, status: 200, json: async () => payload }; };

  // Tri-state view switch primes the inverter select and loads samples.
  ctx.showView('samples');
  assert.strictEqual(ctx.VIEW, 'samples');
  assert(getEl('view_samples') && !getEl('view_samples')._classes.has('hide'), 'samples view must be visible');
  assert(getEl('view_dash')._classes.has('hide') && getEl('view_set')._classes.has('hide'), 'other views hidden');
  assert(getEl('sampbtn')._classes.has('on'), 'samples nav button highlighted');
  const invHtml = getEl('smp_inv').innerHTML;
  assert(invHtml.includes('All') && invHtml.includes('I1') && invHtml.includes('GARAGE'), 'inverter select primed');
  await new Promise(r => setImmediate(r));
  assert.strictEqual(fetches.length, 1, 'showView(samples) must load samples once');
  assert(fetches[0].url.endsWith('/samples?days=3&sort=time_asc'), 'default query = last 3 days, time asc, all inverters, got ' + fetches[0].url);

  // Custom range + filters build the exact server query.
  getEl('smp_inv').value = 'I1';
  getEl('smp_range').value = 'custom';
  ctx.smpRange();
  assert.strictEqual(getEl('smp_from').value, '2026-12-01', 'custom range prefilled from STATE.now');
  assert.strictEqual(getEl('smp_to').value, '2026-12-03');
  assert(!getEl('smp_custom')._classes.has('hide'), 'custom date inputs revealed');
  getEl('smp_tstart').value = '06:00';
  getEl('smp_mode').value = 'battery';
  getEl('smp_socmin').value = '50';
  getEl('smp_loadmax').value = '2000';
  fetches.length = 0;
  ctx.smpSort('time'); // header click toggles time_asc -> time_desc
  await new Promise(r => setImmediate(r));
  assert.strictEqual(fetches.length, 1);
  assert.strictEqual(
    fetches[0].url,
    'http://127.0.0.1:5027/samples?inv=I1&from=2026-12-01&to=2026-12-03&tstart=06%3A00&mode=battery&sort=time_desc&soc_min=50&load_max=2000',
    'filters + sort serialize into query, got ' + fetches[0].url);
  fetches.length = 0;
  ctx.smpSort('time'); // clicking again restores ascending
  await new Promise(r => setImmediate(r));
  assert(fetches[0].url.includes('sort=time_asc'), 'second click restores time asc, got ' + fetches[0].url);

  // Other columns sort by field: Load header -> load_asc, click again -> load_desc.
  fetches.length = 0;
  ctx.smpSort('load');
  await new Promise(r => setImmediate(r));
  assert(fetches[0].url.includes('sort=load_asc'), 'Load header sorts by load asc, got ' + fetches[0].url);
  ctx.smpSort('load');
  await new Promise(r => setImmediate(r));
  assert(fetches[fetches.length - 1].url.includes('sort=load_desc'), 'second Load click sorts desc, got ' + fetches[fetches.length - 1].url);
  assert(getEl('smp_tbl').innerHTML.includes('sarr'), 'sort arrow indicator rendered');
  const tbl = getEl('smp_tbl').innerHTML;
  assert(tbl.includes('2026-12-03 12:00') && tbl.includes('<b>I1</b>'), 'rows rendered');
  assert(tbl.includes('1450') && tbl.includes('eco'), 'numeric + mode cells rendered');
  assert(getEl('smp_meta').textContent.includes('3 rows') && getEl('smp_meta').textContent.includes('20,000'), 'count + truncation notice');
  assert(!tbl.includes('smpnav'), 'no pager for small result');
  assert(getEl('smp_tbl').innerHTML.split('<tr><td>').length - 1 === 3);

  // Pagination: 1201 rows -> 3 pages of 500/500/201 with Prev/Next controls.
  payload = {
    invs: ['I1'], from: '2026-12-01', to: '2026-12-03', count: 1201, truncated: false,
    rows: Array.from({ length: 1201 }, (_, i) => ['2026-12-03 12:00', 'I1', 80, 100 + i, 0, 0, 0, 'battery']),
  };
  fetches.length = 0;
  await ctx.loadSamples();
  let html = getEl('smp_tbl').innerHTML;
  assert(html.includes('page 1 / 3'), 'pager rendered, got ' + html.slice(-200));
  assert(html.split('<tr><td>').length - 1 === 500, 'page size 500');
  ctx.smpPage(1);
  html = getEl('smp_tbl').innerHTML;
  assert(html.includes('page 2 / 3') && html.includes('<td class="num">600</td>'), 'second page advances');
  ctx.smpPage(1);
  html = getEl('smp_tbl').innerHTML;
  assert(html.split('<tr><td>').length - 1 === 201, 'last page holds remainder');
  ctx.smpPage(1); // clamped at last page
  assert(getEl('smp_tbl').innerHTML.includes('page 3 / 3'), 'next past end clamps');

  // All-fields toggle: extra telemetry headers/cells render only when on.
  ctx.SMP = { count: 1, from: '2026-12-03', to: '2026-12-03', rows: [
    ['2026-12-03 12:00', 'I1', 80, 940, 1450, 500, 12.3, 'battery', 230, 229.5, 52.8, 72, 2, [7, 3]],
  ] };
  ctx.smpFull(true);
  let ftbl = getEl('smp_tbl').innerHTML;
  assert(ftbl.includes('AC-in V') && ftbl.includes('AC-out V') && ftbl.includes('Batt V') && ftbl.includes('Fault'), 'full headers rendered');
  assert(ftbl.includes('<td>7;3</td>'), 'fault words rendered joined, got ' + ftbl);
  ctx.smpSort('batt_v');
  await new Promise(r => setImmediate(r));
  assert(fetches[fetches.length - 1].url.includes('sort=batt_v_asc'), 'extended column sorts, got ' + fetches[fetches.length - 1].url);
  ctx.smpFull(false);
  ftbl = getEl('smp_tbl').innerHTML;
  assert(!ftbl.includes('AC-in V'), 'basic view hides extended columns');
  assert(ftbl.includes('Gen kWh'), 'basic headers intact');

  // CSV export text: header + comma-escaped rows + nulls as empty fields.
  ctx.SMP = { rows: [['2026-12-03 12:00', 'I1', 80, null, 1450, 500, 12.3, 'bat, "x"', 230, 229.5, 52.8, 72, 2, [7, 3]]] };
  const csv = ctx.smpCSVText();
  assert(csv.startsWith('time,inverter,soc_pct,load_w,pv_w,charge_w,gen_kwh,mode,ac_v,ac_out_v,batt_v,pv_v,op_state,fault_w'));
  assert(csv.includes('2026-12-03 12:00,I1,80,,1450,500,12.3,"bat, ""x""",230,229.5,52.8,72,2,7;3'), 'CSV escaping + null->empty + extended fields, got: ' + csv);

  // Server-side validation error surfaces as a toast.
  ctx.fetch = async () => ({ ok: false, status: 400, json: async () => ({ error: 'bad inv', inv: 'XX' }) });
  await ctx.loadSamples();
  assert(getEl('toast').className.includes('err'), 'bad-inv error toasted');
});

runAll().catch(err => { console.error(err); process.exit(1); });
