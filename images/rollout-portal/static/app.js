'use strict';
(() => {
  const POLL_MS = 3000;
  const state = { data: null, app: null, stage: null, busy: false, promoteChoice: {}, toast: null };
  const $ = (id) => document.getElementById(id);

  // h('div', {class: 'x', title: '...'}, child, 'text', ...) — text is always
  // set as text, never parsed as HTML: every value here comes from the cluster.
  function h(tag, attrs, ...children) {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v === undefined || v === null || v === false) continue;
      if (k === 'class') el.className = v;
      else if (k === 'on') for (const [ev, fn] of Object.entries(v)) el.addEventListener(ev, fn);
      else if (k === 'style') Object.assign(el.style, v);
      else el.setAttribute(k, v === true ? '' : v);
    }
    for (const c of children.flat()) {
      if (c === undefined || c === null || c === false) continue;
      el.append(c instanceof Node ? c : document.createTextNode(String(c)));
    }
    return el;
  }

  const ago = (t) => {
    if (!t) return '';
    const s = Math.max(0, Math.round((Date.now() - new Date(t)) / 1000));
    if (s < 60) return s + 's ago';
    if (s < 3600) return Math.floor(s / 60) + 'm ago';
    if (s < 86400) return Math.floor(s / 3600) + 'h ago';
    return Math.floor(s / 86400) + 'd ago';
  };
  // Prometheus results arrive as "[0.996]"; show "0.996".
  const metricValue = (v) => {
    try {
      const parsed = JSON.parse(v);
      const nums = Array.isArray(parsed) ? parsed : [parsed];
      if (nums.every((n) => typeof n === 'number')) return nums.map((n) => Number(n.toPrecision(3))).join(', ');
    } catch (e) { /* not JSON: show as is */ }
    return v;
  };
  const clock = (t) => new Date(t).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23' });

  function stageStatus(st) {
    const ro = st.rollout;
    if (st.errors && st.errors.length && !ro) return ['bad', 'Error'];
    if (ro && ro.aborted) return ['bad', 'Aborted'];
    if (ro && ro.inProgress && ro.paused) return ['warn', 'Paused'];
    if (ro && ro.inProgress) return ['info', 'Canary ' + ro.canaryWeight + '%'];
    if (st.promoting) return ['info', 'Promoting'];
    if (ro && ro.phase === 'Degraded') return ['bad', 'Degraded'];
    if (st.health === 'Unhealthy') return ['bad', 'Unhealthy'];
    if (st.health === 'Healthy' || (ro && ro.phase === 'Healthy')) return ['ok', 'Healthy'];
    return ['none', st.health || (ro && ro.phase) || 'Unknown'];
  }

  function toast(kind, text) {
    state.toast = { kind, text, until: Date.now() + 8000 };
    renderToast();
  }
  function renderToast() {
    const t = state.toast;
    $('toast').replaceChildren(t && Date.now() < t.until ? h('div', { class: 'banner ' + t.kind }, t.text) : '');
  }

  async function post(path, body) {
    if (state.busy) return;
    state.busy = true;
    render();
    try {
      const res = await fetch(path, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'X-Rollout-Portal': '1' },
        body: JSON.stringify(body || {}),
      });
      const out = await res.json().catch(() => ({}));
      if (res.ok) toast('ok', out.message || 'Done.');
      else toast('bad', out.error || ('Request failed: ' + res.status));
    } catch (e) {
      toast('bad', 'Request failed: ' + e.message);
    } finally {
      state.busy = false;
      await refresh();
    }
  }

  const base = () => '/api/apps/' + encodeURIComponent(state.app) + '/stages/' + encodeURIComponent(state.stage);
  const act = (action, confirmText) => () => {
    if (confirmText && !window.confirm(confirmText)) return;
    post(base() + '/rollout/' + action);
  };
  const promote = (freight, label) => {
    if (!window.confirm(label + '\n\nKargo will commit the change to Git and Argo Rollouts will run the canary.')) return;
    post(base() + '/promote', { freight: freight.name });
  };

  function currentApp() {
    return state.data && state.data.apps.find((a) => a.name === state.app);
  }

  function renderPipeline(app) {
    const nodes = [];
    const newest = app.freight[0];
    nodes.push(h('div', { class: 'node' },
      h('div', { class: 'name' }, h('span', {}, 'Warehouse')),
      h('div', { class: 'ver' }, newest ? newest.version : '—'),
      h('div', { class: 'muted', style: { fontSize: '.8rem' } }, newest ? 'newest · ' + ago(newest.discoveredAt) : 'no Freight yet')));
    for (const st of app.stages) {
      const [cls, label] = stageStatus(st);
      const ro = st.rollout;
      const ver = ro && ro.inProgress && ro.canaryVersion && !ro.aborted
        ? (ro.stableVersion || '?') + ' → ' + ro.canaryVersion
        : (st.current ? st.current.version : (ro && ro.stableVersion) || '—');
      nodes.push(h('span', { class: 'arrow', 'aria-hidden': 'true' }, '→'));
      nodes.push(h('button', {
        class: 'node' + (st.name === state.stage ? ' sel' : ''),
        'aria-pressed': String(st.name === state.stage),
        on: { click: () => { state.stage = st.name; render(); } },
      },
      h('div', { class: 'name' }, h('span', {}, st.name), h('span', { class: 'pill ' + cls }, label)),
      h('div', { class: 'ver' }, ver),
      h('div', { class: 'muted', style: { fontSize: '.8rem' } },
        st.autoPromotion ? (st.autoPromotionHeld ? 'auto-promotion held' : 'auto-promotes') : 'manual promotion')));
    }
    $('pipeline').replaceChildren(...nodes);
  }

  function renderSteps(ro) {
    const items = (ro.steps || []).map((s, i) => {
      let cls = 'step';
      const complete = !ro.inProgress && !ro.aborted;
      if (ro.aborted && i === ro.stepIndex) cls += ' bad';
      else if (complete || i < ro.stepIndex) cls += ' done';
      else if (i === ro.stepIndex) cls += ' cur';
      return h('div', { class: cls, title: s.kind }, s.label);
    });
    let sub = '';
    if (ro.inProgress && !ro.aborted) {
      if (ro.paused) sub = 'Paused by a person. Resume to continue.';
      else if (ro.pauseEndsAt) {
        const left = Math.max(0, Math.round((new Date(ro.pauseEndsAt) - Date.now()) / 1000));
        sub = 'Next step in ' + left + 's';
      } else if (ro.waitingOnStep) sub = 'Waiting for you: skip the step or promote fully to continue.';
      else sub = 'Step ' + Math.min(ro.stepIndex + 1, ro.steps.length) + ' of ' + ro.steps.length;
    } else if (!ro.inProgress) sub = 'No canary running. The last rollout finished.';
    return [h('div', { class: 'steps' }, items), h('p', { class: 'sub' }, sub)];
  }

  function renderTraffic(ro) {
    const cw = ro.canaryWeight || 0;
    const sw = 100 - cw;
    return [
      h('div', { class: 'split', role: 'img', 'aria-label': `Stable ${sw}%, canary ${cw}%` },
        h('div', { style: { background: 'var(--stable)', flexGrow: String(sw) } }, sw >= 12 ? sw + '%' : ''),
        h('div', { style: { background: 'var(--canary)', flexGrow: String(cw), justifyContent: 'flex-end' } }, cw >= 12 ? cw + '%' : '')),
      h('div', { class: 'legend' },
        h('span', {}, 'stable ' + (ro.stableVersion || '?')),
        h('span', {}, ro.inProgress && ro.canaryVersion ? 'canary ' + ro.canaryVersion : '')),
    ];
  }

  function renderAnalysis(ro) {
    const a = ro.analysis;
    if (!a) return h('p', { class: 'sub' }, 'No analysis has run for this revision.');
    const rows = [];
    for (const m of a.metrics) {
      const last = m.measurements[m.measurements.length - 1];
      rows.push(h('span', { title: m.condition || '' }, m.name));
      rows.push(h('span', { class: 'dots' }, m.measurements.length
        ? m.measurements.map((x) => h('span', { class: 'dot ' + x.phase, title: `${x.phase} · ${x.value ? metricValue(x.value) : '—'}${x.at ? ' · ' + clock(x.at) : ''}` }))
        : h('span', { class: 'muted' }, 'waiting for the first measurement')));
      rows.push(h('span', { class: 'muted' }, last ? (last.value ? metricValue(last.value) : last.phase) : ''));
    }
    return [
      h('p', { class: 'sub' }, `Analysis ${a.name}: ${a.phase || 'Pending'}${a.message ? ' — ' + a.message : ''}`),
      h('div', { class: 'metrics' }, rows),
    ];
  }

  function renderControls(st) {
    const ro = st.rollout || {};
    const running = ro.inProgress && !ro.aborted;
    const b = (label, enabled, onClick, extra) =>
      h('button', Object.assign({ disabled: !enabled || state.busy, on: { click: onClick } }, extra || {}), label);
    const controls = [];
    if (ro.paused) controls.push(b('Resume', true, act('resume')));
    else controls.push(b('Pause', running, act('pause')));
    controls.push(b('Skip step', running, act('skip')));
    controls.push(b('Promote fully', running, act('promote-full', `Send all ${st.name} traffic to ${ro.canaryVersion || 'the canary'} now, skipping the remaining steps?`)));
    if (ro.aborted) controls.push(b('Retry', true, act('retry', `Retry the canary of ${ro.canaryVersion || 'this revision'} from the first step?`)));
    else controls.push(b('Abort', running, act('abort', `Abort the canary? All ${st.name} traffic goes back to ${ro.stableVersion || 'stable'}.`), { class: 'danger' }));

    controls.push(h('span', { class: 'sep' }));
    const prev = st.previous;
    // Kargo runs one Promotion per Stage at a time, and the current one lasts
    // until the canary finishes. Mid-canary, Abort is the way back.
    const busyHint = st.promoting ? 'Kargo is still promoting. Abort the canary to return traffic to stable now.' : undefined;
    controls.push(b(prev ? 'Roll back to ' + prev.version : 'Roll back', !!prev && !st.promoting,
      () => promote(prev, `Roll ${st.name} back to ${prev.version}?` + (st.autoPromotion ? '\nAuto-promotion will be held until you release it in Kargo.' : '')),
      { title: busyHint || (prev ? undefined : 'Kargo has no earlier Freight for this stage.') }));

    const options = st.promotable || [];
    if (options.length) {
      const chosen = options.find((f) => f.name === state.promoteChoice[st.name]) || options[0];
      state.promoteChoice[st.name] = chosen.name;
      const sel = h('select', { 'aria-label': 'Freight to promote', on: { change: (e) => { state.promoteChoice[st.name] = e.target.value; } } },
        options.map((f) => h('option', { value: f.name, selected: f.name === chosen.name }, f.version + (f.alias ? ' (' + f.alias + ')' : ''))));
      controls.push(sel);
      controls.push(b('Promote', !st.promoting, () => {
        const f = options.find((x) => x.name === state.promoteChoice[st.name]);
        if (f) promote(f, `Promote ${f.version} to ${st.name}?`);
      }, { title: busyHint }));
    }
    return h('div', { class: 'controls' }, controls);
  }

  function renderActivity(ro) {
    if (!ro.events || !ro.events.length) return h('p', { class: 'sub' }, 'No recent events.');
    return h('div', { class: 'log' }, ro.events.map((e) =>
      h('div', { class: e.type === 'Warning' ? 'warning' : '' },
        h('span', { title: new Date(e.time).toString() }, clock(e.time)),
        h('span', {}, e.reason),
        h('span', {}, e.message))));
  }

  function renderStage(app) {
    const st = app.stages.find((s) => s.name === state.stage) || app.stages[0];
    if (!st) { $('stage').replaceChildren(); return; }
    state.stage = st.name;
    const ro = st.rollout;
    const parts = [];
    const [cls, label] = stageStatus(st);
    parts.push(h('div', { class: 'stage-head' },
      h('h3', {}, st.name), h('span', { class: 'muted' }, st.namespace), h('span', { class: 'pill ' + cls }, label),
      h('span', { class: 'grow' }),
      h('span', { class: 'links' },
        st.url ? h('a', { href: st.url, target: '_blank', rel: 'noopener' }, 'Open app') : '',
        st.argocdURL ? h('a', { href: st.argocdURL, target: '_blank', rel: 'noopener' }, 'Argo CD') : '')));
    if (st.errors && st.errors.length) parts.push(h('ul', { class: 'banner bad errors' }, st.errors.map((e) => h('li', {}, e))));
    if (st.promoting) parts.push(h('div', { class: 'banner info' }, `Kargo is promoting ${st.promoting.version} (${st.promoting.name}).`));
    else if (st.lastPromotion && /Failed|Errored|Aborted/.test(st.lastPromotion.phase || '')) {
      parts.push(h('div', { class: 'banner bad' }, `Last promotion of ${st.lastPromotion.version} ${st.lastPromotion.phase.toLowerCase()}${st.lastPromotion.message ? ': ' + st.lastPromotion.message : '.'}`));
    }
    if (ro && ro.aborted) parts.push(h('div', { class: 'banner bad' }, `Canary aborted. All traffic is on ${ro.stableVersion || 'stable'}.${ro.message ? ' ' + ro.message : ''}`));
    if (st.autoPromotionHeld) parts.push(h('div', { class: 'banner warn' }, 'Auto-promotion is held because a person chose this Freight. Release the hold in Kargo to resume it.'));

    if (ro) {
      parts.push(h('h2', {}, 'Canary steps'), renderSteps(ro));
      parts.push(h('h2', {}, 'Traffic'), renderTraffic(ro));
      parts.push(h('h2', {}, 'Health checks'), renderAnalysis(ro));
    }
    parts.push(h('h2', {}, 'Controls'), renderControls(st));
    if (ro) parts.push(h('h2', {}, 'Activity'), renderActivity(ro));
    $('stage').replaceChildren(...parts.flat());
  }

  function renderFreight(app) {
    $('freight').replaceChildren(...(app.freight.length ? app.freight.map((f) => h('tr', {},
      h('td', {}, f.version), h('td', { class: 'muted' }, f.alias),
      h('td', { class: 'muted', title: f.discoveredAt ? new Date(f.discoveredAt).toString() : '' }, ago(f.discoveredAt)),
      h('td', {}, (f.verifiedIn || []).join(', ') || '—'),
      h('td', {}, (f.currentlyIn || []).join(', ') || '—'))) : [h('tr', {}, h('td', { colspan: '5', class: 'muted' }, 'No Freight yet.'))]));
  }

  function render() {
    renderToast();
    if (!state.data) return;
    const sel = $('app-select');
    if (sel.options.length !== state.data.apps.length) {
      sel.replaceChildren(...state.data.apps.map((a) => h('option', { value: a.name }, a.name)));
    }
    sel.value = state.app;
    const app = currentApp();
    if (!app) return;
    const kargo = $('kargo-link');
    kargo.hidden = !app.kargoURL;
    if (app.kargoURL) kargo.href = app.kargoURL;
    renderPipeline(app);
    renderStage(app);
    renderFreight(app);
  }

  async function refresh() {
    try {
      const res = await fetch('/api/apps', { cache: 'no-store' });
      if (!res.ok) throw new Error((await res.text()) || res.status);
      state.data = await res.json();
      if (!state.app || !currentApp()) state.app = state.data.apps[0] && state.data.apps[0].name;
      const app = currentApp();
      if (app && !app.stages.some((s) => s.name === state.stage)) state.stage = app.stages[0] && app.stages[0].name;
    } catch (e) {
      state.toast = { kind: 'bad', text: 'Could not load status: ' + e.message, until: Date.now() + POLL_MS + 500 };
    }
    // Don't redraw under an open dropdown; the next poll catches up.
    if (document.activeElement && document.activeElement.tagName === 'SELECT') { renderToast(); return; }
    render();
  }

  $('app-select').addEventListener('change', (e) => { state.app = e.target.value; state.stage = null; refresh(); });
  fetch('/api/me').then((r) => r.json()).then((me) => { $('me').textContent = me.user + ' · ' + me.version; }).catch(() => {});
  refresh();
  setInterval(() => { if (!document.hidden && !state.busy) refresh(); }, POLL_MS);
})();
