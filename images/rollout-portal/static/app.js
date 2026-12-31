'use strict';
(() => {
  const POLL_MS = 4000;
  const TRAFFIC_MS = 2000;
  // The chosen app lives in the URL (?app=), so a link opens the same page.
  const state = {
    json: '', data: null, openKeys: new Set(), busy: false, toastTimer: null,
    app: new URLSearchParams(location.search).get('app') || '',
    traffic: null, trafficSeq: 0, trafficApplied: 0, bands: new Map(),
  };
  const page = document.getElementById('page');

  // h('div', {class: 'x'}, child, 'text', ...): text is always set as text,
  // never parsed as HTML, because every value comes from the cluster.
  function h(tag, attrs, ...children) {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v === undefined || v === null || v === false) continue;
      if (k === 'class') el.className = v;
      else if (k === 'on') for (const [ev, fn] of Object.entries(v)) el.addEventListener(ev, fn);
      else el.setAttribute(k, v === true ? '' : v);
    }
    for (const c of children.flat()) {
      if (c === undefined || c === null || c === false) continue;
      el.append(c instanceof Node ? c : document.createTextNode(String(c)));
    }
    return el;
  }
  const svg = (tag, attrs) => {
    const el = document.createElementNS('http://www.w3.org/2000/svg', tag);
    for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, v);
    return el;
  };

  const dateFmt = new Intl.DateTimeFormat('en-US', { month: 'short', day: 'numeric' });
  const dateTimeFmt = new Intl.DateTimeFormat('en-US', { month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit' });
  const clockFmt = new Intl.DateTimeFormat('en-US', { hour: 'numeric', minute: '2-digit', second: '2-digit' });
  const plural = (n, one, many) => `${n} ${n === 1 ? one : many || one + 's'}`;

  function ago(t) {
    const s = Math.max(0, Math.round((Date.now() - new Date(t)) / 1000));
    if (s < 60) return s + ' s ago';
    if (s < 3600) return Math.floor(s / 60) + ' min ago';
    if (s < 86400) return Math.floor(s / 3600) + ' h ago';
    return Math.floor(s / 86400) + ' d ago';
  }
  function activeTime(t) {
    const elapsed = Math.max(0, Math.floor((Date.now() - new Date(t).getTime()) / 1000));
    if (elapsed < 60) return `${elapsed} s`;
    if (elapsed < 3600) return `${Math.floor(elapsed / 60)} min`;
    if (elapsed < 86400) return `${Math.floor(elapsed / 3600)} h`;
    return `${Math.floor(elapsed / 86400)} d`;
  }
  function countdown(t) {
    const s = Math.round((new Date(t) - Date.now()) / 1000);
    if (s <= 0) return 'any moment';
    return s < 60 ? `${s} s` : `${Math.floor(s / 60)} min ${s % 60} s`;
  }

  function toast(text, bad) {
    const box = document.getElementById('toast');
    box.replaceChildren(h('div', { class: 'msg' + (bad ? ' bad' : '') }, text));
    clearTimeout(state.toastTimer);
    state.toastTimer = setTimeout(() => box.replaceChildren(), bad ? 9000 : 4000);
  }

  async function post(url, body) {
    const resp = await fetch(url, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-Rollout-Portal': '1' },
      body: JSON.stringify(body || {}),
    });
    const out = await resp.json().catch(() => ({}));
    if (!resp.ok) throw new Error(out.error || resp.statusText);
    return out;
  }

  async function run(button, fn, confirmText) {
    if (state.busy) return;
    if (confirmText && !window.confirm(confirmText)) return;
    state.busy = true;
    button.classList.add('busy');
    try {
      toast((await fn()).message);
    } catch (err) {
      toast(err.message, true);
    } finally {
      state.busy = false;
      await refresh();
    }
  }

  function actionButton(app, env, a) {
    const base = `/api/apps/${encodeURIComponent(app.name)}/envs/${encodeURIComponent(env.name)}`;
    let fn = () => post(`${base}/rollout/${a.id}`);
    if (a.version) fn = () => post(base + '/deploy', { version: a.version });
    if (a.id === 'error-demo') fn = () => post(base + '/error-demo');
    const btn = h('button', { type: 'button', class: a.id === 'rollback' ? 'rollback' : a.danger ? 'danger' : '' }, a.label);
    btn.addEventListener('click', () => run(btn, fn, a.confirm));
    return btn;
  }

  // <details> keeps its open state across the redraw every few seconds.
  function folded(key, summary, ...body) {
    const d = h('details', { 'data-key': key }, h('summary', {}, summary), ...body);
    if (state.openKeys.has(key)) d.open = true;
    d.addEventListener('toggle', () => (d.open ? state.openKeys.add(key) : state.openKeys.delete(key)));
    return d;
  }

  function sparkline(row) {
    const W = 84, H = 30;
    const el = svg('svg', { class: 'spark', viewBox: `0 0 ${W} ${H}`, role: 'img', 'aria-label': `${row.label}, recent readings` });
    const values = row.points.filter((p) => p.state === 'pass' || p.state === 'fail').map((p) => p.value);
    const top = Math.max(1e-9, ...values, row.threshold ?? 0) * 1.15;
    const n = Math.max(row.points.length, 1);
    const step = W / Math.max(n, 12);
    const barW = Math.max(2, step - 1.5);
    row.points.forEach((p, i) => {
      const x = i * step;
      const hgt = p.state === 'pass' || p.state === 'fail' ? Math.max(2, (p.value / top) * (H - 2)) : 2;
      el.append(svg('rect', { class: 'bar ' + p.state, x, y: H - hgt, width: barW, height: hgt, rx: 1 }));
    });
    if (row.threshold != null) {
      const y = H - (row.threshold / top) * (H - 2);
      el.append(svg('line', { class: 'limit', x1: 0, x2: W, y1: y, y2: y }));
    }
    return el;
  }

  function checksSection(env) {
    const c = env.checks;
    if (!c) return null;
    const meta = c.live
      ? 'Live, measuring now'
      : `Canary of ${c.version}${c.at ? ', ' + dateFmt.format(new Date(c.at)) : ''}`;
    return h('section', { class: 'section' },
      h('div', { class: 'section-head' }, h('h4', {}, 'Health checks'), h('span', { class: 'meta' }, meta)),
      c.rows.map((r) => h('div', { class: 'check' },
        h('div', {}, h('div', { class: 'name' }, r.label), r.need && h('div', { class: 'need' }, 'needs ' + r.need)),
        h('div', { class: 'reading ' + r.state }, r.reading),
        sparkline(r),
        h('span', { class: 'mark ' + r.state, title: r.state === 'nodata' ? 'No readings yet' : '' },
          { pass: '✓', fail: '✕', error: '!', nodata: '–' }[r.state] || ''))));
  }

  function stepTrack(steps, withState) {
    return h('ol', { class: 'steps' }, steps.map((s) => h('li', { class: [withState ? s.state : '', s.kind === 'pause' ? 'pause' : ''].join(' ') },
      h('span', { class: 't' }, s.kind === 'setWeight' ? s.label : ''),
      h('span', { class: 'dot' }),
      h('span', { class: 't' }, s.kind === 'pause' ? s.label : ''))));
  }

  function canaryPanel(app, env) {
    const c = env.canary;
    const actions = env.actions.filter((a) => !a.version && a.id !== 'retry');
    const title = c.failed ? `Canary of ${c.to} stopped` : `Canary of ${c.to}`;
    let meta = '';
    if (!c.failed) {
      meta = `Step ${c.stepNumber} of ${c.stepCount}`;
      if (c.nextStepAt) meta += ' · next step in ';
      if (c.waitingOnYou) meta += ' · waiting for you';
    }
    const metaEl = h('span', { class: 'when' }, meta);
    if (!c.failed && c.nextStepAt) metaEl.append(h('span', { 'data-until': c.nextStepAt }, countdown(c.nextStepAt)));
    return h('div', { class: 'panel canary' + (c.failed ? ' failed' : '') },
      h('div', { class: 'panel-meta' }, h('h3', {}, title), metaEl),
      env.traffic && env.traffic.length ? [
        h('div', { class: 'split', role: 'img', 'aria-label': env.traffic.map((t) => `${t.version} ${t.percent}%`).join(', ') },
          env.traffic.map((t) => {
            const seg = h('div', { class: 'seg' + (t.canary ? ' canary' : '') });
            seg.style.width = t.percent + '%';
            return seg;
          })),
        h('div', { class: 'legend' }, env.traffic.map((t) => h('span', {}, h('i', { class: 'dot' + (t.canary ? ' canary' : '') }), `${t.version} · ${t.percent}%`))),
      ] : null,
      stepTrack(c.steps, true),
      actions.length ? h('div', { class: 'buttons' }, actions.map((a) => actionButton(app, env, a))) : null);
  }

  function errorPanels(app, env) {
    const retry = env.actions.filter((a) => a.id === 'retry' || a.id === 'retry-deploy');
    return env.errors.map((e, i) => h('div', { class: 'panel error' },
      h('h3', {}, 'Something went wrong'),
      h('p', {}, e.headline),
      e.detail && folded(`${env.name}:error:${i}`, 'Show the raw message', h('pre', { class: 'raw' }, e.detail)),
      i === env.errors.length - 1 && retry.length ? h('div', { class: 'buttons' }, retry.map((a) => actionButton(app, env, a))) : null));
  }

  // The error demo's note stays in its column from Inject errors until the
  // environment is back on its earlier build, and a while after.
  function demoPanel(env) {
    const d = env.errorDemo;
    if (!d) return null;
    return h('div', { class: 'panel demo' },
      h('h3', {}, 'Error demo'),
      h('p', {}, d.text, d.until && h('span', { 'data-until': d.until }, countdown(d.until)), d.until && '.'));
  }

  // The idle line's rate comes from the gateway, which the page asks every
  // 2 s; until it answers the line shows the version alone.
  function envTraffic(name) {
    if (!state.traffic) return null;
    const env = state.traffic.envs.find((e) => e.env === name);
    const gateway = state.traffic.gatewayStatus || (state.traffic.warm ? 'measured' : 'warming');
    return env && { ...env, gatewayStatus: env.gatewayStatus || gateway };
  }
  function unavailableTraffic(traffic) {
    return { ...traffic, warm: false, gatewayStatus: 'unavailable', envs: traffic.envs.map((env) => ({ ...env, gatewayStatus: 'unavailable' })) };
  }
  function rateSuffix(name) {
    const t = envTraffic(name);
    return t && t.stable && t.gatewayStatus === 'measured' ? ` · ${(Math.round(t.total * 10) / 10).toFixed(1)} req/s` : '';
  }

  function envColumn(app, env) {
    const shown = env.canary && !env.canary.failed ? env.canary.to : env.version;
    const pods = env.pods.total
      ? (env.pods.ready === env.pods.total ? plural(env.pods.total, 'pod') : `${env.pods.ready} of ${plural(env.pods.total, 'pod')} ready`)
      : 'no pods';
    const idleButtons = env.canary ? [] : env.actions.filter((a) => ['rollback', 'resume', 'pause', 'error-demo'].includes(a.id));
    const col = h('div', { class: 'env' },
      h('div', { class: 'label' }, env.name),
      null,
      h('div', { class: 'version' }, shown, env.canary && !env.canary.failed && h('span', { class: 'tag' }, 'canary')),
      h('p', { class: 'status' }, h('span', { class: 'state ' + env.status }, env.statusText), ' · ' + pods));
    const validSince = env.activeSince && Number.isFinite(new Date(env.activeSince).getTime());
    const prefix = env.canary ? `${env.version} active for ` : 'Active for ';
    col.append(validSince
      ? folded(`${env.name}:active-time`, h('span', {}, prefix,
        h('span', { 'data-active-since': env.activeSince }, activeTime(env.activeSince))),
        h('span', {}, `Started ${new Date(env.activeSince).toLocaleString()}`))
      : h('p', { class: 'active-time' }, 'Active time unavailable'));
    const demo = demoPanel(env);
    if (demo) col.append(demo);
    col.append(...errorPanels(app, env));
    if (env.canary) col.append(canaryPanel(app, env));
    else {
      col.append(h('p', { class: 'sub idle', title: env.settledAt ? `Last rollout finished ${dateTimeFmt.format(new Date(env.settledAt))}` : null },
        `All traffic on ${env.version}`, h('span', { class: 'rate', 'data-rate': env.name }, rateSuffix(env.name))));
      if (idleButtons.length) col.append(h('div', { class: 'buttons' }, idleButtons.map((a) => actionButton(app, env, a))));
    }
    const checks = checksSection(env);
    if (checks) col.append(checks);
    if (env.nextCanary) {
      col.append(h('section', { class: 'section' },
        h('div', { class: 'section-head' }, h('h4', {}, 'Next canary'), h('span', { class: 'meta' }, env.nextCanary.summary)),
        stepTrack(env.nextCanary.steps, false)));
    }
    if (env.activity.length && (env.canary || env.errors.length)) {
      col.append(h('section', { class: 'section' },
        h('div', { class: 'section-head' }, h('h4', {}, 'Activity')),
        h('ul', { class: 'activity' }, env.activity.map((e) => h('li', {}, h('span', { class: 'when' }, ago(e.time)), h('span', {}, e.message))))));
    }
    const links = [env.url && h('a', { href: env.url, target: '_blank', rel: 'noopener' }, `Open ${env.name} app ↗`),
      env.argocdURL && h('a', { href: env.argocdURL, target: '_blank', rel: 'noopener' }, 'Argo CD ↗')].filter(Boolean);
    if (links.length) col.append(h('div', { class: 'links' }, links));
    return col;
  }

  // A release's date arrives as YYYY-MM-DD; parsing it as a local date keeps
  // the day the changelog names in every time zone.
  function releaseDate(d) {
    const [y, m, day] = d.split('-').map(Number);
    return dateFmt.format(new Date(y, m - 1, day));
  }

  function releaseCounts(r) {
    if (r.totals) {
      const since = r.countedSince ? ` since ${r.countedSince}` : '';
      return `${plural(r.filesChanged, 'file')} changed, +${r.additions} \u2212${r.deletions}${since} \u00b7 `;
    }
    return r.countedIn ? `Included in ${r.countedIn}'s line counts \u00b7 ` : 'Line counts unavailable \u00b7 ';
  }

  function releaseBlock(r) {
    const files = r.diffURL && h('p', { class: 'files' }, releaseCounts(r),
      h('a', { href: r.diffURL, target: '_blank', rel: 'noopener' }, 'See the diff \u2197'));
    return h('div', { class: 'release' },
      h('h5', {}, r.version, r.date && h('span', { class: 'meta' }, releaseDate(r.date))),
      r.note && h('p', { class: 'headline' }, r.note),
      r.groups.flatMap((g) => [h('div', { class: 'group' }, g.name), h('ul', {}, g.entries.map((e) => h('li', {}, e)))]),
      files);
  }

  function linkColumn(app, link, from, to) {
    const col = h('div', { class: 'link' }, h('div', { class: 'label' }, 'What changed'), null);
    if (link.promote) {
      const btn = h('button', { type: 'button', class: 'promote' }, link.promote.label);
      btn.addEventListener('click', () => run(btn,
        () => post(`/api/apps/${encodeURIComponent(app.name)}/envs/${encodeURIComponent(to.name)}/deploy`, { version: link.promote.version }),
        `Promote ${link.promote.version} to ${to.name}?`));
      col.append(h('div', { class: 'buttons' }, btn));
    }
    const c = link.changes;
    if (link.same) {
      col.append(h('div', { class: 'version nothing' }, 'Nothing'), h('p', { class: 'sub' }, link.note));
    } else if (c) {
      const rels = c.releases || [];
      const n = rels.length || c.commits.length;
      col.append(h('div', { class: 'version nothing' }, c.error ? 'Unknown' : n === 0 ? 'No app changes' : plural(n, rels.length ? 'release' : 'change')),
        h('p', { class: 'sub' }, `from ${to.name}'s ${to.version} to ${from.name}'s ${from.canary ? from.canary.to : from.version}`));
      if (c.error) {
        col.append(h('div', { class: 'panel error' }, h('p', {}, c.error.headline),
          c.error.detail && folded(`${from.name}:changes`, 'Show the raw message', h('pre', { class: 'raw' }, c.error.detail)),
          c.compareURL && h('p', {}, h('a', { href: c.compareURL, target: '_blank', rel: 'noopener' }, 'See the comparison on GitHub ↗'))));
      }
      rels.forEach((r) => col.append(releaseBlock(r)));
      if (!rels.length) c.commits.slice(0, 8).forEach((cm) => col.append(h('div', { class: 'commit' },
        h('span', { class: 'subject' }, cm.subject),
        h('span', { class: 'meta' }, h('a', { href: cm.url, target: '_blank', rel: 'noopener' }, cm.sha), ' · ' + dateFmt.format(new Date(cm.date))))));
      if (!rels.length && n > 8 && c.compareURL) col.append(h('p', { class: 'more' }, h('a', { href: c.compareURL, target: '_blank', rel: 'noopener' }, `and ${n - 8} more ↗`)));
    }
    if (link.hint) col.append(h('p', { class: 'sub' }, link.hint));
    return col;
  }

  function railCell(env) {
    return h('div', { class: 'rail-cell' }, h('i', { class: 'node ' + env.status }));
  }

  function picker() {
    const names = state.data.names || [];
    const sel = h('select', { class: 'picker', 'aria-label': 'App' }, names.map((n) => h('option', { value: n }, n)));
    sel.value = state.data.apps[0].name;
    sel.addEventListener('change', () => {
      state.app = sel.value;
      history.pushState(null, '', '?app=' + encodeURIComponent(state.app));
      state.json = '';
      state.traffic = null;
      refresh();
    });
    return sel;
  }

  // Bands are kept between redraws: they hold their moving dots, and the page
  // redraws whenever the app's data changes.
  function bandFor(app, env) {
    const key = `${app.name}/${env.name}`;
    let b = state.bands.get(key);
    if (!b) {
      b = window.TrafficBand.create(app.name, env.name);
      state.bands.set(key, b);
      window.TrafficBand.bands.add(b);
    }
    b.update(env, envTraffic(env.name));
    return b;
  }

  function bandsSection(app) {
    const live = new Set();
    const out = [];
    for (const env of app.envs) {
      if (!env.band || !state.traffic || !state.traffic.enabled) continue;
      live.add(`${app.name}/${env.name}`);
      out.push(bandFor(app, env).root);
    }
    for (const [key, b] of state.bands) {
      if (!live.has(key)) { state.bands.delete(key); window.TrafficBand.bands.delete(b); }
    }
    return out;
  }

  function appSection(app) {
    // Environments and the links between them alternate across one grid.
    const n = app.envs.length;
    const grid = h('div', { class: 'grid' });
    grid.style.gridTemplateColumns = app.envs.map((_, i) => (i + 1 < n ? 'minmax(0, 1fr) minmax(0, .85fr)' : 'minmax(0, 1fr)')).join(' ');
    const railRow = h('div', { class: 'rail' }, h('div', { class: 'rail-line' }));
    const rail = h('div', { class: 'grid rail-grid' });
    rail.style.gridTemplateColumns = grid.style.gridTemplateColumns;
    app.envs.forEach((env, i) => {
      rail.append(railCell(env));
      if (i < n - 1) rail.append(h('div', { class: 'rail-cell' }));
    });
    railRow.append(rail);

    // Labels and versions sit under the line, one cell per column.
    app.envs.forEach((env, i) => {
      grid.append(envColumn(app, env));
      if (i < n - 1) grid.append(linkColumn(app, app.links[i], env, app.envs[i + 1]));
    });
    // The column headers are drawn by the cells; lift the rail above them.
    return h('section', { class: 'app' },
      h('div', { class: 'app-head' }, h('h1', {}, 'Deploys'), picker(),
        h('span', { class: 'stamp' }, state.data ? 'Updated ' + clockFmt.format(new Date(state.data.time)) : '')),
      railRow, grid, bandsSection(app));
  }

  function render() {
    page.replaceChildren(appSection(state.data.apps[0]));
    // The line ends at the last node instead of running off the page.
    page.querySelectorAll('.rail').forEach((rail) => {
      const cells = rail.querySelectorAll('.rail-cell');
      const last = cells[cells.length - 1];
      rail.querySelector('.rail-line').style.width = last.offsetLeft + 11 + 'px';
    });
  }

  async function refresh() {
    try {
      const resp = await fetch('/api/apps?app=' + encodeURIComponent(state.app), { cache: 'no-store' });
      if (!resp.ok) throw new Error(resp.statusText);
      const text = await resp.text();
      const data = JSON.parse(text);
      // Skip the redraw when only the clock moved, so text selection and
      // folded details are not disturbed.
      const key = JSON.stringify([data.apps, data.names]);
      if (key !== state.json) {
        state.json = key;
        state.data = data;
        if (state.app !== data.apps[0].name || !location.search.includes('app=')) {
          state.app = data.apps[0].name;
          history.replaceState(null, '', '?app=' + encodeURIComponent(state.app));
        }
        render();
      }
    } catch (err) {
      toast('Could not reach the portal: ' + err.message, true);
    }
  }

  function tick() {
    document.querySelectorAll('[data-until]').forEach((el) => { el.textContent = countdown(el.dataset.until); });
    document.querySelectorAll('[data-active-since]').forEach((el) => { el.textContent = activeTime(el.dataset.activeSince); });
  }

  // Which environments show a band decides what the traffic read asks for.
  async function refreshTraffic() {
    if (document.hidden || !state.data) return;
    const app = state.data.apps[0];
    const key = state.json;
    const seq = ++state.trafficSeq;
    const current = () => seq > state.trafficApplied && key === state.json && !document.hidden && state.app === app.name && state.data && state.data.apps[0].name === app.name;
    const detail = app.envs.filter((e) => e.band).map((e) => e.name).join(',');
    try {
      const resp = await fetch(`/api/apps/${encodeURIComponent(app.name)}/traffic?detail=${encodeURIComponent(detail)}`, { cache: 'no-store' });
      if (!resp.ok) throw new Error(resp.statusText);
      const traffic = await resp.json();
      if (!current()) return;
      state.trafficApplied = seq;
      const wasEnabled = state.traffic && state.traffic.enabled;
      state.traffic = traffic;
      if (!wasEnabled && state.traffic.enabled && detail) { state.json = ''; return refresh(); }
      document.querySelectorAll('[data-rate]').forEach((n) => { n.textContent = rateSuffix(n.dataset.rate); });
      for (const env of app.envs) {
        const b = state.bands.get(`${app.name}/${env.name}`);
        if (b) b.update(env, envTraffic(env.name));
      }
    } catch (err) {
      if (!current() || !state.traffic) return;
      state.trafficApplied = seq;
      state.traffic = unavailableTraffic(state.traffic);
      document.querySelectorAll('[data-rate]').forEach((n) => { n.textContent = ''; });
      for (const env of app.envs) {
        const b = state.bands.get(`${app.name}/${env.name}`);
        if (b) b.update(env, envTraffic(env.name));
      }
    }
  }

  document.addEventListener('visibilitychange', () => {
    state.trafficApplied = ++state.trafficSeq;
    if (!document.hidden) {
      if (state.traffic) state.traffic = unavailableTraffic(state.traffic);
      if (state.data) for (const env of state.data.apps[0].envs) {
        const b = state.bands.get(`${state.data.apps[0].name}/${env.name}`);
        if (b) b.update(env, envTraffic(env.name));
      }
      refresh();
      refreshTraffic();
    }
  });
  window.addEventListener('popstate', () => {
    state.app = new URLSearchParams(location.search).get('app') || '';
    state.json = '';
    state.traffic = null;
    refresh();
  });
  refresh().then(refreshTraffic);
  setInterval(refresh, POLL_MS);
  setInterval(refreshTraffic, TRAFFIC_MS);
  setInterval(tick, 1000);
})();
