// Thin Tab 1 (Ops) DOM renderer over GET /api/v1/ops/board ({ snapshot, display }).
// All honesty formatting rules, latency-split gating (n >= 5), timeline alignment,
// and deterministic finding text come pre-computed from Go (opsview.BuildBoardDisplay).
// Static structure (including accessible .term-help tooltips) is created once so 2s
// live polling never disrupts focus, open popovers, or filter input cursor state.

import {
  el,
  svgEl,
  setTextIfChanged,
  setClassIfChanged,
  formatAgeMs,
  reconcileKeyed,
  helpTerm,
  buildHashRoute,
} from "../dom.js";

// Composite key prevents collisions when provider names contain ":".
export function modelCompositeKey(m) {
  return JSON.stringify([
    Boolean(m.configured),
    String(m.provider || ""),
    String(m.backend_model || ""),
  ]);
}

function toneClass(tone) {
  if (tone === "ok") {
    return "st-ok";
  }
  if (tone === "warn") {
    return "st-warn";
  }
  if (tone === "err") {
    return "st-err";
  }
  return "st-muted";
}

function residencyTone(residency) {
  if (!residency) {
    return "muted";
  }
  if (residency.stale) {
    return "warn";
  }
  switch (residency.state) {
    case "loaded":
      return "ok";
    case "loading":
    case "unloading":
      return "warn";
    case "unknown":
      return residency.detail && residency.detail.includes("no response") ? "err" : "warn";
    default:
      return "muted";
  }
}

function residencyLabel(state) {
  switch (state) {
    case "loaded":
      return "Loaded";
    case "loading":
      return "Loading";
    case "unloading":
      return "Unloading";
    case "unloaded":
      return "Unloaded";
    case "not_observed":
      return "Not observed";
    default:
      return "Unknown";
  }
}

function attentionRowClass(severity) {
  switch (severity) {
    case "critical":
      return "attention-row critical";
    case "serious":
      return "attention-row serious";
    case "warning":
      return "attention-row warning";
    default:
      return "attention-row";
  }
}

function escapeMDText(val) {
  return String(val ?? "-")
    .replaceAll("\r", " ")
    .replaceAll("\n", " ");
}

function escapeMDCell(val) {
  return escapeMDText(val).replaceAll("|", "\\|");
}

function escapeMDCode(val) {
  const safe = escapeMDCell(val);
  let maxRun = 0;
  for (const m of safe.matchAll(/`+/g)) {
    if (m[0].length > maxRun) {
      maxRun = m[0].length;
    }
  }
  const fence = "`".repeat(maxRun + 1);
  const pad =
    safe.startsWith("`") ||
    safe.endsWith("`") ||
    (safe.startsWith(" ") && safe.endsWith(" "))
      ? " "
      : "";
  return `${fence}${pad}${safe}${pad}${fence}`;
}

function formatHHMM(iso) {
  if (!iso) {
    return "";
  }
  const ms = Date.parse(iso);
  if (!Number.isFinite(ms)) {
    return String(iso).slice(11, 16) || String(iso);
  }
  const d = new Date(ms);
  const hh = String(d.getUTCHours()).padStart(2, "0");
  const mm = String(d.getUTCMinutes()).padStart(2, "0");
  return `${hh}:${mm}`;
}

function renderSwapTimelineSvg(timeline, selectedKey, onSelect) {
  const lanes = Array.isArray(timeline?.lanes) ? timeline.lanes : [];
  if (lanes.length === 0) {
    return el("p", {
      className: "section-desc",
      text: "No local models observed yet. Remote endpoints are never included on the local swap timeline.",
    });
  }

  const w = 960;
  const rowH = 28;
  const padL = 220;
  const padR = 24;
  const padT = 10;
  const padB = 26;
  const h = padT + lanes.length * rowH + padB;
  const trackW = w - padL - padR;
  const xOf = (t) => padL + Math.max(0, Math.min(1, Number(t) || 0)) * trackW;

  const spanDesc = timeline.span_label ? ` over ${timeline.span_label}` : "";
  const svg = svgEl("svg", {
    class: "svg-frame",
    viewBox: `0 0 ${w} ${h}`,
    role: "img",
    "aria-label": `Shared multi-model residency and swap timeline${spanDesc}`,
  });

  const ticks = Array.isArray(timeline.ticks) ? timeline.ticks : [];
  for (const tk of ticks) {
    const pos = Number(tk.pos) || 0;
    const x = xOf(pos);
    svg.appendChild(
      svgEl("line", {
        x1: x.toFixed(1),
        y1: padT,
        x2: x.toFixed(1),
        y2: h - padB,
        stroke: "var(--border-subtle)",
        "stroke-width": 1,
      })
    );
    svg.appendChild(
      svgEl("text", {
        x: x.toFixed(1),
        y: h - 8,
        "text-anchor": pos <= 0.001 ? "start" : pos >= 0.999 ? "end" : "middle",
        fill: "var(--text-muted)",
        "font-size": 10.5,
        "font-family": "var(--font-mono)",
        text: tk.label || "",
      })
    );
  }

  lanes.forEach((lane, i) => {
    const y = padT + i * rowH;
    const midY = y + rowH / 2;
    const key = modelCompositeKey(lane);
    const isSel = key === selectedKey;

    const g = svgEl("g", { cursor: "pointer" });
    g.addEventListener("click", () => onSelect(key));

    if (isSel) {
      g.appendChild(
        svgEl("rect", {
          x: 0,
          y: y + 1,
          width: w,
          height: rowH - 2,
          rx: 4,
          fill: "var(--accent-bg)",
        })
      );
    }

    const rawLabel = String(lane.backend_model || lane.id || "");
    const labelText = rawLabel.length > 25 ? `${rawLabel.slice(0, 24)}…` : rawLabel;
    g.appendChild(
      svgEl("text", {
        x: 10,
        y: midY + 4,
        fill: isSel ? "var(--text)" : "var(--text-secondary)",
        "font-size": 11.5,
        "font-weight": isSel ? "600" : "400",
        "font-family": "var(--font-mono)",
        text: labelText,
      })
    );

    const segments = Array.isArray(lane.segments) ? lane.segments : [];
    for (const seg of segments) {
      const rawX = xOf(seg.from);
      const sw = Math.max(3, xOf(seg.to) - rawX);
      const sx = Math.min(rawX, w - padR - sw);
      const titleText = seg.note ? `${rawLabel}: ${seg.note}` : `${rawLabel}: ${seg.state}`;

      if (seg.state === "loaded") {
        g.appendChild(
          svgEl(
            "rect",
            {
              x: sx.toFixed(1),
              y: (midY - 6).toFixed(1),
              width: sw.toFixed(1),
              height: 12,
              rx: 2,
              fill: "var(--ok)",
            },
            svgEl("title", { text: titleText })
          )
        );
      } else if (seg.state === "loading" || seg.state === "unloading") {
        g.appendChild(
          svgEl(
            "rect",
            {
              x: sx.toFixed(1),
              y: (midY - 5).toFixed(1),
              width: sw.toFixed(1),
              height: 10,
              rx: 2,
              fill: "var(--warn)",
            },
            svgEl("title", { text: titleText })
          )
        );
      } else if (seg.state === "unloaded") {
        g.appendChild(
          svgEl(
            "line",
            {
              x1: sx.toFixed(1),
              y1: midY.toFixed(1),
              x2: (sx + sw).toFixed(1),
              y2: midY.toFixed(1),
              stroke: "var(--border)",
              "stroke-width": 2,
            },
            svgEl("title", { text: titleText })
          )
        );
      } else if (seg.state === "error") {
        g.appendChild(
          svgEl(
            "rect",
            {
              x: sx.toFixed(1),
              y: (midY - 5).toFixed(1),
              width: sw.toFixed(1),
              height: 10,
              rx: 2,
              fill: "var(--err-bg)",
              stroke: "var(--err)",
              "stroke-width": 1.2,
              "stroke-dasharray": "3 2",
            },
            svgEl("title", { text: titleText })
          )
        );
      } else {
        g.appendChild(
          svgEl(
            "rect",
            {
              x: sx.toFixed(1),
              y: (midY - 4).toFixed(1),
              width: sw.toFixed(1),
              height: 8,
              rx: 2,
              fill: "none",
              stroke: "var(--text-muted)",
              "stroke-width": 1,
              "stroke-dasharray": "4 3",
            },
            svgEl("title", { text: titleText })
          )
        );
      }
    }

    svg.appendChild(g);
  });

  return svg;
}

function renderLatencySplit(split) {
  if (!split) {
    return el("p", {
      className: "section-desc",
      text: "Unavailable — requires n ≥ 5 retained samples for both prefill and decode.",
    });
  }
  const prefillPct = Number(split.prefill_pct) || 0;
  const decodePct = Number(split.decode_pct) || 0;
  const w = 356;
  const h = 38;
  const preW = Math.round((prefillPct / 100) * (w - 4));
  const decW = Math.max(0, w - 4 - preW - 2);

  const svg = svgEl(
    "svg",
    {
      class: "svg-frame",
      viewBox: `0 0 ${w} ${h}`,
      role: "img",
      "aria-label": `Prefill ${prefillPct} percent, decode ${decodePct} percent`,
    },
    svgEl("rect", { x: 2, y: 4, width: preW, height: 12, rx: 2, fill: "var(--tool)" }),
    svgEl("rect", { x: 2 + preW + 2, y: 4, width: decW, height: 12, rx: 2, fill: "var(--accent)" }),
    svgEl("text", {
      x: 2,
      y: 31,
      fill: "var(--text-secondary)",
      "font-size": 11,
      "font-family": "var(--font-mono)",
      text: `Prefill ${prefillPct}%`,
    }),
    svgEl("text", {
      x: w - 2,
      y: 31,
      "text-anchor": "end",
      fill: "var(--text-secondary)",
      "font-size": 11,
      "font-family": "var(--font-mono)",
      text: `Decode ${decodePct}%`,
    })
  );

  return el("div", {}, svg, el("p", { className: "split-verdict", text: split.verdict || "" }));
}

function renderLoadsSvg(loads, loadsSummary, generatedAt) {
  const w = 356;
  const h = 44;
  const transitions = Array.isArray(loads?.transitions) ? loads.transitions : [];
  const svg = svgEl(
    "svg",
    {
      class: "svg-frame",
      viewBox: `0 0 ${w} ${h}`,
      role: "img",
      "aria-label": loadsSummary || `Observed loads: ${loads?.count ?? 0}`,
    },
    svgEl("line", { x1: 8, y1: 22, x2: w - 8, y2: 22, stroke: "var(--border)", "stroke-width": 1.5 }),
    svgEl("text", {
      x: 8,
      y: 39,
      fill: "var(--text-muted)",
      "font-size": 10.5,
      "font-family": "var(--font-mono)",
      text: "start",
    }),
    svgEl("text", {
      x: w - 8,
      y: 39,
      "text-anchor": "end",
      fill: "var(--text-muted)",
      "font-size": 10.5,
      "font-family": "var(--font-mono)",
      text: "now",
    })
  );

  if (transitions.length === 0) {
    return svg;
  }

  const startMs = Date.parse(loads.since || "");
  const endMs = Date.parse(generatedAt || "");
  const parsed = transitions.map((t) => ({
    to: String(t.to || ""),
    at: String(t.at || ""),
    ms: Date.parse(t.at || ""),
  }));
  const validMs = parsed.filter((p) => Number.isFinite(p.ms)).map((p) => p.ms);
  const minT = Number.isFinite(startMs) ? startMs : validMs.length > 0 ? Math.min(...validMs) : 0;
  const maxT = Number.isFinite(endMs) ? endMs : validMs.length > 0 ? Math.max(...validMs) : 0;
  const span = maxT - minT;

  for (let i = 0; i < parsed.length; i++) {
    const p = parsed[i];
    let ratio = parsed.length === 1 ? 0.5 : i / (parsed.length - 1);
    if (span > 0 && Number.isFinite(p.ms)) {
      ratio = Math.max(0, Math.min(1, (p.ms - minT) / span));
    }
    const x = 12 + ratio * (w - 24);
    const stroke =
      p.to === "loaded"
        ? "var(--accent)"
        : p.to === "loading" || p.to === "unloading"
          ? "var(--warn)"
          : "var(--text-muted)";
    svg.appendChild(
      svgEl(
        "line",
        {
          x1: x.toFixed(1),
          y1: 11,
          x2: x.toFixed(1),
          y2: 27,
          stroke,
          "stroke-width": 2,
        },
        svgEl("title", { text: `${p.to} at ${p.at}` })
      )
    );
    if (parsed.length <= 6) {
      svg.appendChild(
        svgEl("text", {
          x: x.toFixed(1),
          y: 9,
          "text-anchor": "middle",
          fill: "var(--text-secondary)",
          "font-size": 10,
          "font-family": "var(--font-mono)",
          text: formatHHMM(p.at),
        })
      );
    }
  }

  return svg;
}

export function createOpsTab({ onShareReport = null, onAnnounce = null, onNavigate = null } = {}) {
  const root = el("div", { className: "ops-view" });

  let latestBoard = null;
  let selectedWindow = "1h";
  let filterText = "";
  let showBackendOnly = true;
  let selectedModelKey = null;
  let pendingRoute = null;
  let visiblePairs = [];
  let lastTimelineSig = "";
  let lastSplitSig = "";
  let lastLoadsSig = "";
  let lastUsedBySig = "";

  // 1. Attention strip (hidden when empty)
  const attentionList = el("div", {
    className: "attention-list",
    attrs: { role: "region", "aria-label": "Attention items" },
  });
  attentionList.hidden = true;

  // 2. Local backends table
  const backendTbody = el("tbody");
  const backendEmptyRow = el(
    "tr",
    {},
    el("td", { className: "muted", attrs: { colspan: "5" }, text: "No backends configured." })
  );
  backendTbody.appendChild(backendEmptyRow);

  const backendSection = el(
    "section",
    { className: "section" },
    el(
      "div",
      { className: "section-head" },
      el("h1", { text: "Local backends" }),
      el("p", {
        className: "section-desc",
        text: "Loopback providers observed via load-safe REST reads only. Remote endpoints are never contacted.",
      })
    ),
    el(
      "div",
      { className: "surface-box" },
      el(
        "div",
        { className: "table-wrap", attrs: { tabindex: "0", role: "region", "aria-label": "Backends" } },
        el(
          "table",
          { className: "data-table stackable" },
          el(
            "thead",
            {},
            el(
              "tr",
              {},
              el("th", { text: "Provider" }),
              el("th", { text: "Endpoint" }),
              el("th", { text: "Runtime" }),
              el("th", {}, helpTerm("Reachability", "reachability")),
              el("th", { text: "Observation" })
            )
          ),
          backendTbody
        )
      )
    )
  );

  // 3. Shared Multi-Model Residency & Swap Timeline + Deterministic Finding bar
  const timelineSpanNote = el("span", { className: "muted" });
  const findingLead = el("span", { className: "insight-lead", text: "Finding:" });
  const findingText = el("span", {
    className: "secondary",
    text: "Waiting for initial observations from configured local backends.",
  });
  const shareReportBtn = el("button", {
    className: "ghost-btn",
    text: "Share report (.md)",
    attrs: {
      type: "button",
      title: "Preview, copy, or download a redacted Markdown summary for GitHub issues or PRs",
    },
    events: {
      click: () => {
        if (typeof onShareReport === "function") {
          onShareReport();
        }
      },
    },
  });
  const findingBar = el(
    "div",
    { className: "insight-bar", attrs: { role: "note" } },
    el("div", {}, findingLead, findingText),
    el("div", { className: "insight-actions" }, shareReportBtn)
  );

  const timelineHost = el("div", { className: "timeline-host" });
  const legendErrorItem = el(
    "span",
    { className: "swatch-item" },
    el("span", { className: "swatch err" }),
    "Unreachable (degraded to unknown)"
  );
  legendErrorItem.hidden = true;

  const timelineSection = el(
    "section",
    { className: "section" },
    el(
      "div",
      { className: "section-head" },
      el("h2", {}, helpTerm("Residency & swap timeline", "swapTimeline"), " ", timelineSpanNote),
      el("p", {
        className: "section-desc",
        text: "All local models aligned on one clock so memory thrashing jumps out immediately.",
      })
    ),
    findingBar,
    el(
      "div",
      { className: "surface-box chart-panel" },
      timelineHost,
      el(
        "div",
        { className: "chart-legend" },
        el("span", { className: "swatch-item" }, el("span", { className: "swatch ok" }), "Observed loaded"),
        el(
          "span",
          { className: "swatch-item" },
          el("span", { className: "swatch muted" }),
          "Confirmed unloaded (canonical ID)"
        ),
        el(
          "span",
          { className: "swatch-item" },
          el("span", { className: "swatch dashed" }),
          "Unknown (absent from /api/ps or unconfirmed alias)"
        ),
        legendErrorItem
      )
    )
  );

  // 4. Models master-detail split
  const filterInput = el("input", {
    className: "search-input",
    attrs: {
      id: "ops-filter-input",
      type: "search",
      placeholder: "Filter models, providers, or roles…",
      "aria-label": "Filter models, providers, or roles",
    },
    events: {
      input: (e) => {
        filterText = e.target.value;
        rerenderModelsAndInspector();
      },
    },
  });

  const backendOnlyCheckbox = el("input", {
    attrs: { type: "checkbox", checked: true },
    events: {
      change: (e) => {
        showBackendOnly = Boolean(e.target.checked);
        rerenderModelsAndInspector();
      },
    },
  });
  const backendOnlyToggle = el(
    "label",
    { className: "check-label" },
    backendOnlyCheckbox,
    "Include backend-only models"
  );

  const btn15m = el("button", {
    text: "15m",
    attrs: { type: "button", "aria-pressed": "false" },
    events: { click: () => setWindow("15m") },
  });
  const btn1h = el("button", {
    text: "1h",
    attrs: { type: "button", "aria-pressed": "true" },
    events: { click: () => setWindow("1h") },
  });
  const winToggleGroup = el(
    "div",
    {
      className: "segmented window-toggle",
      attrs: { role: "group", "aria-label": "Statistics window" },
    },
    btn15m,
    btn1h
  );

  const [callsHeaderBtn, callsHeaderTip] = helpTerm("Calls (1h)", "calls");
  const modelTbody = el("tbody");
  const modelEmptyRow = el(
    "tr",
    {},
    el("td", { className: "muted", attrs: { colspan: "6" }, text: "No models configured or observed." })
  );

  const modelsTableBox = el(
    "div",
    { className: "surface-box" },
    el(
      "div",
      { className: "toolbar" },
      filterInput,
      el("div", { className: "toolbar-right" }, backendOnlyToggle, winToggleGroup)
    ),
    el(
      "div",
      { className: "table-wrap", attrs: { tabindex: "0", role: "region", "aria-label": "Models" } },
      el(
        "table",
        { className: "data-table stackable" },
        el(
          "thead",
          {},
          el(
            "tr",
            {},
            el("th", { text: "Model" }),
            el("th", {}, helpTerm("Residency", "residency")),
            el("th", {}, helpTerm("Roles", "roles")),
            el("th", { className: "num" }, callsHeaderBtn, callsHeaderTip),
            el("th", { className: "num" }, helpTerm("Decode p50", "decode")),
            el("th", { className: "num" }, helpTerm("Duration p50", "duration"))
          )
        ),
        modelTbody
      )
    )
  );

  // Right Inspector (created once so tooltips stay intact across 2s polls)
  const inspEmpty = el("p", {
    className: "muted",
    text: "Select a model row to inspect provenance, statistics, and observed loads.",
  });
  const inspTitle = el("h2", { className: "inspector-title" });
  const inspSub = el("span", { className: "sub-line" });
  const inspResTop = el("span");
  const inspResDetail = el("span");
  const inspResAge = el("span", { className: "mono muted" });
  const inspActDetail = el("span");
  const inspActAge = el("span", { className: "mono muted" });
  const inspRolesBox = el("div", { className: "used-by-list" });

  const inspStatsHeading = el("h3", { text: "Retained statistics (1h window)" });
  const inspCalls = el("dd");
  const inspDecode = el("dd");
  const inspPrefill = el("dd");
  const inspDuration = el("dd");
  const inspPromptProc = el("dd");
  const inspPromptUsage = el("dd");
  const inspOutput = el("dd");
  const inspCoverage = el("dd", { className: "muted" });
  const inspStatsBlock = el(
    "div",
    { className: "inspector-block" },
    inspStatsHeading,
    el(
      "dl",
      { className: "kv-list" },
      el("dt", {}, helpTerm("Calls / errors", "calls")),
      inspCalls,
      el("dt", {}, helpTerm("Decode p50", "decode")),
      inspDecode,
      el("dt", {}, helpTerm("Prefill p50", "prefill")),
      inspPrefill,
      el("dt", {}, helpTerm("Request duration", "duration")),
      inspDuration,
      el("dt", { text: "Prompt (timings)" }),
      inspPromptProc,
      el("dt", { text: "Prompt (usage)" }),
      inspPromptUsage,
      el("dt", { text: "Output tokens" }),
      inspOutput,
      el("dt", {}, helpTerm("Coverage", "coverage")),
      inspCoverage
    )
  );

  const inspSplitHost = el("div");
  const inspSplitBlock = el(
    "div",
    { className: "inspector-block" },
    el("h3", {}, helpTerm("Prefill vs. decode split", "latencySplit")),
    inspSplitHost
  );

  const inspLoadsSummary = el("p", { className: "section-desc" });
  const inspLoadsChartHost = el("div");
  const inspLoadsBlock = el(
    "div",
    { className: "inspector-block" },
    el("h3", {}, helpTerm("Observed loads (since start)", "loads")),
    inspLoadsSummary,
    inspLoadsChartHost
  );

  let copyJsonResetTimer = null;
  const copyJsonBtn = el("button", {
    className: "inline-link",
    text: "Copy sanitized JSON",
    attrs: { type: "button" },
    events: {
      click: () => {
        const pair = findSelectedPair();
        if (!pair || !latestBoard) {
          return;
        }
        const snap = latestBoard.snapshot || {};
        const payload = JSON.stringify(
          {
            version: snap.version || 1,
            mode: snap.mode || "serve",
            config: snap.config || {},
            model: pair.model,
          },
          null,
          2
        );
        const flashJson = (label, announcement) => {
          setTextIfChanged(copyJsonBtn, label);
          if (typeof onAnnounce === "function") {
            onAnnounce(announcement);
          }
          if (copyJsonResetTimer !== null) {
            clearTimeout(copyJsonResetTimer);
          }
          copyJsonResetTimer = setTimeout(() => {
            copyJsonResetTimer = null;
            setTextIfChanged(copyJsonBtn, "Copy sanitized JSON");
          }, 1500);
        };
        if (
          typeof navigator === "undefined" ||
          !navigator.clipboard ||
          typeof navigator.clipboard.writeText !== "function"
        ) {
          flashJson("Clipboard unavailable", "Clipboard API unavailable");
          return;
        }
        Promise.resolve(navigator.clipboard.writeText(payload)).then(
          () => flashJson("Copied ✓", `Copied opsview JSON for ${pair.model.provider}/${pair.model.backend_model}`),
          () => flashJson("Copy failed", `Failed to copy opsview JSON for ${pair.model.provider}/${pair.model.backend_model}`)
        );
      },
    },
  });

  const inspectRunsBtn = el("button", {
    className: "inline-link",
    text: "Inspect runs →",
    attrs: { type: "button" },
    events: {
      click: () => {
        const pair = findSelectedPair();
        if (!pair || typeof onNavigate !== "function") {
          return;
        }
        onNavigate(
          buildHashRoute("runs", {
            provider: pair.model.provider || "",
            model: pair.model.backend_model || "",
          })
        );
      },
    },
  });

  const inspectProfilesBtn = el("button", {
    className: "inline-link",
    text: "Inspect roles in Profiles →",
    attrs: { type: "button" },
    events: {
      click: () => {
        const pair = findSelectedPair();
        if (!pair || typeof onNavigate !== "function") {
          return;
        }
        const firstRole =
          Array.isArray(pair.model.used_by) && pair.model.used_by.length > 0
            ? pair.model.used_by[0].use_case || ""
            : "";
        onNavigate(
          buildHashRoute("profiles", {
            profile: "active",
            role: firstRole,
            provider: pair.model.provider || "",
          })
        );
      },
    },
  });

  const inspBody = el(
    "div",
    {},
    el("div", { className: "inspector-head" }, el("div", {}, inspTitle, inspSub), inspResTop),
    el(
      "dl",
      { className: "kv-list" },
      el("dt", {}, helpTerm("Residency", "residency")),
      el("dd", {}, inspResDetail, " ", inspResAge),
      el("dt", {}, helpTerm("Activity", "activity")),
      el("dd", { className: "secondary" }, inspActDetail, " ", inspActAge),
      el("dt", {}, helpTerm("Roles", "roles")),
      el("dd", {}, inspRolesBox)
    ),
    inspStatsBlock,
    inspSplitBlock,
    inspLoadsBlock,
    el("div", { className: "link-row" }, inspectRunsBtn, inspectProfilesBtn, copyJsonBtn)
  );
  inspBody.hidden = true;

  const inspector = el(
    "aside",
    { className: "inspector", attrs: { "aria-label": "Selected model details" } },
    inspEmpty,
    inspBody
  );

  const modelsSection = el(
    "section",
    { className: "section" },
    el(
      "div",
      { className: "section-head" },
      el("h2", { text: "Models" }),
      el("p", {
        className: "section-desc",
        text: "Click any row or swimlane above to inspect provenance, latency split, and observed loads.",
      })
    ),
    el("div", { className: "split-grid" }, modelsTableBox, inspector)
  );

  root.append(attentionList, backendSection, timelineSection, modelsSection);

  /* ── Row builders & updaters ─────────────────────────────────────────────── */

  function createAttentionNode() {
    const sev = el("span", { className: "sev-label" });
    const subject = el("span", { className: "attention-subject" });
    const text = el("span");
    const row = el("div", { className: "attention-row" }, sev, subject, text);
    row._refs = { sev, subject, text };
    return row;
  }

  function updateAttentionNode(row, item) {
    const { sev, subject, text } = row._refs;
    setClassIfChanged(row, attentionRowClass(item.severity));
    setTextIfChanged(sev, item.severity || "info");
    setTextIfChanged(subject, item.subject || "");
    setTextIfChanged(text, item.text || "");
  }

  function createBackendRow() {
    const provTh = el("th", { className: "mono", attrs: { scope: "row" } });
    const endpointTd = el("td", { className: "mono secondary", attrs: { "data-label": "Endpoint" } });
    const runtimeTd = el("td", { attrs: { "data-label": "Runtime" } });
    const reachTd = el("td", { attrs: { "data-label": "Reachability" } });
    const obsMain = el("span");
    const obsAge = el("span");
    const obsTd = el("td", { className: "muted", attrs: { "data-label": "Observation" } }, obsMain, obsAge);
    const tr = el("tr", {}, provTh, endpointTd, runtimeTd, reachTd, obsTd);
    tr._refs = { provTh, endpointTd, runtimeTd, reachTd, obsMain, obsAge };
    return tr;
  }

  function updateBackendRow(tr, pair) {
    const { backend: b, display: bd } = pair;
    const { provTh, endpointTd, runtimeTd, reachTd, obsMain, obsAge } = tr._refs;

    setTextIfChanged(provTh, b.id || "");
    setTextIfChanged(endpointTd, b.endpoint || "—");
    setTextIfChanged(runtimeTd, bd.runtime_text || b.runtime?.kind || "-");
    setClassIfChanged(reachTd, toneClass(bd.reachability_tone));
    setTextIfChanged(reachTd, bd.reachability_text || b.reachability?.state || "-");
    setTextIfChanged(obsMain, bd.observation_text || bd.summary || "");

    if (bd.checked_age_ms !== null && bd.checked_age_ms !== undefined) {
      obsAge.hidden = false;
      obsAge.dataset.ageBaseMs = String(bd.checked_age_ms);
      obsAge.dataset.agePrefix = " · ";
      obsAge.dataset.ageSuffix = " ago";
      setTextIfChanged(obsAge, ` · ${formatAgeMs(bd.checked_age_ms)} ago`);
    } else {
      obsAge.hidden = true;
      delete obsAge.dataset.ageBaseMs;
      setTextIfChanged(obsAge, "");
    }
  }

  function selectModel(key) {
    if (selectedModelKey === key) {
      return;
    }
    selectedModelKey = key;
    rerenderModelsAndInspector();
    renderTimeline();
  }

  function createModelRow(_pair, key) {
    const nameBtn = el("button", {
      className: "row-btn mono",
      attrs: { type: "button" },
      events: {
        click: (e) => {
          e.stopPropagation();
          selectModel(key);
        },
      },
    });
    const provSub = el("span", { className: "sub-line mono" });
    const modelTh = el("th", { attrs: { scope: "row" } }, nameBtn, provSub);

    const resState = el("span");
    const resSub = el("span", { className: "sub-line" });
    const resTd = el("td", { attrs: { "data-label": "Residency" } }, resState, resSub);

    const rolesTd = el("td", { attrs: { "data-label": "Roles" } });
    const callsTd = el("td", { className: "num", attrs: { "data-label": `Calls (${selectedWindow})` } });
    const decodeTd = el("td", { className: "num secondary", attrs: { "data-label": "Decode p50" } });
    const durTd = el("td", { className: "num secondary", attrs: { "data-label": "Duration p50" } });

    const tr = el(
      "tr",
      {
        className: "selectable",
        events: { click: () => selectModel(key) },
      },
      modelTh,
      resTd,
      rolesTd,
      callsTd,
      decodeTd,
      durTd
    );
    tr._refs = { nameBtn, provSub, resState, resSub, rolesTd, callsTd, decodeTd, durTd };
    return tr;
  }

  function pickStatsWindow(md) {
    const stats = Array.isArray(md?.stats) ? md.stats : [];
    if (stats.length === 0) {
      return null;
    }
    return stats.find((s) => s.window === selectedWindow) || stats[0];
  }

  function updateModelRow(tr, pair) {
    const { model: m, display: md } = pair;
    const refs = tr._refs;
    const key = modelCompositeKey(m);
    const isSel = key === selectedModelKey;

    setClassIfChanged(tr, isSel ? "selectable selected" : "selectable");
    if (isSel) {
      refs.nameBtn.setAttribute("aria-current", "true");
    } else {
      refs.nameBtn.removeAttribute("aria-current");
    }

    setTextIfChanged(refs.nameBtn, m.backend_model || m.id || "");
    setTextIfChanged(refs.provSub, m.configured ? m.provider || "" : `${m.provider || ""} · backend-only`);

    const rTone = residencyTone(md.residency);
    setClassIfChanged(refs.resState, toneClass(rTone));
    setTextIfChanged(refs.resState, residencyLabel(md.residency?.state));
    setTextIfChanged(refs.resSub, md.residency?.detail || "");

    setClassIfChanged(refs.rolesTd, m.configured ? "" : "muted");
    setTextIfChanged(refs.rolesTd, md.used_by_text || "-");

    const win = pickStatsWindow(md);
    refs.callsTd.setAttribute("data-label", `Calls (${selectedWindow})`);
    if (!win) {
      setClassIfChanged(refs.callsTd, "num muted");
      setTextIfChanged(refs.callsTd, "n/a");
      setTextIfChanged(refs.decodeTd, "n/a");
      setTextIfChanged(refs.durTd, "n/a");
      return;
    }

    setClassIfChanged(refs.callsTd, win.has_errors ? "num st-err" : "num");
    setTextIfChanged(refs.callsTd, win.calls_short || win.calls_text || "n/a");
    setTextIfChanged(refs.decodeTd, win.decode_short || "n/a");
    setTextIfChanged(refs.durTd, win.duration_short || "n/a");
  }

  function updateAgeNode(span, ageMs) {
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

  function findSelectedPair() {
    if (visiblePairs.length === 0) {
      return null;
    }
    return visiblePairs.find((p) => modelCompositeKey(p.model) === selectedModelKey) || visiblePairs[0];
  }

  function updateInspector() {
    const pair = findSelectedPair();
    if (!pair) {
      inspEmpty.hidden = false;
      inspBody.hidden = true;
      return;
    }
    inspEmpty.hidden = true;
    inspBody.hidden = false;

    const { model: m, display: md } = pair;
    setTextIfChanged(inspTitle, `${m.provider}/${m.backend_model}`);
    setTextIfChanged(inspSub, m.configured ? "Declared in models.json" : "Observed on backend only");

    const rTone = residencyTone(md.residency);
    setClassIfChanged(inspResTop, toneClass(rTone));
    setTextIfChanged(inspResTop, residencyLabel(md.residency?.state));

    const resFull = md.residency?.detail
      ? `${residencyLabel(md.residency.state)} · ${md.residency.detail}`
      : residencyLabel(md.residency?.state);
    setTextIfChanged(inspResDetail, resFull);
    updateAgeNode(inspResAge, md.residency?.age_ms);

    const actState = residencyLabel(md.activity?.state);
    const actFull = md.activity?.detail ? `${actState} — ${md.activity.detail}` : actState;
    setTextIfChanged(inspActDetail, actFull);
    updateAgeNode(inspActAge, md.activity?.age_ms);

    // Roles / Used-by labels (preserving role details from opsview.ModelDisplay)
    const labels = Array.isArray(md.used_by_labels) ? md.used_by_labels : [];
    const usedBySig = JSON.stringify([labels, md.used_by_text || ""]);
    if (usedBySig !== lastUsedBySig) {
      lastUsedBySig = usedBySig;
      const nodes = labels.length
        ? labels.map((text) => el("span", { className: "used-by-pill", text }))
        : [el("span", { className: "muted", text: md.used_by_text || "-" })];
      inspRolesBox.replaceChildren(...nodes);
    }

    // Retained stats for active window
    const win = pickStatsWindow(md);
    setTextIfChanged(inspStatsHeading, `Retained statistics (${selectedWindow} window)`);
    if (!win) {
      setClassIfChanged(inspCalls, "muted");
      setTextIfChanged(inspCalls, "n/a");
      setTextIfChanged(inspDecode, "n/a");
      setTextIfChanged(inspPrefill, "n/a");
      setTextIfChanged(inspDuration, "n/a");
      setTextIfChanged(inspPromptProc, "n/a");
      setTextIfChanged(inspPromptUsage, "n/a");
      setTextIfChanged(inspOutput, "n/a");
      setTextIfChanged(inspCoverage, m.residency?.state === "not_observed" ? "Not observed" : "n/a");
    } else {
      setClassIfChanged(inspCalls, win.has_errors ? "st-err" : "");
      if (!win.available) {
        setTextIfChanged(inspCalls, win.summary || "n/a");
      } else if (win.has_errors) {
        setTextIfChanged(inspCalls, `${win.calls_text} calls, ${win.errors_text} non-2xx`);
      } else {
        setTextIfChanged(inspCalls, `${win.calls_text} calls, 0 errors`);
      }
      setTextIfChanged(inspDecode, win.decode_tps_text || "n/a");
      setTextIfChanged(inspPrefill, win.prefill_tps_text || "n/a");
      setTextIfChanged(inspDuration, win.duration_text || "n/a");
      setTextIfChanged(inspPromptProc, win.prompt_processed_text || "n/a");
      setTextIfChanged(inspPromptUsage, win.prompt_usage_text || "n/a");
      setTextIfChanged(inspOutput, win.output_tokens_text || "n/a");
      setTextIfChanged(inspCoverage, win.coverage_text || "n/a");
    }

    // Prefill vs. decode latency split (strictly gated on n >= 5 from Go)
    const split = win ? win.latency_split || null : null;
    const splitSig = JSON.stringify(split);
    if (splitSig !== lastSplitSig) {
      lastSplitSig = splitSig;
      inspSplitHost.replaceChildren(renderLatencySplit(split));
    }

    // Per-model observed loads SVG
    if (m.loads) {
      inspLoadsBlock.hidden = false;
      setTextIfChanged(inspLoadsSummary, md.loads_text || "");
      const genAt = latestBoard?.snapshot?.generated_at || "";
      const loadsSig = JSON.stringify([m.loads.count, m.loads.gaps, m.loads.since, m.loads.transitions || []]);
      if (loadsSig !== lastLoadsSig) {
        lastLoadsSig = loadsSig;
        inspLoadsChartHost.replaceChildren(renderLoadsSvg(m.loads, md.loads_text, genAt));
      }
    } else {
      inspLoadsBlock.hidden = true;
      lastLoadsSig = "";
    }
  }

  function renderTimeline() {
    const disp = latestBoard?.display || {};
    const timeline = disp.timeline || { span_label: "", ticks: [], lanes: [], has_error: false };

    setTextIfChanged(timelineSpanNote, timeline.span_label ? `(${timeline.span_label})` : "");
    legendErrorItem.hidden = !timeline.has_error;

    const tlSig = JSON.stringify([timeline, selectedModelKey]);
    if (tlSig !== lastTimelineSig) {
      lastTimelineSig = tlSig;
      timelineHost.replaceChildren(renderSwapTimelineSvg(timeline, selectedModelKey, selectModel));
    }
  }

  function rerenderModelsAndInspector() {
    const snap = latestBoard?.snapshot || {};
    const disp = latestBoard?.display || {};
    const models = Array.isArray(snap.models) ? snap.models : [];
    const modelDisplays = Array.isArray(disp.models) ? disp.models : [];
    const allPairs = models.map((m, i) => ({
      model: m,
      display: modelDisplays[i] || {
        residency: { state: "unknown", detail: "", age_ms: null, stale: false },
        activity: { state: "unknown", detail: "", age_ms: null, stale: false },
        used_by_text: "-",
        used_by_labels: [],
        loads_text: "-",
        stats: [],
      },
    }));

    const q = filterText.trim().toLowerCase();
    visiblePairs = allPairs.filter(({ model: m, display: md }) => {
      if (!showBackendOnly && !m.configured) {
        return false;
      }
      if (!q) {
        return true;
      }
      const hay = `${m.backend_model || ""} ${m.provider || ""} ${md.used_by_text || ""}`.toLowerCase();
      return hay.includes(q);
    });

    if (visiblePairs.length > 0) {
      const stillPresent = visiblePairs.some((p) => modelCompositeKey(p.model) === selectedModelKey);
      if (!stillPresent) {
        selectedModelKey = modelCompositeKey(visiblePairs[0].model);
      }
    } else {
      selectedModelKey = null;
    }

    setTextIfChanged(callsHeaderBtn, `Calls (${selectedWindow})`);
    btn15m.setAttribute("aria-pressed", selectedWindow === "15m" ? "true" : "false");
    btn1h.setAttribute("aria-pressed", selectedWindow === "1h" ? "true" : "false");

    if (visiblePairs.length === 0) {
      setTextIfChanged(
        modelEmptyRow.children[0],
        allPairs.length > 0 ? "No models match the current filter." : "No models configured or observed."
      );
      modelTbody.replaceChildren(modelEmptyRow);
    } else {
      reconcileKeyed(
        modelTbody,
        visiblePairs,
        (p) => modelCompositeKey(p.model),
        createModelRow,
        updateModelRow
      );
    }

    updateInspector();
  }

  function setWindow(win) {
    if (win !== "15m" && win !== "1h") {
      return;
    }
    selectedWindow = win;
    rerenderModelsAndInspector();
  }

  function toggleWindow() {
    setWindow(selectedWindow === "1h" ? "15m" : "1h");
  }

  function stepSelection(delta) {
    if (visiblePairs.length === 0) {
      return;
    }
    const cur = Math.max(
      0,
      visiblePairs.findIndex((p) => modelCompositeKey(p.model) === selectedModelKey)
    );
    const next = visiblePairs[(cur + delta + visiblePairs.length) % visiblePairs.length];
    if (next) {
      selectModel(modelCompositeKey(next.model));
    }
  }

  function focusFilter() {
    if (typeof filterInput.focus === "function") {
      filterInput.focus();
    }
  }

  function applyRoute(params) {
    if (!params) {
      return;
    }
    const provider = params.get("provider") || "";
    const model = params.get("model") || "";
    const configured = params.get("configured");
    if (!provider && !model) {
      return;
    }
    pendingRoute = { provider, model, configured };
    if (configured === "0" && !showBackendOnly) {
      showBackendOnly = true;
      backendOnlyCheckbox.checked = true;
    }
    if (latestBoard) {
      tryResolvePendingRoute();
      rerenderModelsAndInspector();
      renderTimeline();
    }
  }

  function tryResolvePendingRoute() {
    if (!pendingRoute || !latestBoard) {
      return;
    }
    const models = Array.isArray(latestBoard.snapshot?.models) ? latestBoard.snapshot.models : [];
    const wantCfg =
      pendingRoute.configured === "1" ? true : pendingRoute.configured === "0" ? false : null;
    const match =
      models.find(
        (m) =>
          (wantCfg === null || Boolean(m.configured) === wantCfg) &&
          String(m.provider || "") === pendingRoute.provider &&
          String(m.backend_model || "") === pendingRoute.model
      ) ||
      models.find(
        (m) =>
          String(m.provider || "") === pendingRoute.provider &&
          String(m.backend_model || "") === pendingRoute.model
      );
    if (match) {
      selectedModelKey = modelCompositeKey(match);
      if (filterText) {
        filterText = "";
        filterInput.value = "";
      }
      pendingRoute = null;
    }
  }

  function clearFilter() {
    filterText = "";
    filterInput.value = "";
    rerenderModelsAndInspector();
  }

  function buildMarkdownReport() {
    const snap = latestBoard?.snapshot || {};
    const disp = latestBoard?.display || {};
    const rev = disp.config_revision_short || "-";
    const source = snap.config?.source || "-";
    const backends = Array.isArray(snap.backends) ? snap.backends : [];
    const backendDisplays = Array.isArray(disp.backends) ? disp.backends : [];
    const backendBits = backends.map((b, i) => {
      const bd = backendDisplays[i];
      const reach = bd?.reachability_text || b.reachability?.state || "unknown";
      return `${escapeMDCode(b.id)} (${escapeMDCell(reach)})`;
    });

    const lines = [
      `## Golem Workbench — Ops Snapshot (config ${escapeMDCode(source)}, rev ${escapeMDCode(rev)}, window ${escapeMDCode(selectedWindow)})`,
      "",
      `- **Backends:** ${backendBits.length > 0 ? backendBits.join(", ") : "none configured"}`,
    ];
    if (disp.finding?.text) {
      lines.push(`- **Finding:** ${escapeMDText(disp.finding.text)}`);
    }
    if (disp.coverage_note) {
      lines.push(`- **Coverage:** ${escapeMDText(disp.coverage_note)}`);
    }
    lines.push(
      "",
      "| Model | Provider | Residency | Roles | Calls | Decode p50 | Duration p50 |",
      "|---|---|---|---|---:|---:|---:|"
    );

    const models = Array.isArray(snap.models) ? snap.models : [];
    const modelDisplays = Array.isArray(disp.models) ? disp.models : [];
    for (let i = 0; i < models.length; i++) {
      const m = models[i];
      const md = modelDisplays[i] || {};
      const win = pickStatsWindow(md);
      const calls = win ? win.calls_short || win.calls_text || "n/a" : "n/a";
      const decode = win ? win.decode_short || "n/a" : "n/a";
      const dur = win ? win.duration_short || "n/a" : "n/a";
      lines.push(
        `| ${escapeMDCode(m.backend_model || m.id)} | ${escapeMDCode(m.provider)} | ${escapeMDCell(residencyLabel(md.residency?.state))} | ${escapeMDCell(md.used_by_text || "-")} | ${escapeMDCell(calls)} | ${escapeMDCell(decode)} | ${escapeMDCell(dur)} |`
      );
    }

    lines.push("", "_Redacted read-only export: no credentials, prompts, or workspace source included._");
    return lines.join("\n");
  }

  function render(board) {
    latestBoard = board || { snapshot: {}, display: {} };
    const snap = latestBoard.snapshot || {};
    const disp = latestBoard.display || {};

    // 1. Attention strip
    const attns = Array.isArray(snap.attention) ? snap.attention : [];
    attentionList.hidden = attns.length === 0;
    if (attns.length > 0) {
      reconcileKeyed(
        attentionList,
        attns,
        (a, idx) => JSON.stringify([a.severity, a.reason, a.subject, a.text, idx]),
        createAttentionNode,
        updateAttentionNode
      );
    } else {
      attentionList.replaceChildren();
    }

    // 2. Backends table
    const backends = Array.isArray(snap.backends) ? snap.backends : [];
    const backendDisplays = Array.isArray(disp.backends) ? disp.backends : [];
    const backendPairs = backends.map((b, i) => ({
      backend: b,
      display: backendDisplays[i] || {},
    }));
    if (backendPairs.length === 0) {
      backendTbody.replaceChildren(backendEmptyRow);
    } else {
      reconcileKeyed(
        backendTbody,
        backendPairs,
        (p) => p.backend.id,
        createBackendRow,
        updateBackendRow
      );
    }

    // 3. Deterministic Finding bar
    const finding = disp.finding || {
      lead: "Finding:",
      tone: "",
      text: "Waiting for initial observations from configured local backends.",
    };
    const barCls = finding.tone ? `insight-bar ${finding.tone}` : "insight-bar";
    setClassIfChanged(findingBar, barCls);
    setTextIfChanged(findingLead, finding.lead || "Finding:");
    setTextIfChanged(findingText, finding.text || "");

    // 4. Models master-detail + shared swap timeline
    tryResolvePendingRoute();
    rerenderModelsAndInspector();
    renderTimeline();
  }

  return {
    root,
    render,
    applyRoute,
    setWindow,
    toggleWindow,
    stepSelection,
    focusFilter,
    clearFilter,
    buildMarkdownReport,
  };
}
