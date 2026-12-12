// Tab 3 (Profiles & Recipes): Active config, Curated/User profiles catalog,
// offline Ops route-health overlay, strictly in-memory What-if outage simulator,
// metadata-only Slash Recipes, and bounded /consult status over GET /api/v1/config.
// Zero HTML-string parsing; textContent + createElementNS only.

import {
  el,
  svgEl,
  setTextIfChanged,
  setClassIfChanged,
  helpTerm,
  buildHashRoute,
} from "../dom.js";

function provenanceBadge(prov) {
  switch (prov) {
    case "active":
      return { cls: "pill accent", label: "Active" };
    case "curated":
      return { cls: "pill ok", label: "Curated" };
    case "user":
      return { cls: "pill", label: "User" };
    default:
      return { cls: "pill", label: prov || "Profile" };
  }
}

function healthBadge(health, label, simulated) {
  let cls = "pill";
  switch (health) {
    case "primary_reachable":
      cls = "pill ok";
      break;
    case "fallback_available":
    case "remote_grant_required":
      cls = "pill warn";
      break;
    case "blocked":
      cls = "pill err";
      break;
    default:
      cls = "pill";
  }
  return {
    cls,
    label: simulated ? `(Simulated) ${label}` : label,
  };
}

function effectiveHopReachability(hop, simulatedDown) {
  if (simulatedDown.size > 0 && simulatedDown.has(hop.provider)) {
    return "unreachable";
  }
  return hop.reachability || "unknown";
}

function computeEffectiveRouteHealth(role, simulatedDown) {
  if (simulatedDown.size === 0) {
    return { health: role.health || "unknown", label: role.health_label || "Unknown" };
  }
  const chain = Array.isArray(role.chain) ? role.chain : [];
  if (chain.length === 0) {
    return { health: "unknown", label: "Unknown (not observed)" };
  }
  const primaryReach = effectiveHopReachability(chain[0], simulatedDown);
  if (primaryReach === "ok") {
    return { health: "primary_reachable", label: "Primary reachable" };
  }
  if (primaryReach === "remote_grant_required") {
    return { health: "remote_grant_required", label: "Remote grant required" };
  }
  if (primaryReach === "unreachable") {
    for (let i = 1; i < chain.length; i++) {
      if (effectiveHopReachability(chain[i], simulatedDown) === "ok") {
        return { health: "fallback_available", label: "Fallback available" };
      }
    }
    for (let i = 1; i < chain.length; i++) {
      const fbReach = effectiveHopReachability(chain[i], simulatedDown);
      if (fbReach === "unreachable") {
        continue;
      }
      if (fbReach === "remote_grant_required") {
        return { health: "remote_grant_required", label: "Remote grant required" };
      }
      return { health: "unknown", label: "Unknown (not observed)" };
    }
    return { health: "blocked", label: "Blocked (unreachable)" };
  }
  return { health: "unknown", label: "Unknown (not observed)" };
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

function renderRouteFlowSvg(profile, simulatedDown, focusTarget, onFocusTarget) {
  const roles = Array.isArray(profile?.roles) ? profile.roles : [];
  const providers = Array.isArray(profile?.providers) ? profile.providers : [];
  if (roles.length === 0 || providers.length === 0) {
    return el("p", {
      className: "section-desc",
      text: "No role routes or providers defined in this profile.",
    });
  }

  const w = 960;
  const rowCount = Math.max(roles.length, providers.length);
  const rowH = 44;
  const padT = 18;
  const padB = 18;
  const h = padT + rowCount * rowH + padB;
  const roleX = 20;
  const roleW = 240;
  const provX = 680;
  const provW = 260;

  const roleY = new Map();
  roles.forEach((r, idx) => {
    roleY.set(r.use_case, padT + idx * rowH + rowH / 2);
  });
  const provY = new Map();
  providers.forEach((p, idx) => {
    provY.set(p.name, padT + idx * rowH + rowH / 2);
  });

  // Compute highlighted sets when a role or provider node is clicked.
  const activeRoles = new Set();
  const activeProvs = new Set();
  if (focusTarget?.kind === "role") {
    activeRoles.add(focusTarget.id);
    const r = roles.find((item) => item.use_case === focusTarget.id);
    for (const hop of r?.chain || []) {
      activeProvs.add(hop.provider);
    }
  } else if (focusTarget?.kind === "provider") {
    activeProvs.add(focusTarget.id);
    for (const r of roles) {
      if ((r.chain || []).some((hop) => hop.provider === focusTarget.id)) {
        activeRoles.add(r.use_case);
      }
    }
  }
  const hasFocus = Boolean(focusTarget);

  const svg = svgEl("svg", {
    class: "svg-frame",
    viewBox: `0 0 ${w} ${h}`,
    role: "img",
    "aria-label": `Route and fallback flow diagram for ${profile.label || profile.id} (${roles.length} roles to ${providers.length} providers)`,
  });

  // Edges first
  for (const r of roles) {
    const y1 = roleY.get(r.use_case);
    for (const hop of r.chain || []) {
      const y2 = provY.get(hop.provider);
      if (y1 === undefined || y2 === undefined) continue;
      const reach = effectiveHopReachability(hop, simulatedDown);
      const isHighlighted =
        !hasFocus ||
        (focusTarget.kind === "role" && focusTarget.id === r.use_case) ||
        (focusTarget.kind === "provider" && focusTarget.id === hop.provider);

      let stroke = "var(--border)";
      if (reach === "ok") stroke = "var(--ok)";
      else if (reach === "unreachable") stroke = "var(--err)";
      else if (reach === "remote_grant_required") stroke = "var(--warn)";

      const mx = (roleX + roleW + provX) / 2;
      svg.appendChild(
        svgEl("path", {
          d: `M ${roleX + roleW} ${y1.toFixed(1)} C ${mx.toFixed(1)} ${y1.toFixed(1)}, ${mx.toFixed(1)} ${y2.toFixed(1)}, ${provX} ${y2.toFixed(1)}`,
          fill: "none",
          stroke,
          "stroke-width": isHighlighted ? (hop.is_fallback ? 1.5 : 2.2) : 1,
          "stroke-dasharray": hop.is_fallback ? "5 3" : undefined,
          opacity: isHighlighted ? 1 : 0.22,
        })
      );
    }
  }

  // Left column: Role nodes
  for (const r of roles) {
    const cy = roleY.get(r.use_case);
    const eff = computeEffectiveRouteHealth(r, simulatedDown);
    const isSel = focusTarget?.kind === "role" && focusTarget.id === r.use_case;
    const isLit = !hasFocus || activeRoles.has(r.use_case);

    let border = "var(--border)";
    if (eff.health === "primary_reachable") border = "var(--ok)";
    else if (eff.health === "fallback_available" || eff.health === "remote_grant_required") border = "var(--warn)";
    else if (eff.health === "blocked") border = "var(--err)";

    const g = svgEl("g", { cursor: "pointer", opacity: isLit ? 1 : 0.4 });
    g.addEventListener("click", () =>
      onFocusTarget(isSel ? null : { kind: "role", id: r.use_case })
    );
    g.appendChild(
      svgEl("rect", {
        x: roleX,
        y: (cy - 15).toFixed(1),
        width: roleW,
        height: 30,
        rx: 4,
        fill: isSel ? "var(--accent-bg)" : "var(--surface)",
        stroke: isSel ? "var(--accent)" : border,
        "stroke-width": isSel ? 2 : 1,
      })
    );
    const text = `${r.use_case} → ${r.primary_model || r.primary || "-"}`;
    const shortText = text.length > 30 ? text.slice(0, 29) + "…" : text;
    g.appendChild(
      svgEl("text", {
        x: roleX + 10,
        y: (cy + 4).toFixed(1),
        fill: "var(--text)",
        "font-size": 11.5,
        "font-family": "var(--font-mono)",
        text: shortText,
      })
    );
    svg.appendChild(g);
  }

  // Right column: Provider nodes
  for (const p of providers) {
    const cy = provY.get(p.name);
    const isSimDown = simulatedDown.has(p.name);
    const isSel = focusTarget?.kind === "provider" && focusTarget.id === p.name;
    const isLit = !hasFocus || activeProvs.has(p.name);

    let border = "var(--border)";
    let stateLabel = p.ops_state || "unknown";
    if (isSimDown) {
      border = "var(--err)";
      stateLabel = "SIMULATED DOWN";
    } else if (p.ops_state === "ok") {
      border = "var(--ok)";
      stateLabel = "ok";
    } else if (p.ops_state === "unreachable") {
      border = "var(--err)";
    } else if (!p.loopback) {
      border = "var(--warn)";
      stateLabel = "remote";
    }

    const g = svgEl("g", { cursor: "pointer", opacity: isLit ? 1 : 0.4 });
    g.addEventListener("click", () =>
      onFocusTarget(isSel ? null : { kind: "provider", id: p.name })
    );
    g.appendChild(
      svgEl("rect", {
        x: provX,
        y: (cy - 15).toFixed(1),
        width: provW,
        height: 30,
        rx: 4,
        fill: isSimDown ? "var(--err-bg)" : isSel ? "var(--accent-bg)" : "var(--surface)",
        stroke: isSel ? "var(--accent)" : border,
        "stroke-width": isSel ? 2 : 1,
      })
    );
    g.appendChild(
      svgEl("text", {
        x: provX + 10,
        y: (cy + 4).toFixed(1),
        fill: isSimDown ? "var(--err)" : "var(--text)",
        "font-size": 11.5,
        "font-family": "var(--font-mono)",
        "font-weight": isSimDown ? 600 : 400,
        text: `${p.name} (${stateLabel})`,
      })
    );
    svg.appendChild(g);
  }

  return svg;
}

export function createProfilesTab({ onRefresh = null, onShareReport = null, onAnnounce = null, onNavigate = null } = {}) {
  const root = el("div", { className: "tab-panel", attrs: { id: "profiles-tab-root" } });

  let latestData = null;
  let selectedProfileId = "active";
  let focusTarget = null; // { kind: "role" | "provider", id: string } | null
  // Strictly in-memory browser-only What-if outage simulator (zero persistence, zero HTTP).
  const simulatedDown = new Set();

  // Header
  const summaryLine = el("p", { className: "section-desc", text: "Loading profiles, recipes, and /consult status..." });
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

  const diagBannerHost = el("div");
  const stage2Banner = el("div", { className: "notice-bar" });

  // Finding bar
  const findingLead = el("span", { className: "insight-lead", text: "Route impact:" });
  const findingText = el("span");
  const findingBar = el(
    "div",
    { className: "insight-bar" },
    el("div", {}, findingLead, " ", findingText),
    el("div", { className: "section-actions" }, shareBtn)
  );

  // Left: profile list
  const profileList = el("div", { className: "profile-list", attrs: { role: "region", "aria-label": "Available profiles" } });

  // Right: selected profile detail
  const profHeading = el("h2", { text: "Active models.json" });
  const profMeta = el("p", { className: "section-desc" });
  const profWarnBox = el("div", { className: "notice-bar warn" });
  profWarnBox.hidden = true;

  // What-if simulator bar
  const whatIfTogglesHost = el("div", { className: "section-actions" });
  const whatIfSimPill = el("span", {
    className: "pill sim",
    text: "(Simulated — live backends untouched)",
  });
  whatIfSimPill.hidden = true;
  const resetSimBtn = el("button", {
    className: "ghost-btn",
    text: "Reset simulation",
    attrs: { type: "button" },
    events: {
      click: () => {
        simulatedDown.clear();
        if (typeof onAnnounce === "function") onAnnounce("What-if outage simulation reset");
        renderCurrent();
      },
    },
  });
  resetSimBtn.hidden = true;

  const whatIfBar = el(
    "div",
    { className: "whatif-bar", attrs: { role: "region", "aria-label": "What-if outage simulator" } },
    el("span", {}, helpTerm("What-if outage simulator", "whatIfOutage"), ":"),
    whatIfTogglesHost,
    whatIfSimPill,
    resetSimBtn
  );

  const flowChartHost = el("div");
  const flowSelect = el("select", {
    attrs: { "aria-label": "Focus route diagram" },
    events: { change: () => {
      focusTarget = flowSelect.value ? JSON.parse(flowSelect.value) : null;
      renderCurrent();
    } },
  });
  const clearFocusBtn = el("button", {
    className: "inline-link",
    text: "Clear blast-radius focus",
    attrs: { type: "button" },
    events: {
      click: () => {
        focusTarget = null;
        renderCurrent();
      },
    },
  });
  clearFocusBtn.hidden = true;

  // Role routing table
  const rolesTbody = el("tbody");
  const providersTbody = el("tbody");
  const cliRowHost = el("div", { className: "cli-row" });

  // Disabled Stage 2 affordances
  const stage2Actions = el(
    "div",
    { className: "section-actions" },
    el("button", {
      className: "stage2-disabled-btn",
      text: "Apply profile (Stage 2)",
      attrs: { type: "button", disabled: true, title: "Stage 1 Workbench is strictly read-only" },
    }),
    el("button", {
      className: "stage2-disabled-btn",
      text: "Edit routes (Stage 2)",
      attrs: { type: "button", disabled: true, title: "Stage 1 Workbench is strictly read-only" },
    })
  );

  const profileDetail = el(
    "div",
    { className: "chart-stack" },
    el(
      "div",
      { className: "section-head" },
      el("div", {}, profHeading, profMeta),
      stage2Actions
    ),
    profWarnBox,
    whatIfBar,
    el(
      "div",
      { className: "chart-card" },
      el(
        "div",
        { className: "chart-card-head" },
        el("h3", {}, helpTerm("Route & fallback flow", "routeHealth")),
        clearFocusBtn
      ),
      el("label", {}, "Focus route diagram ", flowSelect),
      flowChartHost
    ),
    el(
      "div",
      { className: "surface-box" },
      el(
        "div",
        { className: "table-wrap", attrs: { tabindex: "0", role: "region", "aria-label": "Role routing table" } },
        el(
          "table",
          { className: "data-table stackable" },
          el(
            "thead",
            {},
            el(
              "tr",
              {},
              el("th", { text: "Use case" }),
              el("th", { text: "Primary model" }),
              el("th", { text: "Fallbacks" }),
              el("th", {}, helpTerm("Auth ref", "authRef")),
              el("th", {}, helpTerm("Live route health", "routeHealth")),
              el("th", { text: "Action" })
            )
          ),
          rolesTbody
        )
      )
    ),
    el(
      "div",
      { className: "surface-box" },
      el(
        "div",
        { className: "table-wrap", attrs: { tabindex: "0", role: "region", "aria-label": "Profile providers" } },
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
              el("th", { text: "API format" }),
              el("th", {}, helpTerm("Auth ref", "authRef")),
              el("th", { text: "Ops reachability" })
            )
          ),
          providersTbody
        )
      )
    ),
    cliRowHost
  );

  // Slash Recipes & /consult sections
  const recipesSummaryEl = el("p", { className: "section-desc" });
  const recipesTbody = el("tbody");
  const recipeProblemsHost = el("div");
  const recipesSection = el(
    "section",
    { className: "section" },
    el(
      "div",
      { className: "section-head" },
      el("h2", {}, helpTerm("Slash Recipes", "slashRecipes")),
      recipesSummaryEl
    ),
    recipeProblemsHost,
    el(
      "div",
      { className: "surface-box" },
      el(
        "div",
        { className: "table-wrap", attrs: { tabindex: "0", role: "region", "aria-label": "Slash recipes" } },
        el(
          "table",
          { className: "data-table stackable" },
          el(
            "thead",
            {},
            el(
              "tr",
              {},
              el("th", { text: "Command" }),
              el("th", { text: "Description" }),
              el("th", { text: "Model hint" }),
              el("th", { text: "Inputs" })
            )
          ),
          recipesTbody
        )
      )
    )
  );

  const consultStatusPill = el("span", { className: "pill" });
  const consultDiagBox = el("div", { className: "notice-bar warn" });
  consultDiagBox.hidden = true;
  const consultTbody = el("tbody");
  const consultSection = el(
    "section",
    { className: "section" },
    el(
      "div",
      { className: "section-head" },
      el("h2", {}, helpTerm("/consult Adapters", "consultStatus"), " ", consultStatusPill)
    ),
    consultDiagBox,
    el(
      "div",
      { className: "surface-box" },
      el(
        "div",
        { className: "table-wrap", attrs: { tabindex: "0", role: "region", "aria-label": "Consult adapters" } },
        el(
          "table",
          { className: "data-table stackable" },
          el(
            "thead",
            {},
            el(
              "tr",
              {},
              el("th", { text: "Name" }),
              el("th", { text: "Adapter / Model" }),
              el("th", { text: "Transport" }),
              el("th", { text: "Limits" }),
              el("th", { text: "Trust & Pinning" })
            )
          ),
          consultTbody
        )
      )
    )
  );

  const topSection = el(
    "section",
    { className: "section" },
    el(
      "div",
      { className: "section-head" },
      el("h1", { text: "Profiles & Recipes" }),
      el("div", { className: "section-actions" }, refreshBtn)
    ),
    summaryLine,
    diagBannerHost,
    stage2Banner,
    findingBar,
    el("div", { className: "profile-grid" }, profileList, profileDetail)
  );

  root.append(topSection, el("div", { className: "two-col-sections" }, recipesSection, consultSection));

  function findSelectedProfile() {
    const list = Array.isArray(latestData?.profiles?.profiles) ? latestData.profiles.profiles : [];
    return list.find((p) => p.id === selectedProfileId) || list[0] || null;
  }

  function renderProfileFinding(prof, disp) {
    const isSim = simulatedDown.size > 0;
    if (!isSim && prof?.id === "active") {
      setClassIfChanged(findingBar, disp.tone ? `insight-bar ${disp.tone}` : "insight-bar");
      setTextIfChanged(findingLead, disp.headline ? `${disp.headline}:` : "Route impact:");
      setTextIfChanged(findingText, disp.finding_text || "");
      return;
    }
    const roles = Array.isArray(prof?.roles) ? prof.roles : [];
    let blocked = 0;
    let fallback = 0;
    let ok = 0;
    let remote = 0;
    let unknown = 0;
    for (const r of roles) {
      const eff = computeEffectiveRouteHealth(r, simulatedDown);
      if (eff.health === "blocked") blocked++;
      else if (eff.health === "fallback_available") fallback++;
      else if (eff.health === "primary_reachable") ok++;
      else if (eff.health === "remote_grant_required") remote++;
      else unknown++;
    }
    const prefix = isSim ? "(Simulated — live backends untouched) " : `${prof?.label || "Profile"}: `;
    const tone = blocked > 0 ? "err" : fallback > 0 ? "warn" : ok > 0 ? "ok" : "";
    const parts = [
      `${ok} primary reachable`,
      `${fallback} fallback available`,
      `${blocked} blocked`,
    ];
    if (remote > 0) parts.push(`${remote} remote grant required`);
    if (unknown > 0) parts.push(`${unknown} unknown`);
    setClassIfChanged(findingBar, tone ? `insight-bar ${tone}` : "insight-bar");
    setTextIfChanged(findingLead, `${prefix}Route impact:`);
    setTextIfChanged(
      findingText,
      `${parts.join(" · ")} across ${roles.length} use case(s).`
    );
  }

  function renderAuthCell(provider) {
    if (!provider) return el("span", { className: "muted", text: "-" });
    if (provider.auth_kind === "env_ref" && Array.isArray(provider.env_refs) && provider.env_refs.length > 0) {
      const nodes = [];
      for (const ref of provider.env_refs) {
        nodes.push(
          el("span", {
            className: ref.env_set ? "pill ok mono" : "pill warn mono",
            text: `\${${ref.name}} ${ref.env_set ? "set" : "unset"}`,
          })
        );
      }
      return el("div", { className: "section-actions" }, ...nodes);
    }
    if (provider.auth_kind === "literal_redacted") {
      return el("span", { className: "pill warn", text: provider.auth_label || "Literal key (redacted)" });
    }
    return el("span", { className: "muted", text: provider.auth_label || "None" });
  }

  function renderRecipes(recipes) {
    const list = Array.isArray(recipes?.recipes) ? recipes.recipes : [];
    const probs = Array.isArray(recipes?.problems) ? recipes.problems : [];
    let desc = `${list.length} valid slash recipe(s) (metadata only; templates & defaults withheld).`;
    if (recipes?.recipes_truncated) desc += " Truncated at 128 recipes.";
    if (recipes?.state === "not_present") desc = "No commands directory found yet.";
    if (recipes?.state === "dir_unreadable") desc = "Commands directory could not be read.";
    setTextIfChanged(recipesSummaryEl, desc);

    if (probs.length > 0) {
      const items = probs.map((p) => {
        const who = p.filename ? `${p.filename}: ` : "";
        const namePart = p.name ? ` (/${p.name})` : "";
        return el("div", { className: "notice-bar warn", text: `Recipe problem: ${who}${p.code}${namePart}` });
      });
      recipeProblemsHost.replaceChildren(...items);
    } else {
      recipeProblemsHost.replaceChildren();
    }

    if (list.length === 0) {
      recipesTbody.replaceChildren(
        el("tr", {}, el("td", { className: "muted", attrs: { colspan: "4" }, text: "No valid slash recipes loaded." }))
      );
      return;
    }

    const trs = list.map((r) => {
      const hintParts = [];
      if (r.model_hint?.role) hintParts.push(`role:${r.model_hint.role}`);
      if (r.model_hint?.use_case) hintParts.push(`use_case:${r.model_hint.use_case}`);
      const inputs = (r.inputs || []).map((inp) =>
        el("span", {
          className: inp.required ? "pill accent mono" : "pill mono",
          text: inp.required ? `<${inp.name}>` : `[${inp.name}]`,
          attrs: { title: inp.description || "" },
        })
      );
      return el(
        "tr",
        {},
        el("td", { className: "mono", attrs: { "data-label": "Command" }, text: r.usage || `/${r.name}` }),
        el("td", { attrs: { "data-label": "Description" }, text: r.description || "-" }),
        el("td", { className: "mono muted", attrs: { "data-label": "Model hint" }, text: hintParts.join(" ") || "-" }),
        el(
          "td",
          { attrs: { "data-label": "Inputs" } },
          inputs.length > 0 ? el("div", { className: "section-actions" }, ...inputs) : el("span", { className: "muted", text: "none" })
        )
      );
    });
    recipesTbody.replaceChildren(...trs);
  }

  function renderConsult(consult) {
    const status = consult?.status || "disabled";
    setClassIfChanged(
      consultStatusPill,
      status === "ok" ? "pill ok" : status === "error" ? "pill err" : "pill"
    );
    setTextIfChanged(consultStatusPill, status);

    if (consult?.diagnostic) {
      consultDiagBox.hidden = false;
      const idxText =
        consult.diagnostic.consultant_index >= 0 ? `consultant #${consult.diagnostic.consultant_index}: ` : "";
      setTextIfChanged(consultDiagBox, `Consult config diagnostic: ${idxText}${consult.diagnostic.rule}`);
    } else {
      consultDiagBox.hidden = true;
    }

    const list = Array.isArray(consult?.consultants) ? consult.consultants : [];
    if (list.length === 0) {
      consultTbody.replaceChildren(
        el(
          "tr",
          {},
          el("td", {
            className: "muted",
            attrs: { colspan: "5" },
            text:
              status === "disabled"
                ? "/consult is disabled (no consultants.json configured)."
                : "No valid consultants loaded.",
          })
        )
      );
      return;
    }

    const trs = list.map((c) => {
      const trustBadges = [
        el("span", {
          className: c.sha256_pinned ? "pill ok" : "pill warn",
          text: c.sha256_pinned ? "SHA-256 pinned" : "Unpinned binary",
        }),
      ];
      if (c.trusted_process_egress) {
        trustBadges.push(el("span", { className: "pill", text: "egress trusted" }));
      }
      if (c.trusted_vendor_runtime) {
        trustBadges.push(el("span", { className: "pill", text: "vendor runtime" }));
      }
      if (c.disabled_mcp_servers_count > 0) {
        trustBadges.push(el("span", { className: "pill", text: `${c.disabled_mcp_servers_count} MCP disabled` }));
      }
      return el(
        "tr",
        {},
        el("td", { className: "mono", attrs: { "data-label": "Name" }, text: c.name }),
        el("td", { className: "mono", attrs: { "data-label": "Adapter / Model" }, text: `${c.adapter} / ${c.model}` }),
        el("td", { className: "mono", attrs: { "data-label": "Transport" }, text: c.transport || "exec" }),
        el("td", {
          className: "mono muted",
          attrs: { "data-label": "Limits" },
          text: `${c.timeout_seconds}s · ${Math.round((c.max_output_bytes || 0) / 1024)} KiB`,
        }),
        el("td", { attrs: { "data-label": "Trust & Pinning" } }, el("div", { className: "section-actions" }, ...trustBadges))
      );
    });
    consultTbody.replaceChildren(...trs);
  }

  function renderCurrent() {
    if (!latestData) return;
    const active = latestData.active || {};
    const catalog = latestData.profiles || {};
    const disp = latestData.display || {};

    setTextIfChanged(summaryLine, disp.summary_line || "");
    setTextIfChanged(stage2Banner, disp.stage2_note || "");

    const banners = [];
    if (active.reload_diagnostic) {
      const sub = active.reload_diagnostic.subject ? ` (${active.reload_diagnostic.subject})` : "";
      banners.push(
        el("div", {
          className: "notice-bar warn",
          text: `Live reload diagnostic: ${active.reload_diagnostic.code}${sub} — serving last-good models.json.`,
        })
      );
    }
    if (catalog.store_diagnostic) {
      banners.push(
        el("div", {
          className: "notice-bar warn",
          text: `User profile store diagnostic (${catalog.store_diagnostic.code}): curated profiles remain available.`,
        })
      );
    }
    diagBannerHost.replaceChildren(...banners);

    const profiles = Array.isArray(catalog.profiles) ? catalog.profiles : [];
    const selected = findSelectedProfile();
    if (selected) {
      selectedProfileId = selected.id;
    }

    const listButtons = profiles.map((p) => {
      const badge = provenanceBadge(p.provenance);
      const isSel = selected && p.id === selected.id;
      const revShort = p.revision ? p.revision.slice(0, 8) : "";
      return el(
        "button",
        {
          className: "profile-item",
          attrs: { type: "button", "aria-pressed": isSel ? "true" : "false" },
          events: {
            click: () => {
              selectedProfileId = p.id;
              focusTarget = null;
              simulatedDown.clear();
              renderCurrent();
            },
          },
        },
        el(
          "div",
          { className: "profile-item-head" },
          el("span", { className: "mono", text: p.label || p.id }),
          el("span", { className: badge.cls, text: badge.label })
        ),
        p.description ? el("span", { className: "muted", text: p.description }) : null,
        el(
          "div",
          { className: "section-actions" },
          revShort ? el("span", { className: "mono muted", text: `rev ${revShort}` }) : null,
          p.read_only ? el("span", { className: "pill warn", text: "Read-only (duplicate keys)" }) : null,
          p.load_error ? el("span", { className: "pill err", text: `Error: ${p.load_error.code}` }) : null
        )
      );
    });
    profileList.replaceChildren(...listButtons);

    if (selected) {
      setTextIfChanged(profHeading, selected.label || selected.id);
      const revPart = selected.revision ? `rev ${selected.revision.slice(0, 8)} · ` : "";
      setTextIfChanged(
        profMeta,
        `${revPart}${selected.provenance} profile · ${(selected.providers || []).length} provider(s) · ${(selected.roles || []).length} role route(s)`
      );

      if (selected.load_error) {
        profWarnBox.hidden = false;
        const subj = selected.load_error.subject ? ` (${selected.load_error.subject})` : "";
        setTextIfChanged(profWarnBox, `Profile failed to load: ${selected.load_error.code}${subj}`);
      } else if (selected.read_only && selected.read_only_diagnostic) {
        profWarnBox.hidden = false;
        setTextIfChanged(
          profWarnBox,
          `Duplicate JSON keys detected (${selected.read_only_diagnostic.code}); treated as read-only.`
        );
      } else {
        profWarnBox.hidden = true;
      }

      renderProfileFinding(selected, disp);

      // What-if simulator toggles for local providers
      const localProviders = (selected.providers || []).filter((p) => p.loopback);
      const toggleNodes = localProviders.map((p) => {
        const down = simulatedDown.has(p.name);
        return el("button", {
          className: "whatif-toggle",
          text: down ? `${p.name}: simulated down` : `Simulate ${p.name} down`,
          attrs: { type: "button", "aria-pressed": down ? "true" : "false" },
          events: {
            click: () => {
              if (simulatedDown.has(p.name)) {
                simulatedDown.delete(p.name);
              } else {
                simulatedDown.add(p.name);
              }
              renderCurrent();
            },
          },
        });
      });
      if (toggleNodes.length === 0) {
        whatIfTogglesHost.replaceChildren(el("span", { className: "muted", text: "No local providers in this profile." }));
      } else {
        whatIfTogglesHost.replaceChildren(...toggleNodes);
      }
      const hasSim = simulatedDown.size > 0;
      whatIfSimPill.hidden = !hasSim;
      resetSimBtn.hidden = !hasSim;

      clearFocusBtn.hidden = !focusTarget;
      const targets = [
        ...(selected.roles || []).map(r => ({ kind: "role", id: r.use_case })),
        ...(selected.providers || []).map(p => ({ kind: "provider", id: p.name })),
      ];
      flowSelect.replaceChildren(
        el("option", { text: "All routes", attrs: { value: "" } }),
        ...targets.map(t => el("option", { text: t.kind + ": " + t.id, attrs: { value: JSON.stringify(t) } }))
      );
      flowSelect.value = focusTarget ? JSON.stringify(focusTarget) : "";
      flowChartHost.replaceChildren(
        renderRouteFlowSvg(selected, simulatedDown, focusTarget, (nextTarget) => {
          focusTarget = nextTarget;
          renderCurrent();
        })
      );

      // Role routing table
      const provByName = new Map((selected.providers || []).map((p) => [p.name, p]));
      const roles = Array.isArray(selected.roles) ? selected.roles : [];
      if (roles.length === 0) {
        rolesTbody.replaceChildren(
          el("tr", {}, el("td", { className: "muted", attrs: { colspan: "6" }, text: "No role routes configured." }))
        );
      } else {
        const roleRows = roles.map((r) => {
          const eff = computeEffectiveRouteHealth(r, simulatedDown);
          const badge = healthBadge(eff.health, eff.label, hasSim);
          const primProv = provByName.get(r.primary_provider);
          const fbText = (r.fallbacks || []).map((f) => f.selector).join(" → ") || "-";
          const canInspectOps = Boolean(primProv?.loopback && primProv.ops_matched && r.primary_provider && r.primary_model && typeof onNavigate === "function");
          return el(
            "tr",
            {},
            el("td", { className: "mono", attrs: { "data-label": "Use case" }, text: r.use_case }),
            el("td", { className: "mono", attrs: { "data-label": "Primary model" }, text: r.primary || "-" }),
            el("td", { className: "mono muted", attrs: { "data-label": "Fallbacks" }, text: fbText }),
            el("td", { attrs: { "data-label": "Auth ref" } }, renderAuthCell(primProv)),
            el("td", { attrs: { "data-label": "Live route health" } }, el("span", { className: badge.cls, text: badge.label })),
            el(
              "td",
              { attrs: { "data-label": "Action" } },
              canInspectOps
                ? el("button", {
                    className: "inline-link",
                    text: "Inspect in Ops →",
                    attrs: { type: "button" },
                    events: {
                      click: () =>
                        onNavigate(
                          buildHashRoute("ops", {
                            configured: "1",
                            provider: r.primary_provider,
                            model: r.primary_model,
                          })
                        ),
                    },
                  })
                : el("span", { className: "muted", text: "-" })
            )
          );
        });
        rolesTbody.replaceChildren(...roleRows);
      }

      // Providers table
      const provs = Array.isArray(selected.providers) ? selected.providers : [];
      if (provs.length === 0) {
        providersTbody.replaceChildren(
          el("tr", {}, el("td", { className: "muted", attrs: { colspan: "5" }, text: "No providers configured." }))
        );
      } else {
        const provRows = provs.map((p) => {
          const isSimDown = simulatedDown.has(p.name);
          const stateText = isSimDown
            ? "(Simulated) unreachable"
            : p.ops_runtime
            ? `${p.ops_state} (${p.ops_runtime})`
            : p.ops_state;
          const stateCls = isSimDown
            ? "pill err"
            : p.ops_state === "ok"
            ? "pill ok"
            : p.ops_state === "unreachable"
            ? "pill err"
            : "pill";
          return el(
            "tr",
            {},
            el("td", { className: "mono", attrs: { "data-label": "Provider" }, text: p.name }),
            el("td", { className: "mono secondary", attrs: { "data-label": "Endpoint" }, text: p.endpoint || "-" }),
            el("td", { className: "mono", attrs: { "data-label": "API format" }, text: p.api_format || "-" }),
            el("td", { attrs: { "data-label": "Auth ref" } }, renderAuthCell(p)),
            el("td", { attrs: { "data-label": "Ops reachability" } }, el("span", { className: stateCls, text: stateText }))
          );
        });
        providersTbody.replaceChildren(...provRows);
      }
    }

    // CLI copy row
    const cliHints = Array.isArray(disp.cli_commands) ? disp.cli_commands : [];
    const chips = cliHints.map((item) => {
      const btn = el("button", {
        className: "inline-link",
        text: "Copy",
        attrs: { type: "button" },
        events: { click: () => copyText(item.command, btn, "Copy", onAnnounce) },
      });
      return el(
        "span",
        { className: "cli-chip" },
        el("span", { className: "muted", text: item.label + ":" }),
        el("code", { className: "mono", text: item.command }),
        btn
      );
    });
    cliRowHost.replaceChildren(...chips);

    renderRecipes(latestData.recipes || {});
    renderConsult(latestData.consult || {});
  }

  function render(data) {
    latestData = data || {};
    renderCurrent();
  }

  function applyRoute(params) {
    if (!params) return;
    const profile = params.get("profile") || "";
    const role = params.get("role") || "";
    const provider = params.get("provider") || "";
    if (profile) {
      selectedProfileId = profile;
      simulatedDown.clear();
    }
    if (role) {
      focusTarget = { kind: "role", id: role };
    } else if (provider) {
      focusTarget = { kind: "provider", id: provider };
    }
    if (latestData) {
      renderCurrent();
    }
  }

  function buildMarkdownReport() {
    const base =
      latestData?.display?.markdown_report ||
      "# Golem Workbench — Profiles & Recipes Report (Redacted)\n\nNo configuration loaded.";
    if (simulatedDown.size > 0) {
      return `${base}\n\n> **Note:** Browser What-if simulation was active for \`${Array.from(simulatedDown).join(", ")}\` (live backends untouched; table above reflects live Ops state only).`;
    }
    return base;
  }

  return {
    root,
    render,
    applyRoute,
    buildMarkdownReport,
  };
}
