// Tab 2 (Runs): Content-light Run Telemetry (telemetry.jsonl) + Independent
// Current-Workspace Mutation Receipts Ledger over GET /api/v1/runs.
// Zero HTML-string parsing; textContent + createElementNS only.

import {
  el,
  svgEl,
  setTextIfChanged,
  setClassIfChanged,
  helpTerm,
  buildHashRoute,
} from "../dom.js";

function fmtDuration(ms) {
  const v = Math.max(0, Number(ms) || 0);
  if (v >= 1000) {
    return `${(v / 1000).toFixed(2)}s`;
  }
  return `${Math.round(v)}ms`;
}

function fmtPct(v) {
  return `${Math.round(Math.max(0, Number(v) || 0) * 100)}%`;
}

function toneClass(tone) {
  if (tone === "ok") return "ok";
  if (tone === "warn") return "warn";
  if (tone === "err") return "err";
  return "";
}

function runStatusPill(status) {
  switch (status) {
    case "completed":
      return { cls: "pill ok", label: "Completed" };
    case "error":
      return { cls: "pill err", label: "Error" };
    case "canceled":
      return { cls: "pill warn", label: "Canceled" };
    default:
      return { cls: "pill warn", label: "Incomplete" };
  }
}

function receiptStatusBadge(status) {
  switch (status) {
    case "verified_applied":
      return { cls: "pill ok", label: "Verified (applied)" };
    case "verified_intent_only":
      return { cls: "pill warn", label: "Verified (intent only)" };
    case "unverified_key_unavailable":
      return { cls: "pill warn", label: "Unverified (key unavailable)" };
    case "unverified_key_mismatch":
      return { cls: "pill warn", label: "Unverified (key mismatch)" };
    default:
      return { cls: "pill err", label: "Invalid" };
  }
}

function copyText(text, btn, defaultLabel, onAnnounce) {
  if (!text) return;
  const flash = (label, msg) => {
    setTextIfChanged(btn, label);
    if (typeof onAnnounce === "function") onAnnounce(msg);
    setTimeout(() => setTextIfChanged(btn, defaultLabel), 1500);
  };
  if (typeof navigator === "undefined" || !navigator.clipboard || typeof navigator.clipboard.writeText !== "function") {
    flash("Clipboard unavailable", "Clipboard API unavailable");
    return;
  }
  Promise.resolve(navigator.clipboard.writeText(text)).then(
    () => flash("Copied ✓", `Copied ${defaultLabel}`),
    () => flash("Copy failed", `Failed to copy ${defaultLabel}`)
  );
}

function computeTotalMS(run) {
  let total = Math.max(0, Number(run?.duration_ms) || 0);
  for (const sp of run?.spans || []) {
    const end = (Number(sp.offset_ms) || 0) + (Number(sp.duration_ms) || 0);
    if (end > total) total = end;
  }
  return total > 0 ? total : 100;
}

function renderWaterfallSvg(run, selectedSpanId, onSelectSpan) {
  const spans = Array.isArray(run?.spans) ? run.spans : [];
  if (spans.length === 0) {
    return el("p", {
      className: "section-desc",
      text: "This run has no child spans in the retained telemetry window.",
    });
  }

  const totalMS = computeTotalMS(run);
  const w = 960;
  const rowH = 26;
  const padL = 225;
  const padR = 24;
  const padT = 10;
  const padB = 26;
  const h = padT + spans.length * rowH + padB;
  const trackW = w - padL - padR;
  const xOf = (ms) => padL + Math.max(0, Math.min(1, ms / totalMS)) * trackW;

  const svg = svgEl("svg", {
    class: "svg-frame",
    viewBox: `0 0 ${w} ${h}`,
    role: "img",
    "aria-label": `Span waterfall for run ${run.run_id} (${spans.length} spans over ${fmtDuration(totalMS)})`,
  });

  for (let i = 0; i <= 4; i++) {
    const frac = i / 4;
    const x = padL + frac * trackW;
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
        "text-anchor": i === 0 ? "start" : i === 4 ? "end" : "middle",
        fill: "var(--text-muted)",
        "font-size": 10.5,
        "font-family": "var(--font-mono)",
        text: `+${fmtDuration(totalMS * frac)}`,
      })
    );
  }

  spans.forEach((sp, i) => {
    const y = padT + i * rowH;
    const midY = y + rowH / 2;
    const isSel = sp.span_id === selectedSpanId;

    const g = svgEl("g", { cursor: "pointer" });
    g.addEventListener("click", () => onSelectSpan(sp.span_id));

    if (isSel) {
      g.appendChild(
        svgEl("rect", {
          x: 0,
          y: y + 1,
          width: w,
          height: rowH - 2,
          fill: "var(--accent-bg)",
          rx: 3,
        })
      );
    }

    const rawLabel = `s${sp.step} ${sp.label || sp.kind}`;
    const shortLabel = rawLabel.length > 29 ? rawLabel.slice(0, 28) + "…" : rawLabel;
    g.appendChild(
      svgEl("text", {
        x: 8,
        y: (midY + 4).toFixed(1),
        fill: isSel ? "var(--text)" : "var(--text-secondary)",
        "font-size": 11,
        "font-family": "var(--font-mono)",
        "font-weight": isSel ? 600 : 400,
        text: shortLabel,
      })
    );

    const x0 = xOf(Number(sp.offset_ms) || 0);
    if (sp.point_marker) {
      // Explicit zero-width point marker for runtime_stage / context_assembly
      g.appendChild(
        svgEl("line", {
          x1: x0.toFixed(1),
          y1: y + 4,
          x2: x0.toFixed(1),
          y2: y + rowH - 4,
          stroke: "var(--warn)",
          "stroke-width": 1.5,
          "stroke-dasharray": "2 2",
        })
      );
      g.appendChild(
        svgEl("polygon", {
          points: `${x0.toFixed(1)},${(midY - 5).toFixed(1)} ${(x0 + 5).toFixed(1)},${midY.toFixed(1)} ${x0.toFixed(1)},${(midY + 5).toFixed(1)} ${(x0 - 5).toFixed(1)},${midY.toFixed(1)}`,
          fill: "var(--warn)",
        })
      );
    } else {
      const barW = Math.max(4, xOf((Number(sp.offset_ms) || 0) + (Number(sp.duration_ms) || 0)) - x0);
      let fill = "var(--accent)";
      if (sp.kind === "tool_call") {
        fill = sp.is_error || sp.denied ? "var(--err)" : "var(--tool)";
      }
      g.appendChild(
        svgEl("rect", {
          x: x0.toFixed(1),
          y: y + 5,
          width: barW.toFixed(1),
          height: rowH - 10,
          rx: 2,
          fill,
        })
      );
      if (sp.coincident_load) {
        g.appendChild(
          svgEl("circle", {
            cx: (x0 + 4).toFixed(1),
            cy: (y + 5).toFixed(1),
            r: 4,
            fill: "var(--warn)",
            stroke: "var(--surface)",
            "stroke-width": 1.5,
          })
        );
      }
    }

    svg.appendChild(g);
  });

  return svg;
}

function renderPressureCacheSvg(run) {
  const pts = Array.isArray(run?.pressure_points) ? run.pressure_points : [];
  if (pts.length === 0) {
    return el("p", {
      className: "section-desc",
      text: "No model step pressure points recorded for this run.",
    });
  }

  const totalMS = computeTotalMS(run);
  const w = 960;
  const h = 132;
  const padL = 225;
  const padR = 24;
  const padT = 14;
  const padB = 24;
  const plotW = w - padL - padR;
  const plotH = h - padT - padB;
  const xOf = (ms) => padL + Math.max(0, Math.min(1, ms / totalMS)) * plotW;
  const yOf = (pct) => padT + (1 - Math.max(0, Math.min(1, pct))) * plotH;

  const svg = svgEl("svg", {
    class: "svg-frame",
    viewBox: `0 0 ${w} ${h}`,
    role: "img",
    "aria-label": `Context pressure and prompt cache hit ratio across ${pts.length} model steps`,
  });

  // Grid lines at 0%, 50%, 80% (warn threshold), 100%
  for (const level of [
    { v: 0, label: "0%", dash: null },
    { v: 0.5, label: "50%", dash: null },
    { v: 0.8, label: "80% warn", dash: "4 3" },
    { v: 1.0, label: "100%", dash: null },
  ]) {
    const y = yOf(level.v);
    svg.appendChild(
      svgEl("line", {
        x1: padL,
        y1: y.toFixed(1),
        x2: w - padR,
        y2: y.toFixed(1),
        stroke: level.dash ? "var(--warn)" : "var(--border-subtle)",
        "stroke-width": 1,
        "stroke-dasharray": level.dash || undefined,
      })
    );
    svg.appendChild(
      svgEl("text", {
        x: padL - 8,
        y: (y + 3.5).toFixed(1),
        "text-anchor": "end",
        fill: level.dash ? "var(--warn)" : "var(--text-muted)",
        "font-size": 10,
        "font-family": "var(--font-mono)",
        text: level.label,
      })
    );
  }

  const pressureCoords = pts.map((p) => `${xOf(p.offset_ms).toFixed(1)},${yOf(p.used_pct).toFixed(1)}`);
  if (pressureCoords.length > 1) {
    svg.appendChild(
      svgEl("polyline", {
        points: pressureCoords.join(" "),
        fill: "none",
        stroke: "var(--accent)",
        "stroke-width": 2,
      })
    );
  }
  for (const p of pts) {
    svg.appendChild(
      svgEl("circle", {
        cx: xOf(p.offset_ms).toFixed(1),
        cy: yOf(p.used_pct).toFixed(1),
        r: 3.5,
        fill: p.used_pct >= 0.8 ? "var(--warn)" : "var(--accent)",
      })
    );
  }

  const cachePts = pts.filter((p) => p.cached_reported && p.cached_ratio !== null && p.cached_ratio !== undefined);
  if (cachePts.length > 0) {
    const cacheCoords = cachePts.map((p) => `${xOf(p.offset_ms).toFixed(1)},${yOf(p.cached_ratio).toFixed(1)}`);
    if (cacheCoords.length > 1) {
      svg.appendChild(
        svgEl("polyline", {
          points: cacheCoords.join(" "),
          fill: "none",
          stroke: "var(--tool)",
          "stroke-width": 1.8,
          "stroke-dasharray": "4 2",
        })
      );
    }
    for (const p of cachePts) {
      svg.appendChild(
        svgEl("rect", {
          x: (xOf(p.offset_ms) - 3).toFixed(1),
          y: (yOf(p.cached_ratio) - 3).toFixed(1),
          width: 6,
          height: 6,
          fill: "var(--tool)",
        })
      );
    }
  }

  return svg;
}

export function createRunsTab({ onRefresh = null, onShareReport = null, onAnnounce = null, onNavigate = null } = {}) {
  const root = el("div", { className: "tab-panel", attrs: { id: "runs-tab-root" } });

  let latestData = null;
  let selectedRunId = null;
  let selectedSpanId = null;
  let modelFilter = null; // { provider, model } | null
  let pendingRoute = null;

  // Header
  const summaryLine = el("p", { className: "section-desc", text: "Loading run telemetry..." });
  const refreshBtn = el("button", {
    className: "ghost-btn",
    text: "Refresh",
    attrs: { type: "button" },
    events: { click: () => { if (typeof onRefresh === "function") onRefresh(); } },
  });
  const shareBtn = el("button", {
    className: "ghost-btn",
    text: "Share report (.md)",
    attrs: { type: "button" },
    events: { click: () => { if (typeof onShareReport === "function") onShareReport(); } },
  });

  const filterChipText = el("span", { className: "mono" });
  const clearFilterBtn = el("button", {
    className: "inline-link",
    text: "Clear model filter",
    attrs: { type: "button" },
    events: {
      click: () => {
        modelFilter = null;
        renderCurrent();
      },
    },
  });
  const filterNotice = el("div", { className: "notice-bar" }, filterChipText, clearFilterBtn);
  filterNotice.hidden = true;

  const scopeNoticeText = el("span");
  const scopeNotice = el(
    "div",
    { className: "notice-bar" },
    el("span", {}, helpTerm("Global telemetry scope", "telemetryScope"), ": ", scopeNoticeText)
  );

  // Run selector strip
  const runStrip = el("div", { className: "run-strip", attrs: { role: "region", "aria-label": "Recent runs" } });
  const emptyRunsMsg = el("p", { className: "empty-state", text: "No runs loaded yet." });

  // Finding bar
  const findingLead = el("span", { className: "insight-lead", text: "What this run did:" });
  const findingText = el("span");
  const askBtn = el("button", {
    className: "ghost-btn",
    text: "Copy Ask Golem CLI",
    attrs: { type: "button" },
    events: {
      click: () => {
        const rd = findSelectedRunDisplay();
        if (rd?.ask_golem_command) {
          copyText(rd.ask_golem_command, askBtn, "Copy Ask Golem CLI", onAnnounce);
        }
      },
    },
  });
  const findingBar = el(
    "div",
    { className: "insight-bar" },
    el("div", {}, findingLead, " ", findingText),
    el("div", { className: "section-actions" }, askBtn)
  );
  findingBar.hidden = true;

  // Waterfall + Pressure charts + Span Inspector
  const timingNoticeEl = el("p", { className: "section-desc" });
  const waterfallHost = el("div");
  const spanSelect = el("select", {
    attrs: { "aria-label": "Inspect span" },
    events: { change: () => {
      selectedSpanId = spanSelect.value;
      renderCurrent();
    } },
  });
  const cacheLegendEl = el("span", { className: "muted" });
  const pressureHost = el("div");

  const chartsCol = el(
    "div",
    { className: "chart-stack" },
    el(
      "div",
      { className: "chart-card" },
      el(
        "div",
        { className: "chart-card-head" },
        el("h3", {}, helpTerm("Span waterfall", "timingSource")),
        el(
          "div",
          { className: "legend-row" },
          el("span", { className: "legend-item" }, el("span", { className: "legend-swatch swatch-model" }), "Model step"),
          el("span", { className: "legend-item" }, el("span", { className: "legend-swatch swatch-tool" }), "Tool call"),
          el("span", { className: "legend-item" }, el("span", { className: "legend-swatch swatch-err" }), "Error / denied"),
          el("span", { className: "legend-item" }, el("span", { className: "legend-swatch swatch-stage" }), "Stage / assembly marker")
        )
      ),
      timingNoticeEl,
      el("label", {}, "Inspect span ", spanSelect),
      waterfallHost
    ),
    el(
      "div",
      { className: "chart-card" },
      el(
        "div",
        { className: "chart-card-head" },
        el("h3", {}, helpTerm("Context pressure", "contextPressure"), " & ", helpTerm("Prompt cache", "promptCache")),
        cacheLegendEl
      ),
      pressureHost
    )
  );

  // Span inspector
  const spanInspEmpty = el("p", { className: "empty-state", text: "Select a span in the waterfall to inspect metadata." });
  const spanInspTitle = el("h3", { className: "inspector-title" });
  const spanInspKind = el("span", { className: "pill" });
  const spanInspKV = el("dl", { className: "kv-list" });
  const spanColdLoadBox = el("div", { className: "notice-bar warn" });
  spanColdLoadBox.hidden = true;
  const spanOpsLinkRow = el("div", { className: "link-row" });
  const tracesDisclosureBox = el("div", { className: "disclosure-box" });
  const spanInspBody = el(
    "div",
    {},
    el("div", { className: "inspector-head" }, spanInspTitle, spanInspKind),
    spanColdLoadBox,
    spanInspKV,
    spanOpsLinkRow
  );
  spanInspBody.hidden = true;

  const spanInspector = el(
    "aside",
    { className: "inspector", attrs: { "aria-label": "Selected span inspector" } },
    spanInspEmpty,
    spanInspBody,
    el("div", { className: "inspector-block" }, tracesDisclosureBox)
  );

  const runDetailSplit = el("div", { className: "split-grid" }, chartsCol, spanInspector);
  runDetailSplit.hidden = true;

  // Independent Workspace Mutation Receipts section
  const receiptsScopeEl = el("p", { className: "section-desc" });
  const receiptsHeadlineEl = el("span", { className: "insight-lead" });
  const receiptsSummaryEl = el("span");
  const receiptsKeyPill = el("span", { className: "pill" });
  const auditCmdBtn = el("button", {
    className: "ghost-btn",
    text: "Copy golem audit workspace",
    attrs: { type: "button" },
    events: {
      click: () => {
        const cmd = latestData?.display?.receipts_audit_command || "golem audit workspace";
        copyText(cmd, auditCmdBtn, "Copy golem audit workspace", onAnnounce);
      },
    },
  });
  const receiptsBanner = el(
    "div",
    { className: "insight-bar" },
    el("div", {}, receiptsHeadlineEl, " ", receiptsSummaryEl),
    el("div", { className: "section-actions" }, receiptsKeyPill, auditCmdBtn)
  );
  const receiptsTbody = el("tbody");
  const receiptsSection = el(
    "section",
    { className: "section" },
    el(
      "div",
      { className: "section-head" },
      el("h2", {}, helpTerm("Current Workspace Mutation Receipts", "mutationReceipts"), " ", el("span", { className: "pill", text: "Independent ledger" })),
      receiptsScopeEl
    ),
    receiptsBanner,
    el(
      "div",
      { className: "surface-box" },
      el(
        "div",
        { className: "table-wrap", attrs: { tabindex: "0", role: "region", "aria-label": "Workspace mutation receipts" } },
        el(
          "table",
          { className: "data-table stackable" },
          el(
            "thead",
            {},
            el(
              "tr",
              {},
              el("th", { text: "Seq" }),
              el("th", { text: "Mutation ID" }),
              el("th", { text: "Timestamp" }),
              el("th", { text: "Operation" }),
              el("th", { text: "Verification" }),
              el("th", { text: "Agent / Hashes" })
            )
          ),
          receiptsTbody
        )
      )
    )
  );

  const telemetrySection = el(
    "section",
    { className: "section" },
    el(
      "div",
      { className: "section-head" },
      el("h1", { text: "Run Telemetry" }),
      el("div", { className: "section-actions" }, refreshBtn, shareBtn)
    ),
    summaryLine,
    scopeNotice,
    filterNotice,
    emptyRunsMsg,
    runStrip,
    findingBar,
    runDetailSplit
  );

  root.append(telemetrySection, receiptsSection);

  function visibleRuns() {
    const runs = Array.isArray(latestData?.telemetry?.runs) ? latestData.telemetry.runs : [];
    if (!modelFilter) return runs;
    const wantProv = modelFilter.provider || "";
    const wantModel = modelFilter.model || "";
    const exact = wantProv && wantModel ? `${wantProv}/${wantModel}` : "";
    return runs.filter((r) => {
      const models = Array.isArray(r.models) ? r.models : [];
      if (exact) return models.includes(exact);
      if (wantProv && Array.isArray(r.providers) && r.providers.includes(wantProv) && !wantModel) return true;
      if (wantModel && models.some((m) => m.endsWith("/" + wantModel) || m === wantModel)) return true;
      return false;
    });
  }

  function findSelectedRun() {
    const runs = visibleRuns();
    return runs.find((r) => r.run_id === selectedRunId) || runs[0] || null;
  }

  function findSelectedRunDisplay() {
    const run = findSelectedRun();
    if (!run) return null;
    const list = Array.isArray(latestData?.display?.runs) ? latestData.display.runs : [];
    return list.find((d) => d.run_id === run.run_id) || null;
  }

  function renderSpanInspector(run) {
    const spans = Array.isArray(run?.spans) ? run.spans : [];
    const sp = spans.find((s) => s.span_id === selectedSpanId) || spans[0] || null;
    if (!sp) {
      spanInspEmpty.hidden = false;
      spanInspBody.hidden = true;
      return;
    }
    selectedSpanId = sp.span_id;
    spanInspEmpty.hidden = true;
    spanInspBody.hidden = false;

    setTextIfChanged(spanInspTitle, sp.label || sp.span_id);
    setTextIfChanged(spanInspKind, sp.kind || "span");

    if (sp.coincident_load) {
      spanColdLoadBox.hidden = false;
      const cl = sp.coincident_load;
      const deepLink = el("button", {
        className: "inline-link",
        text: "Inspect swap timeline in Ops →",
        attrs: { type: "button" },
        events: {
          click: () => {
            if (typeof onNavigate === "function") {
              onNavigate(
                buildHashRoute("ops", {
                  configured: cl.configured ? "1" : "0",
                  provider: cl.provider,
                  model: cl.backend_model,
                })
              );
            }
          },
        },
      });
      spanColdLoadBox.replaceChildren(el("span", { text: cl.notice }), deepLink);
    } else {
      spanColdLoadBox.hidden = true;
      spanColdLoadBox.replaceChildren();
    }

    const rows = [
      ["Span ID", sp.span_id],
      ["Step", String(sp.step)],
      ["Offset", `+${fmtDuration(sp.offset_ms)}`],
      ["Duration", sp.point_marker ? "Point marker (0ms)" : fmtDuration(sp.duration_ms)],
    ];
    if (sp.started_at) rows.push(["Started at", sp.started_at]);
    if (sp.model) rows.push(["Model", sp.model]);
    if (sp.planned_model && sp.planned_model !== sp.model) rows.push(["Planned model", sp.planned_model]);
    if (sp.fallbacks_used > 0) rows.push(["Fallbacks used", String(sp.fallbacks_used)]);
    if (sp.was_sticky) rows.push(["Sticky route", "yes"]);
    if (sp.usage) {
      rows.push(["Tokens", `${sp.usage.prompt} prompt / ${sp.usage.completion} completion`]);
      rows.push([
        "Prompt cache",
        sp.usage.cached_reported ? `${sp.usage.cached || 0} cached` : "not reported",
      ]);
    }
    if (sp.pressure) {
      rows.push([
        "Context pressure",
        `${fmtPct(sp.pressure.used_pct)} (${sp.pressure.level || "ok"}) · ${sp.pressure.input_tokens}/${sp.pressure.input_budget} tok`,
      ]);
      if (sp.pressure.mitigation && sp.pressure.mitigation !== "none") {
        rows.push(["Mitigation", `${sp.pressure.mitigation} (${sp.pressure.cause || "-"})`]);
      }
    }
    if (sp.kind === "tool_call") {
      rows.push(["Effect", sp.effect || "-"]);
      rows.push([
        "Outcome",
        sp.denied ? "Denied" : sp.is_error ? "Error" : sp.invoked ? "Invoked OK" : "Not invoked",
      ]);
      if (sp.auto_approved) rows.push(["Approval", "Auto-approved (session grant)"]);
      else if (sp.approval_mode) rows.push(["Approval", `Auto-approved (mode: ${sp.approval_mode})`]);
      rows.push(["Output size", `${sp.content_bytes || 0} bytes${sp.truncated ? " (truncated)" : ""}`]);
      if (sp.delegated_model) rows.push(["Delegated model", sp.delegated_model]);
    }
    if (sp.kind === "context_assembly") {
      rows.push(["Subjects", `${sp.rendered || 0} rendered / ${sp.omitted || 0} omitted of ${sp.subjects || 0}`]);
      rows.push(["Token budget", `${sp.used_tokens || 0} used / ${sp.free_tokens || 0} free (max ${sp.max_tokens || 0})`]);
    }

    const kvNodes = [];
    for (const [k, v] of rows) {
      kvNodes.push(el("dt", { text: k }), el("dd", { className: "mono", text: v }));
    }
    spanInspKV.replaceChildren(...kvNodes);

    // Cross-tab composite-key link to Ops when model span carries provider/backend_model
    const links = [];
    if (sp.provider && sp.backend_model && typeof onNavigate === "function") {
      links.push(
        el("button", {
          className: "inline-link",
          text: "Inspect model in Ops →",
          attrs: { type: "button" },
          events: {
            click: () =>
              onNavigate(
                buildHashRoute("ops", {
                  configured: "1",
                  provider: sp.provider,
                  model: sp.backend_model,
                })
              ),
          },
        })
      );
      links.push(
        el("button", {
          className: "inline-link",
          text: "Inspect provider in Profiles →",
          attrs: { type: "button" },
          events: {
            click: () => onNavigate(buildHashRoute("profiles", { profile: "active", provider: sp.provider })),
          },
        })
      );
    }
    spanOpsLinkRow.replaceChildren(...links);
    spanOpsLinkRow.hidden = links.length === 0;
  }

  function renderReceipts(receipts, disp) {
    setTextIfChanged(receiptsScopeEl, disp.receipts_scope_notice || receipts?.scope_notice || "");
    setClassIfChanged(receiptsBanner, disp.receipts_tone ? `insight-bar ${disp.receipts_tone}` : "insight-bar");
    setTextIfChanged(receiptsHeadlineEl, disp.receipts_headline || "Workspace mutation receipts");
    setTextIfChanged(receiptsSummaryEl, disp.receipts_summary || "");

    const ks = receipts?.key_state || "unavailable";
    const kLabel =
      ks === "available"
        ? "Verifier key ready"
        : receipts?.key_code
        ? `Key: ${receipts.key_code}`
        : `Key: ${ks}`;
    setClassIfChanged(receiptsKeyPill, ks === "available" ? "pill ok" : "pill warn");
    setTextIfChanged(receiptsKeyPill, kLabel);

    const rows = Array.isArray(receipts?.receipts) ? receipts.receipts : [];
    if (rows.length === 0) {
      receiptsTbody.replaceChildren(
        el(
          "tr",
          {},
          el("td", {
            className: "muted",
            attrs: { colspan: "6" },
            text: disp.receipts_summary || "No mutation receipts in the current workspace ledger.",
          })
        )
      );
      return;
    }

    const trs = rows.map((rec) => {
      const badge = receiptStatusBadge(rec.status);
      const opText = rec.undo_of ? `${rec.operation} (undo of ${rec.undo_of.slice(0, 10)}…)` : rec.operation;
      const hashText = `${rec.agent_id_short ? rec.agent_id_short + " · " : ""}${rec.before_hash_short || "-"} → ${rec.after_hash_short || "-"}`;
      return el(
        "tr",
        {},
        el("td", { className: "mono num", attrs: { "data-label": "Seq" }, text: String(rec.sequence) }),
        el("td", { className: "mono", attrs: { "data-label": "Mutation ID" }, text: rec.mutation_id }),
        el("td", { className: "mono secondary", attrs: { "data-label": "Timestamp" }, text: rec.timestamp || "-" }),
        el("td", { attrs: { "data-label": "Operation" }, text: opText }),
        el("td", { attrs: { "data-label": "Verification" } }, el("span", { className: badge.cls, text: badge.label })),
        el("td", { className: "mono muted", attrs: { "data-label": "Agent / Hashes" }, text: hashText })
      );
    });
    receiptsTbody.replaceChildren(...trs);
  }

  function renderCurrent() {
    if (!latestData) return;
    const tel = latestData.telemetry || {};
    const disp = latestData.display || {};
    const receipts = latestData.receipts || {};

    setTextIfChanged(summaryLine, disp.summary_line || "");
    setTextIfChanged(scopeNoticeText, disp.telemetry_scope_notice || tel.scope_notice || "");
    setTextIfChanged(tracesDisclosureBox, disp.traces_disclosure || "");

    if (modelFilter) {
      filterNotice.hidden = false;
      const label = [modelFilter.provider, modelFilter.model].filter(Boolean).join("/");
      setTextIfChanged(filterChipText, `Filtered runs touching ${label}`);
    } else {
      filterNotice.hidden = true;
    }

    const runs = visibleRuns();
    if (pendingRoute) {
      if (pendingRoute.run && runs.some((r) => r.run_id === pendingRoute.run)) {
        selectedRunId = pendingRoute.run;
      }
      if (pendingRoute.span) {
        selectedSpanId = pendingRoute.span;
      }
      pendingRoute = null;
    }

    if (runs.length === 0) {
      emptyRunsMsg.hidden = false;
      setTextIfChanged(
        emptyRunsMsg,
        modelFilter
          ? "No retained telemetry runs match this model filter."
          : disp.summary_line || "No telemetry runs recorded yet."
      );
      runStrip.replaceChildren();
      findingBar.hidden = true;
      runDetailSplit.hidden = true;
    } else {
      emptyRunsMsg.hidden = true;
      const selected = findSelectedRun();
      selectedRunId = selected.run_id;

      const cards = runs.map((r) => {
        const st = runStatusPill(r.status);
        const isSel = r.run_id === selectedRunId;
        return el(
          "button",
          {
            className: "run-card",
            attrs: { type: "button", "aria-pressed": isSel ? "true" : "false" },
            events: {
              click: () => {
                selectedRunId = r.run_id;
                selectedSpanId = null;
                renderCurrent();
              },
            },
          },
          el(
            "div",
            { className: "run-card-head" },
            el("span", { className: "mono", text: r.run_id }),
            el("span", { className: st.cls, text: st.label })
          ),
          el(
            "div",
            { className: "run-card-meta" },
            el("span", { text: fmtDuration(r.duration_ms) }),
            el("span", { text: `${r.steps} step${r.steps === 1 ? "" : "s"}` }),
            el("span", { text: `${r.tool_calls} tool${r.tool_calls === 1 ? "" : "s"}` }),
            el("span", { text: `peak ${fmtPct(r.max_used_pct)}` }),
            r.cold_load_events > 0 ? el("span", { className: "pill warn", text: "Ops load" }) : null
          ),
          r.primary_model ? el("div", { className: "mono muted", text: r.primary_model }) : null
        );
      });
      runStrip.replaceChildren(...cards);

      const rd = findSelectedRunDisplay();
      findingBar.hidden = false;
      const tone = toneClass(rd?.tone);
      setClassIfChanged(findingBar, tone ? `insight-bar ${tone}` : "insight-bar");
      setTextIfChanged(findingLead, rd?.headline ? `${rd.headline}:` : "What this run did:");
      setTextIfChanged(findingText, rd?.finding_text || "");

      runDetailSplit.hidden = false;
      const timingExtra = selected.correlation_note ? ` ${selected.correlation_note}` : "";
      setTextIfChanged(timingNoticeEl, (rd?.timing_notice || "") + timingExtra);
      setTextIfChanged(cacheLegendEl, rd?.cache_text ? `Cache: ${rd.cache_text}` : "");

      renderSpanInspector(selected);
      const spans = selected.spans || [];
      spanSelect.disabled = spans.length === 0;
      spanSelect.replaceChildren(...spans.map(sp => el("option", {
        text: "Step " + sp.step + " · " + (sp.label || sp.kind),
        attrs: { value: sp.span_id },
      })));
      spanSelect.value = selectedSpanId || "";
      askBtn.disabled = !rd?.ask_golem_command;
      waterfallHost.replaceChildren(
        renderWaterfallSvg(selected, selectedSpanId, (spanId) => {
          selectedSpanId = spanId;
          renderCurrent();
        })
      );
      pressureHost.replaceChildren(renderPressureCacheSvg(selected));
    }

    renderReceipts(receipts, disp);
  }

  function render(data) {
    latestData = data || {};
    renderCurrent();
  }

  function applyRoute(params) {
    if (!params) return;
    const provider = params.get("provider") || "";
    const model = params.get("model") || "";
    const run = params.get("run") || "";
    const span = params.get("span") || "";
    if (provider || model) {
      modelFilter = { provider, model };
    } else if (run) {
      modelFilter = null;
    }
    if (run || span) {
      pendingRoute = { run, span };
    }
    if (latestData) {
      renderCurrent();
    }
  }

  function buildMarkdownReport() {
    const rd = findSelectedRunDisplay();
    if (rd?.markdown_report) {
      return rd.markdown_report;
    }
    return latestData?.display?.default_markdown_report || "# Golem Workbench — Runs Report (Redacted)\n\nNo run telemetry loaded.";
  }

  return {
    root,
    render,
    applyRoute,
    buildMarkdownReport,
  };
}
