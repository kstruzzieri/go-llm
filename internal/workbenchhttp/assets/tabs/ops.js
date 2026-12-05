// Thin Tab 1 (Ops) DOM renderer over GET /api/v1/ops/board ({ snapshot, display }).
// All honesty formatting rules come pre-computed from Go (opsview.BuildBoardDisplay);
// this module only projects them into safe DOM nodes with focus-preserving reconciliation.

import {
  el,
  svgEl,
  setTextIfChanged,
  setClassIfChanged,
  formatAgeMs,
  reconcileKeyed,
} from "../dom.js";

// Composite key prevents collisions when provider names contain ":".
export function modelCompositeKey(m) {
  return JSON.stringify([
    Boolean(m.configured),
    String(m.provider || ""),
    String(m.backend_model || ""),
  ]);
}

function stateBadgeClass(state, stale) {
  if (stale) {
    return "badge badge-warn";
  }
  switch (state) {
    case "loaded":
    case "ok":
      return "badge badge-ok";
    case "loading":
    case "unloading":
    case "unknown":
      return "badge badge-warn";
    case "unreachable":
      return "badge badge-err";
    default:
      return "badge";
  }
}

function attentionItemClass(severity) {
  switch (severity) {
    case "critical":
      return "attention-item sev-critical";
    case "serious":
      return "attention-item sev-serious";
    case "warning":
      return "attention-item sev-warning";
    default:
      return "attention-item";
  }
}

function renderLoadsSVG(loads) {
  const transitions = Array.isArray(loads.transitions) ? loads.transitions : [];
  const count = transitions.length;
  const svg = svgEl(
    "svg",
    {
      class: "loads-timeline",
      viewBox: "0 0 240 22",
      role: "img",
      preserveAspectRatio: "none",
    },
    svgEl(
      "title",
      {},
      count > 0
        ? `Observed loads timeline: ${loads.count} loads, ${count} recorded transitions`
        : `Observed loads timeline: ${loads.count} observed loads, no transitions yet`
    ),
    svgEl("line", { class: "loads-axis", x1: "8", y1: "11", x2: "232", y2: "11" })
  );

  if (count === 0) {
    return svg;
  }

  const parsed = transitions.map((t) => ({
    to: String(t.to || ""),
    at: String(t.at || ""),
    ms: Date.parse(t.at),
  }));
  const validTimes = parsed.filter((p) => Number.isFinite(p.ms)).map((p) => p.ms);
  const minT = validTimes.length > 0 ? Math.min(...validTimes) : 0;
  const maxT = validTimes.length > 0 ? Math.max(...validTimes) : 0;
  const span = maxT - minT;

  for (let i = 0; i < parsed.length; i++) {
    const p = parsed[i];
    let ratio = count === 1 ? 0.5 : i / (count - 1);
    if (span > 0 && Number.isFinite(p.ms)) {
      ratio = (p.ms - minT) / span;
    }
    const cx = (12 + ratio * 216).toFixed(1);
    let cls = "loads-dot-other";
    if (p.to === "loaded") {
      cls = "loads-dot-loaded";
    } else if (p.to === "loading" || p.to === "unloading") {
      cls = "loads-dot-loading";
    }
    svg.appendChild(
      svgEl(
        "circle",
        { class: cls, cx, cy: "11", r: "4" },
        svgEl("title", {}, `${p.to} at ${p.at}`)
      )
    );
  }
  return svg;
}

export function createOpsTab() {
  const selectedWindows = new Map();
  const root = el("div", { className: "ops-view" });

  // 1. Attention section
  const attentionList = el("ul", { className: "attention-list", attrs: { role: "list" } });
  const attentionEmpty = el("p", { className: "empty-state", text: "No active attention items." });
  const attentionSection = el(
    "section",
    { className: "ops-section" },
    el("h2", { className: "section-heading", text: "Attention" }),
    attentionEmpty,
    attentionList
  );

  // 2. Backends section
  const backendGrid = el("div", { className: "backend-grid" });
  const backendEmpty = el("p", { className: "empty-state", text: "No backends configured." });
  const backendSection = el(
    "section",
    { className: "ops-section" },
    el("h2", { className: "section-heading", text: "Backends" }),
    backendEmpty,
    backendGrid
  );

  // 3. Models section
  const modelGrid = el("div", { className: "model-grid" });
  const modelEmpty = el("p", { className: "empty-state", text: "No models configured or observed." });
  const modelSection = el(
    "section",
    { className: "ops-section" },
    el("h2", { className: "section-heading", text: "Models" }),
    modelEmpty,
    modelGrid
  );

  root.append(attentionSection, backendSection, modelSection);

  function createAttentionNode() {
    const sevBadge = el("span", { className: "badge" });
    const subject = el("span", { className: "attention-subject" });
    const text = el("span", { className: "attention-text" });
    const li = el("li", { className: "attention-item" }, sevBadge, subject, text);
    li._refs = { sevBadge, subject, text };
    return li;
  }

  function updateAttentionNode(li, item) {
    const { sevBadge, subject, text } = li._refs;
    setClassIfChanged(li, attentionItemClass(item.severity));
    setTextIfChanged(sevBadge, item.severity);
    setTextIfChanged(subject, item.subject);
    setTextIfChanged(text, item.text);
  }

  function createBackendNode() {
    const name = el("h3", { className: "backend-name" });
    const stateBadge = el("span", { className: "badge" });
    const header = el("div", { className: "backend-header" }, name, stateBadge);
    const endpoint = el("p", { className: "backend-endpoint" });
    const summary = el("p", { className: "backend-summary" });
    const meta = el("p", { className: "backend-meta" });
    const card = el("article", { className: "backend-card" }, header, endpoint, summary, meta);
    card._refs = { name, stateBadge, endpoint, summary, meta };
    return card;
  }

  function updateBackendNode(card, pair) {
    const { backend: b, display: bd } = pair;
    const { name, stateBadge, endpoint, summary, meta } = card._refs;
    setTextIfChanged(name, b.id);
    setClassIfChanged(stateBadge, stateBadgeClass(b.reachability.state, b.reachability.stale));
    setTextIfChanged(stateBadge, `${b.hosting} · ${b.reachability.state}`);
    if (b.endpoint) {
      endpoint.hidden = false;
      setTextIfChanged(endpoint, b.endpoint);
    } else {
      endpoint.hidden = true;
    }
    setTextIfChanged(summary, bd.summary);

    if (bd.checked_age_ms !== null && bd.checked_age_ms !== undefined) {
      meta.hidden = false;
      meta.dataset.ageBaseMs = String(bd.checked_age_ms);
      meta.dataset.agePrefix = "checked ";
      meta.dataset.ageSuffix = bd.retry_text ? ` ago · ${bd.retry_text}` : " ago";
      setTextIfChanged(
        meta,
        `${meta.dataset.agePrefix}${formatAgeMs(bd.checked_age_ms)}${meta.dataset.ageSuffix}`
      );
    } else if (bd.retry_text) {
      meta.hidden = false;
      delete meta.dataset.ageBaseMs;
      setTextIfChanged(meta, bd.retry_text);
    } else {
      meta.hidden = true;
      delete meta.dataset.ageBaseMs;
    }
  }

  function applyStatsWindow(card) {
    const refs = card._refs;
    const md = card._latestDisplay;
    if (!md || !Array.isArray(md.stats) || md.stats.length === 0) {
      refs.statsBlock.hidden = true;
      return;
    }
    refs.statsBlock.hidden = false;

    const key = card.dataset.key;
    let chosen = selectedWindows.get(key) || "1h";
    let win = md.stats.find((s) => s.window === chosen) || md.stats[0];
    chosen = win.window;
    selectedWindows.set(key, chosen);

    for (const [wName, btn] of Object.entries(refs.winButtons)) {
      const hasWin = md.stats.some((s) => s.window === wName);
      btn.hidden = !hasWin;
      btn.setAttribute("aria-pressed", wName === chosen ? "true" : "false");
    }

    setTextIfChanged(refs.statsSummary, win.summary);
    setTextIfChanged(refs.statCalls, win.calls_text);
    setTextIfChanged(refs.statErrors, win.errors_text);
    setTextIfChanged(refs.statPromptProc, win.prompt_processed_text);
    setTextIfChanged(refs.statPromptUsage, win.prompt_usage_text);
    setTextIfChanged(refs.statOutput, win.output_tokens_text);
    setTextIfChanged(refs.statPrefill, win.prefill_tps_text);
    setTextIfChanged(refs.statDecode, win.decode_tps_text);
    setTextIfChanged(refs.statDuration, win.duration_text);
    setTextIfChanged(refs.statCoverage, win.coverage_text);
  }

  function createModelNode(_pair, key) {
    const title = el("h3", { className: "model-title" });
    const cfgBadge = el("span", { className: "badge" });
    const header = el("div", { className: "model-header" }, title, cfgBadge);

    const resBadge = el("span", { className: "badge" });
    const resDetail = el("span", { className: "fact-detail" });
    const resAge = el("span", { className: "fact-age" });
    const resRow = el("div", { className: "fact-row" }, resBadge, resDetail, resAge);

    const actBadge = el("span", { className: "badge" });
    const actDetail = el("span", { className: "fact-detail" });
    const actAge = el("span", { className: "fact-age" });
    const actRow = el("div", { className: "fact-row" }, actBadge, actDetail, actAge);

    const usedByBox = el("div", { className: "used-by-list" });

    const facts = el(
      "dl",
      { className: "model-facts" },
      el("dt", { text: "Residency" }),
      el("dd", {}, resRow),
      el("dt", { text: "Activity" }),
      el("dd", {}, actRow),
      el("dt", { text: "Used by" }),
      el("dd", {}, usedByBox)
    );

    const card = el("article", { className: "model-card" });
    card.dataset.key = key;

    const btn15m = el("button", {
      className: "window-btn",
      text: "15m",
      attrs: { type: "button", "aria-pressed": "false" },
      events: {
        click: () => {
          selectedWindows.set(card.dataset.key, "15m");
          applyStatsWindow(card);
        },
      },
    });
    const btn1h = el("button", {
      className: "window-btn",
      text: "1h",
      attrs: { type: "button", "aria-pressed": "true" },
      events: {
        click: () => {
          selectedWindows.set(card.dataset.key, "1h");
          applyStatsWindow(card);
        },
      },
    });
    const toggleGroup = el(
      "div",
      { className: "window-toggle", attrs: { role: "group", "aria-label": "Statistics window" } },
      btn15m,
      btn1h
    );
    const statsHeader = el(
      "div",
      { className: "stats-header" },
      el("span", { className: "stats-label", text: "Retained history" }),
      toggleGroup
    );
    const statsSummary = el("p", { className: "stats-summary" });

    const statCalls = el("dd");
    const statErrors = el("dd");
    const statPromptProc = el("dd");
    const statPromptUsage = el("dd");
    const statOutput = el("dd");
    const statPrefill = el("dd");
    const statDecode = el("dd");
    const statDuration = el("dd");
    const statCoverage = el("dd");

    const statsBreakdown = el(
      "dl",
      { className: "stats-breakdown" },
      el("dt", { text: "Calls" }),
      statCalls,
      el("dt", { text: "Errors" }),
      statErrors,
      el("dt", { text: "Prompt (timings)" }),
      statPromptProc,
      el("dt", { text: "Prompt (usage)" }),
      statPromptUsage,
      el("dt", { text: "Output tokens" }),
      statOutput,
      el("dt", { text: "Prefill TPS" }),
      statPrefill,
      el("dt", { text: "Decode TPS" }),
      statDecode,
      el("dt", { text: "Duration" }),
      statDuration,
      el("dt", { text: "Coverage" }),
      statCoverage
    );
    const statsDetails = el(
      "details",
      { className: "stats-details" },
      el("summary", { text: "Window breakdown" }),
      statsBreakdown
    );
    const statsBlock = el("div", { className: "stats-block" }, statsHeader, statsSummary, statsDetails);

    const loadsSummary = el("p", { className: "loads-summary" });
    const loadsChartHost = el("div", { className: "loads-chart-host" });
    const loadsBlock = el("div", { className: "loads-block" }, loadsSummary, loadsChartHost);

    card.append(header, facts, statsBlock, loadsBlock);
    card._refs = {
      title,
      cfgBadge,
      resBadge,
      resDetail,
      resAge,
      actBadge,
      actDetail,
      actAge,
      usedByBox,
      statsBlock,
      winButtons: { "15m": btn15m, "1h": btn1h },
      statsSummary,
      statCalls,
      statErrors,
      statPromptProc,
      statPromptUsage,
      statOutput,
      statPrefill,
      statDecode,
      statDuration,
      statCoverage,
      loadsBlock,
      loadsSummary,
      loadsChartHost,
      lastLoadsKey: "",
    };
    return card;
  }

  function updateAgeSpan(span, ageMs) {
    if (ageMs === null || ageMs === undefined) {
      span.hidden = true;
      delete span.dataset.ageBaseMs;
      setTextIfChanged(span, "");
      return;
    }
    span.hidden = false;
    span.dataset.ageBaseMs = String(ageMs);
    span.dataset.agePrefix = "(";
    span.dataset.ageSuffix = ")";
    setTextIfChanged(span, `(${formatAgeMs(ageMs)})`);
  }

  function updateModelNode(card, pair) {
    const { model: m, display: md } = pair;
    const refs = card._refs;
    card._latestDisplay = md;

    setTextIfChanged(refs.title, m.id);
    setTextIfChanged(refs.cfgBadge, m.configured ? "configured" : "backend-only");

    setClassIfChanged(refs.resBadge, stateBadgeClass(md.residency.state, md.residency.stale));
    setTextIfChanged(refs.resBadge, md.residency.state);
    setTextIfChanged(refs.resDetail, md.residency.detail);
    updateAgeSpan(refs.resAge, md.residency.age_ms);

    setClassIfChanged(refs.actBadge, stateBadgeClass(md.activity.state, md.activity.stale));
    setTextIfChanged(refs.actBadge, md.activity.state);
    setTextIfChanged(refs.actDetail, md.activity.detail);
    updateAgeSpan(refs.actAge, md.activity.age_ms);

    // Used-by pills
    const pills = [];
    if (m.configured && Array.isArray(m.used_by) && m.used_by.length > 0) {
      for (const u of m.used_by) {
        const label = u.is_fallback ? `${u.use_case} (fallback)` : u.use_case;
        pills.push(el("span", { className: "used-by-pill", text: label }));
      }
    } else {
      pills.push(el("span", { className: "fact-detail", text: md.used_by_text }));
    }
    const usedBySig = JSON.stringify(pills.map((p) => [p.className, p.textContent]));
    if (refs.lastUsedBySig !== usedBySig) {
      refs.lastUsedBySig = usedBySig;
      refs.usedByBox.replaceChildren(...pills);
    }

    // Stats (preserves active 15m/1h selection and open <details>)
    applyStatsWindow(card);

    // Observed loads & inline SVG timeline
    if (m.loads) {
      refs.loadsBlock.hidden = false;
      setTextIfChanged(refs.loadsSummary, md.loads_text);
      const loadsSig = JSON.stringify([m.loads.count, m.loads.gaps, m.loads.transitions || []]);
      if (refs.lastLoadsKey !== loadsSig) {
        refs.lastLoadsKey = loadsSig;
        refs.loadsChartHost.replaceChildren(renderLoadsSVG(m.loads));
      }
    } else {
      refs.loadsBlock.hidden = true;
      refs.lastLoadsKey = "";
    }
  }

  function render(board) {
    const snap = board.snapshot;
    const disp = board.display;

    // 1. Attention strip
    const attns = Array.isArray(snap.attention) ? snap.attention : [];
    attentionEmpty.hidden = attns.length > 0;
    attentionList.hidden = attns.length === 0;
    reconcileKeyed(
      attentionList,
      attns,
      (a, idx) => JSON.stringify([a.severity, a.reason, a.subject, a.text, idx]),
      createAttentionNode,
      updateAttentionNode
    );

    // 2. Backend strip
    const backends = Array.isArray(snap.backends) ? snap.backends : [];
    const backendDisplays = Array.isArray(disp.backends) ? disp.backends : [];
    const backendPairs = backends.map((b, i) => ({
      backend: b,
      display: backendDisplays[i] || { summary: "", retry_text: "", checked_age_ms: null },
    }));
    backendEmpty.hidden = backendPairs.length > 0;
    backendGrid.hidden = backendPairs.length === 0;
    reconcileKeyed(
      backendGrid,
      backendPairs,
      (p) => p.backend.id,
      createBackendNode,
      updateBackendNode
    );

    // 3. Model cards (composite key: configured, provider, backend_model)
    const models = Array.isArray(snap.models) ? snap.models : [];
    const modelDisplays = Array.isArray(disp.models) ? disp.models : [];
    const modelPairs = models.map((m, i) => ({
      model: m,
      display: modelDisplays[i] || {
        residency: { state: "unknown", detail: "", age_ms: null, stale: false },
        activity: { state: "unknown", detail: "", age_ms: null, stale: false },
        used_by_text: "-",
        loads_text: "-",
        stats: [],
      },
    }));
    modelEmpty.hidden = modelPairs.length > 0;
    modelGrid.hidden = modelPairs.length === 0;
    reconcileKeyed(
      modelGrid,
      modelPairs,
      (p) => modelCompositeKey(p.model),
      createModelNode,
      updateModelNode
    );
  }

  return { root, render };
}
