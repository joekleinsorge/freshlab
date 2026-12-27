'use strict';
(() => {
  const POLL_MS = 4000;
  const state = { json: '', data: null, openKeys: new Set(), busy: false, toastTimer: null };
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
    const fn = a.version
      ? () => post(base + '/deploy', { version: a.version })
      : () => post(`${base}/rollout/${a.id}`);
    const btn = h('button', { type: 'button', class: a.danger ? 'danger' : '' }, a.label);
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

  function envColumn(app, env) {
    const shown = env.canary && !env.canary.failed ? env.canary.to : env.version;
    const pods = env.pods.total
      ? (env.pods.ready === env.pods.total ? plural(env.pods.total, 'pod') : `${env.pods.ready} of ${plural(env.pods.total, 'pod')} ready`)
      : 'no pods';
    const idleButtons = env.canary ? [] : env.actions.filter((a) => a.id === 'rollback' || a.id === 'resume' || a.id === 'pause');
    const col = h('div', { class: 'env' },
      h('div', { class: 'label' }, env.name),
      null,
      h('div', { class: 'version' }, shown, env.canary && !env.canary.failed && h('span', { class: 'tag' }, 'canary')),
      h('p', { class: 'status' }, h('span', { class: 'state ' + env.status }, env.statusText), ' · ' + pods));
    col.append(...errorPanels(app, env));
    if (env.canary) col.append(canaryPanel(app, env));
    else {
      col.append(h('p', { class: 'sub' },
        `All traffic on ${env.version}.`, env.settledAt && ` Last rollout finished ${dateTimeFmt.format(new Date(env.settledAt))}.`));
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

  function releaseBlock(r) {
    const files = r.diffURL && h('p', { class: 'files' },
      `${plural(r.filesChanged, 'file')} changed, +${r.additions} \u2212${r.deletions} \u00b7 `,
      h('a', { href: r.diffURL, target: '_blank', rel: 'noopener' }, 'See the diff \u2197'));
    return h('div', { class: 'release' },
      h('h5', {}, r.version, r.date && h('span', { class: 'meta' }, releaseDate(r.date))),
      r.note && h('p', { class: 'headline' }, r.note),
      r.groups.flatMap((g) => [h('div', { class: 'group' }, g.name), h('ul', {}, g.entries.map((e) => h('li', {}, e)))]),
      files);
  }

  function linkColumn(app, link, from, to) {
    const col = h('div', { class: 'link' }, h('div', { class: 'label' }, 'What changed'), null);
    const c = link.changes;
    if (link.same) {
      col.append(h('div', { class: 'version nothing' }, 'Nothing'),
        h('p', { class: 'sub' }, `${from.name} and ${to.name} both run ${from.version}.`));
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

  function railLink(app, link, to) {
    const cell = h('div', { class: 'rail-cell' });
    if (link.promote) {
      const btn = h('button', { type: 'button', class: 'pill' }, link.promote.label);
      btn.addEventListener('click', () => run(btn,
        () => post(`/api/apps/${encodeURIComponent(app.name)}/envs/${encodeURIComponent(to.name)}/deploy`, { version: link.promote.version }),
        `Promote ${link.promote.version} to ${to.name}?`));
      cell.append(btn);
    } else {
      cell.append(h('span', { class: 'pill' }, link.hint ? 'Not ready to promote' : 'Nothing to promote'));
    }
    return cell;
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
      if (i < n - 1) rail.append(railLink(app, app.links[i], app.envs[i + 1]));
    });
    railRow.append(rail);

    // Labels and versions sit under the line, one cell per column.
    app.envs.forEach((env, i) => {
      grid.append(envColumn(app, env));
      if (i < n - 1) grid.append(linkColumn(app, app.links[i], env, app.envs[i + 1]));
    });
    // The column headers are drawn by the cells; lift the rail above them.
    return h('section', { class: 'app' },
      h('div', { class: 'app-head' }, h('h1', {}, 'Deploys'), h('span', { class: 'app-name' }, app.name),
        h('span', { class: 'stamp' }, state.data ? 'Updated ' + clockFmt.format(new Date(state.data.time)) : '')),
      railRow, grid);
  }

  function render() {
    page.replaceChildren(...state.data.apps.map(appSection));
    // The line ends at the last node instead of running off the page.
    page.querySelectorAll('.rail').forEach((rail) => {
      const cells = rail.querySelectorAll('.rail-cell');
      const last = cells[cells.length - 1];
      rail.querySelector('.rail-line').style.width = last.offsetLeft + 11 + 'px';
    });
  }

  async function refresh() {
    try {
      const resp = await fetch('/api/apps', { cache: 'no-store' });
      if (!resp.ok) throw new Error(resp.statusText);
      const text = await resp.text();
      const data = JSON.parse(text);
      // Skip the redraw when only the clock moved, so text selection and
      // folded details are not disturbed.
      const key = JSON.stringify(data.apps);
      if (key !== state.json) {
        state.json = key;
        state.data = data;
        render();
      }
    } catch (err) {
      toast('Could not reach the portal: ' + err.message, true);
    }
  }

  function tick() {
    document.querySelectorAll('[data-until]').forEach((el) => { el.textContent = countdown(el.dataset.until); });
  }

  refresh();
  setInterval(refresh, POLL_MS);
  setInterval(tick, 1000);
})();
