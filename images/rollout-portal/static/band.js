'use strict';
// The Live traffic band: a route map from the gateway to the stable and
// canary versions with one dot per two requests, a chart of the canary's share of
// requests over time, and the gateway's most recent requests.
//
// The product's settings: stable is green and the canary purple (the line's
// own colours), motion is calm (one dot for every two requests), and the set
// weight, the history chart and the recent requests all show.
(() => {
  const SETTINGS = { dotsPerRequest: 0.5, setWeight: true, history: true, recentRequests: true };
  const INK = '#15171c', MUTED = '#5b6270', FAINT = '#8a92a0', LINE = '#dfe3e8', RULE = '#eceff3';
  const GREEN = '#0c8a5e', CANARY = '#7a4de0', RED = '#cb2a3c';
  const NS = 'http://www.w3.org/2000/svg';
  // A dot crosses the map in about two seconds, a little faster or slower
  // each time so the stream does not move in lockstep.
  const TRAVEL_S = 2;
  const MAX_DOTS_PER_SECOND = 40;

  function el(tag, attrs, ...children) {
    const e = document.createElementNS(NS, tag);
    for (const [k, v] of Object.entries(attrs || {})) if (v !== undefined && v !== null) e.setAttribute(k, v);
    for (const c of children.flat()) if (c !== undefined && c !== null && c !== false) e.append(c instanceof Node ? c : document.createTextNode(String(c)));
    return e;
  }
  function html(tag, attrs, ...children) {
    const e = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) if (v !== undefined && v !== null && v !== false) e.setAttribute(k, v === true ? '' : v);
    for (const c of children.flat()) if (c !== undefined && c !== null && c !== false) e.append(c instanceof Node ? c : document.createTextNode(String(c)));
    return e;
  }

  const clockFmt = new Intl.DateTimeFormat('en-US', { hour: 'numeric', minute: '2-digit', second: '2-digit' });
  const minuteFmt = new Intl.DateTimeFormat('en-US', { hour: 'numeric', minute: '2-digit' });
  const pct = (x) => Math.round(x * 100) + '%';
  const rateText = (x) => (Math.round(x * 10) / 10).toFixed(1) + ' req/s';

  // The map's geometry: lanes leave the gateway together, then split.
  const GW = [50, 120];
  const LANES = {
    stable: [[50, 112], [236, 112], [278, 60], [472, 60]],
    canary: [[50, 128], [236, 128], [278, 180], [472, 180]],
  };
  const END = { stable: [472, 60], canary: [472, 180] };
  const points = (p) => p.map((q) => q.join(',')).join(' ');
  const lengths = Object.fromEntries(Object.entries(LANES).map(([k, p]) => [k, p.slice(1).reduce((n, q, i) => n + Math.hypot(q[0] - p[i][0], q[1] - p[i][1]), 0)]));
  function along(path, d) {
    for (let i = 1; i < path.length; i++) {
      const l = Math.hypot(path[i][0] - path[i - 1][0], path[i][1] - path[i - 1][1]);
      if (d <= l) {
        const f = d / l;
        return [path[i - 1][0] + (path[i][0] - path[i - 1][0]) * f, path[i - 1][1] + (path[i][1] - path[i - 1][1]) * f];
      }
      d -= l;
    }
    return path[path.length - 1];
  }

  const reducedMotion = window.matchMedia ? window.matchMedia('(prefers-reduced-motion: reduce)') : { matches: false };

  function band(appName, envName) {
    const dotsLayer = el('g', { class: 'dots', 'aria-hidden': 'true' });
    const mapLayer = el('g');
    const map = el('svg', { class: 'route-map', viewBox: '0 0 750 236', width: '100%', role: 'img' }, mapLayer, dotsLayer);
    const head = html('div', { class: 'band-head' });
    const chartBox = html('section', { class: 'section chart-box' });
    const recentBox = html('section', { class: 'section' });
    const root = html('section', { class: 'band', 'aria-label': `Live traffic to ${appName} in ${envName}` }, head, map, chartBox, recentBox);
    const self = { root, env: null, traffic: null, dots: [], acc: { stable: 0, canary: 0 }, rates: { stable: 0, canary: 0 }, failure: { stable: 0, canary: 0 } };

    function terminal(role, side, v, info) {
      const [x, y] = END[role];
      const g = el('g');
      const canary = role === 'canary';
      g.append(el('circle', { cx: x, cy: y, r: 12, fill: canary && !info.stopped ? CANARY : '#fff', stroke: canary && info.stopped ? RED : INK, 'stroke-width': 5 }));
      g.append(el('text', { x: x + 26, y: y - 14, 'font-size': 24, 'font-weight': 700, fill: INK, 'letter-spacing': -0.5 }, v,
        el('tspan', { class: 'm', 'font-size': 12, 'font-weight': 600, fill: canary ? CANARY : MUTED, dx: 10 }, role)));
      if (canary && info.stopped) {
        g.append(el('text', { x: x + 26, y: y + 9, 'font-size': 13.5, fill: INK },
          el('tspan', { fill: RED, 'font-weight': 600 }, 'Stopped'), info.why && el('tspan', { fill: MUTED }, ' · ' + info.why)));
        g.append(el('text', { x: x + 26, y: y + 29, 'font-size': 12.5, class: 'm', fill: MUTED }, `all traffic back on ${info.stableVersion}`));
        return g;
      }
      const line2 = el('text', { x: x + 26, y: y + 9, 'font-size': 13.5, fill: INK },
        el('tspan', { 'font-weight': 600, 'font-size': 16 }, info.measured ? `${pct(side.share)} of requests` : info.label),
        info.set != null && SETTINGS.setWeight ? el('tspan', { fill: MUTED }, ` · set ${info.set}%`) : null);
      const ok = side.success == null ? 'no requests' : pct(side.success) + ' ok';
      const p95 = side.p95Ms == null ? 'p95 –' : `p95 ${side.p95Ms < 10 ? side.p95Ms.toFixed(1) : Math.round(side.p95Ms)} ms`;
      g.append(line2, el('text', { x: x + 26, y: y + 29, 'font-size': 12.5, class: 'm', fill: MUTED }, info.measured ? `${rateText(side.rate)} · ${ok} · ${p95}` : p95));
      return g;
    }

    function matchingTraffic() {
      return self.traffic && self.traffic.routeKey === self.env.band.routeKey ? self.traffic : null;
    }

    function drawMap() {
      const { env } = self;
      const traffic = matchingTraffic();
      const b = env.band;
      const t = traffic && traffic.checked && traffic.stable && traffic.gatewayStatus === 'measured' ? traffic : null;
      const stopped = b.outcome === 'stopped';
      const finished = b.outcome === 'finished';
      const empty = { rate: 0, share: 0, success: null, p95Ms: null };
      const sSide = (traffic && traffic.stable) || empty;
      const cSide = (traffic && traffic.canary) || empty;
      const measured = !!t && t.total > 0;
      const fraction = (side) => Math.max(0, Math.min(1, Number.isFinite(side.share) ? side.share : 0));
      const lane = (path, colour, side, disabled) => {
        const f = measured && !disabled ? fraction(side) : 0;
        return el('polyline', { points: points(path), fill: 'none', stroke: f > 0 ? colour : LINE,
          'stroke-width': f > 0 ? 6 + 12 * f : 2, 'stroke-dasharray': f > 0 ? null : '5 6',
          'vector-effect': 'non-scaling-stroke', 'stroke-linejoin': 'round', 'stroke-linecap': 'round' });
      };
      const label = t ? 'No requests' : traffic && traffic.gatewayStatus === 'unavailable' ? 'Gateway unavailable' : 'Waiting for gateway';
      const g = el('g');
      g.append(lane(LANES.stable, GREEN, sSide, false));
      g.append(lane(LANES.canary, CANARY, cSide, stopped || finished));
      g.append(el('text', { x: GW[0], y: GW[1] - 34, 'text-anchor': 'middle', 'font-size': 13, 'font-weight': 600, fill: INK }, 'Gateway'));
      g.append(el('circle', { cx: GW[0], cy: GW[1], r: 15, fill: '#fff', stroke: INK, 'stroke-width': 5 }));
      g.append(el('text', { x: GW[0], y: GW[1] + 44, 'text-anchor': 'middle', 'font-size': 16, 'font-weight': 700, fill: INK }, t ? rateText(t.total) : '–'));
      g.append(el('text', { x: GW[0], y: GW[1] + 62, 'text-anchor': 'middle', 'font-size': 11, class: 'm', fill: FAINT }, 'coming in'));

      const stableSet = stopped || finished ? null : 100 - env.canary.weight;
      g.append(terminal('stable', sSide, b.stable, { set: finished ? null : stableSet, measured, label }));
      if (finished) {
        g.append(el('circle', { cx: 472, cy: 180, r: 7, fill: '#fff', stroke: LINE, 'stroke-width': 2 }));
        g.append(el('text', { x: 498, y: 185, 'font-size': 13.5, fill: MUTED }, 'No canary running'));
      } else {
        const failing = env.checks && env.checks.rows.find((r) => r.state === 'fail');
        g.append(terminal('canary', cSide, b.canary, {
          set: stopped ? null : env.canary.weight, stopped, stableVersion: b.stable, measured, label,
          why: failing ? `${failing.label} ${failing.reading}${failing.need ? ', needs ' + failing.need.replace('at least ', '') : ''}` : '',
        }));
      }
      mapLayer.replaceChildren(g);
      map.setAttribute('aria-label', measured
        ? `Route map: the gateway takes ${rateText(t.total)}; ${pct(fraction(sSide))} go to ${b.stable}, stable, and ${pct(fraction(cSide))} to ${b.canary}, canary.`
        : `Route map: ${label}.`);
      self.rates = { stable: measured && fraction(sSide) > 0 ? sSide.rate : 0, canary: measured && !finished && !stopped && fraction(cSide) > 0 ? cSide.rate : 0 };
      self.failure = { stable: sSide.success == null ? 0 : 1 - sSide.success, canary: cSide.success == null ? 0 : 1 - cSide.success };
    }

    function drawHead() {
      const b = self.env.band;
      const meta = b.outcome === 'finished' ? `All traffic on ${b.canary} · rollout finished`
        : b.outcome === 'stopped' ? `Canary of ${b.canary} stopped · all traffic back on ${b.stable}`
          : !self.env.canary.weight ? `Canary of ${b.canary} · starting` : `Canary of ${b.canary} · ${self.env.canary.weight}% set`;
      head.replaceChildren(html('span', { class: 'label' }, self.env.name), html('h3', {}, 'Live traffic ', html('span', { class: 'band-app' }, 'to ' + appName)),
        html('span', { class: 'when' }, meta));
    }

    function drawChart() {
      chartBox.hidden = !SETTINGS.history;
      if (!SETTINGS.history) return;
      const traffic = matchingTraffic();
      const d = traffic && traffic.checked && traffic.detail;
      const b = self.env.band;
      const colour = CANARY;
      const W = { x0: 50, x1: 735, y0: 22, y1: 122, check: 146 };
      const from = d ? d.from : 0;
      const to = d ? Math.max(d.to, d.from + 120000) : 1;
      const X = (t) => W.x0 + ((W.x1 - W.x0) * (t - from)) / (to - from);
      const Y = (f) => W.y1 - (W.y1 - W.y0) * f;
      const g = el('g');
      for (const f of [0, 0.5, 1]) {
        g.append(el('line', { x1: W.x0, x2: W.x1, y1: Y(f), y2: Y(f), stroke: f === 0 ? LINE : RULE, 'stroke-width': 1 }));
        g.append(el('text', { x: W.x0 - 8, y: Y(f) + 4, 'text-anchor': 'end', 'font-size': 11, class: 'm', fill: FAINT }, f * 100 + '%'));
      }
      if (d) {
        const tickEvery = [60, 120, 300].find((s) => (to - from) / 1000 / s <= 8) * 1000 || 300000;
        for (let t = Math.ceil(from / tickEvery) * tickEvery; t <= to; t += tickEvery) {
          g.append(el('text', { x: X(t), y: W.check + 20, 'text-anchor': 'middle', 'font-size': 11, class: 'm', fill: FAINT }, minuteFmt.format(new Date(t))));
        }
        const pts = d.history.map((p) => [X(p.t), Y(p.share)]);
        if (pts.length > 1) {
          const line = pts.map((q) => q.map((n) => n.toFixed(1)).join(',')).join(' ');
          g.append(el('polygon', { points: `${line} ${pts[pts.length - 1][0].toFixed(1)},${Y(0)} ${pts[0][0].toFixed(1)},${Y(0)}`, fill: colour, 'fill-opacity': 0.14 }));
          g.append(el('polyline', { points: line, fill: 'none', stroke: colour, 'stroke-width': 2, 'stroke-linejoin': 'round' }));
        }
        if (SETTINGS.setWeight && d.set.length) {
          const path = [];
          let prev = 0;
          path.push([X(from), Y(0)]);
          for (const s of d.set) {
            path.push([X(s.t), Y(prev)], [X(s.t), Y(s.share)]);
            prev = s.share;
          }
          path.push([X(Math.min(to, Date.now())), Y(prev)]);
          g.append(el('polyline', { points: points(path), fill: 'none', stroke: INK, 'stroke-width': 1.5, 'stroke-dasharray': '4 4' }));
          for (const s of d.set) {
            if (s.share > 0 && s.share < 1) g.append(el('text', { x: X(s.t) + 4, y: Y(s.share) - 6, 'font-size': 11, class: 'm', fill: MUTED }, Math.round(s.share * 100) + '%'));
          }
        }
        for (const c of d.checks) {
          g.append(el('text', { x: X(c.t), y: W.check + 4, 'text-anchor': 'middle', 'font-size': 12, 'font-weight': 700, fill: c.pass ? GREEN : RED }, c.pass ? '✓' : '✕'));
        }
        g.append(el('text', { x: W.x0, y: W.check + 4, 'text-anchor': 'end', dx: -8, 'font-size': 11, class: 'm', fill: FAINT }, 'checks'));
        if (b.outcome === 'stopped' && b.endedAt) {
          const ax = X(new Date(b.endedAt).getTime());
          if (ax >= W.x0 && ax <= W.x1) {
            g.append(el('line', { x1: ax, x2: ax, y1: W.y0, y2: W.y1, stroke: RED, 'stroke-width': 1.5 }));
            g.append(el('text', { x: ax + 6, y: W.y0 + 10, 'font-size': 12, 'font-weight': 600, fill: RED }, 'Rolled back'));
          }
        }
      }
      const chart = el('svg', { class: 'chart', viewBox: '0 0 750 176', width: '100%', role: 'img',
        'aria-label': `Share of requests to ${b.canary} over time, measured at the gateway${SETTINGS.setWeight ? ' against the weight the rollout set' : ''}.` }, g);
      const keys = html('span', { class: 'keys' },
        html('span', { class: 'key' }, html('i', { class: 'swatch' }), 'measured'),
        SETTINGS.setWeight ? html('span', { class: 'key' }, html('i', { class: 'dash' }), 'set') : null);
      chartBox.replaceChildren(html('div', { class: 'section-head' }, html('h4', {}, `Share of requests to ${b.canary}`), keys), chart,
        ...(d ? d.errors.filter((e) => e.startsWith('History')).map((e) => html('p', { class: 'sub' }, e)) : []));
    }

    function drawRecent() {
      recentBox.hidden = !SETTINGS.recentRequests;
      if (!SETTINGS.recentRequests) return;
      const traffic = matchingTraffic();
      const d = traffic && traffic.checked && traffic.detail;
      const b = self.env.band;
      const rows = d ? d.recent : [];
      const list = html('ul', { class: 'requests' }, rows.map((r) => html('li', {},
        html('span', { class: 't' }, clockFmt.format(new Date(r.time))),
        html('span', {}, `${r.method} ${r.path}`),
        html('span', { class: 'code' + (r.status >= 500 || r.status === 0 ? ' bad' : '') }, String(r.status)),
        html('span', { class: 'ms' }, r.durationMs + ' ms'),
        html('span', { class: 'v' }, html('i', { class: r.role }), r.role === 'canary' ? b.canary : b.stable))));
      const none = !rows.length ? html('p', { class: 'sub' }, d ? 'No requests in the last few minutes.' : 'Waiting for the gateway…') : null;
      recentBox.replaceChildren(html('div', { class: 'section-head' }, html('h4', {}, 'Recent requests'), html('span', { class: 'meta' }, 'from the gateway’s access log')),
        list, ...(none ? [none] : []), ...(d ? d.errors.filter((e) => e.startsWith('Recent')).map((e) => html('p', { class: 'sub' }, e)) : []));
    }

    self.update = (env, traffic) => {
      const previous = self.env && self.env.band;
      if (previous && (previous.routeKey !== env.band.routeKey || previous.outcome !== env.band.outcome || previous.stable !== env.band.stable || previous.canary !== env.band.canary)) {
        dotsLayer.replaceChildren();
        self.dots = [];
        self.acc = { stable: 0, canary: 0 };
      }
      self.env = env;
      if (traffic !== undefined) self.traffic = traffic;
      drawHead();
      drawMap();
      drawChart();
      drawRecent();
    };

    // Called every animation frame while the tab is visible.
    self.tick = (dt) => {
      if (reducedMotion.matches) {
        if (self.dots.length) { dotsLayer.replaceChildren(); self.dots = []; }
        return;
      }
      const totalRate = (self.rates.stable + self.rates.canary) * SETTINGS.dotsPerRequest;
      const scale = totalRate > MAX_DOTS_PER_SECOND ? MAX_DOTS_PER_SECOND / totalRate : 1;
      for (const role of ['stable', 'canary']) {
        const rate = self.rates[role] * SETTINGS.dotsPerRequest * scale;
        self.acc[role] += dt * rate;
        while (self.acc[role] >= 1) {
          self.acc[role] -= 1;
          const failed = Math.random() < self.failure[role];
          const c = el('circle', { r: 2.8, fill: failed ? RED : '#fff', stroke: failed ? '#fff' : INK, 'stroke-width': failed ? 1.2 : 0.7 });
          dotsLayer.append(c);
          self.dots.push({ el: c, role, age: -Math.random() * dt, life: TRAVEL_S * (0.92 + Math.random() * 0.16), failed });
        }
      }
      for (let i = self.dots.length - 1; i >= 0; i--) {
        const d = self.dots[i];
        d.age += dt;
        if (d.cross) {
          d.el.setAttribute('opacity', Math.max(0, 1 - d.age / d.life).toFixed(2));
          if (d.age >= d.life) { d.el.remove(); self.dots.splice(i, 1); }
          continue;
        }
        const f = d.age / d.life;
        if (f >= 1) {
          if (d.failed) {
            // A failed request ends in a cross, so a bad canary reads at a glance.
            const [x, y] = END[d.role];
            const t = el('text', { x: x + 16, y: y + 4, 'font-size': 13, 'font-weight': 700, fill: RED }, '✕');
            dotsLayer.append(t);
            self.dots.push({ el: t, cross: true, age: 0, life: 0.7 });
          }
          d.el.remove();
          self.dots.splice(i, 1);
          continue;
        }
        const [x, y] = along(LANES[d.role], Math.max(0, f) * lengths[d.role]);
        d.el.setAttribute('cx', x.toFixed(1));
        d.el.setAttribute('cy', y.toFixed(1));
      }
    };
    return self;
  }

  // One animation loop serves every band. It stops while the tab is hidden,
  // and a clamped step means returning to the tab does not release a burst.
  const bands = new Set();
  let last = 0;
  function frame(now) {
    requestAnimationFrame(frame);
    if (document.hidden) { last = 0; return; }
    const dt = last ? Math.min(0.1, (now - last) / 1000) : 0;
    last = now;
    bands.forEach((b) => b.tick(dt));
  }
  requestAnimationFrame(frame);

  window.TrafficBand = { create: band, bands, settings: SETTINGS };
})();
