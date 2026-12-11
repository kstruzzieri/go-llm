// Golem Workbench shell application:
// - Owns hashchange re-auth with strict #k=<43-char base64url> matching and sync scrub
// - Tracks monotonic sessionGen to discard late responses (including stale 401s)
// - Stores token in memory first, sessionStorage second (try/catch fallback banner)
// - Preserves deep links before /api/v1/meta loads and mounts only the active tab
// - Maintains per-endpoint AbortController map so tab fetches never cancel Ops polling
// - Polls GET /api/v1/ops/board every 2 s, refreshes /api/v1/config on revision /
//   config_notice / backend-reachability digest changes, and loads /api/v1/runs on demand
// - Wires Light/Dark/System appearance, Pause/Resume, tab-scoped keyboard shortcuts,
//   and dynamic per-tab Share report (.md) popover + footer provenance.

import {
  el,
  setTextIfChanged,
  setClassIfChanged,
  formatAgeMs,
  reconcileKeyed,
  parseHashRoute,
} from "./dom.js";
import { createOpsTab } from "./tabs/ops.js";
import { createRunsTab } from "./tabs/runs.js";
import { createProfilesTab } from "./tabs/profiles.js";

const LAUNCH_HASH_RE = /^#k=([A-Za-z0-9_-]{43})$/;
const SESSION_STORAGE_KEY = "golem.workbench.session";
const SCHEME_STORAGE_KEY = "golem-wb-scheme";
const REDIRECTED_INPUT_HINT = "If terminal input is redirected, restart golem workbench for a new link.";
const POLL_INTERVAL_MS = 2000;
const AGE_TICK_MS = 1000;
const FETCH_TIMEOUT_MS = 5000;
const STALE_POLL_GRACE_MS = 3 * POLL_INTERVAL_MS;
const CLOCK_SKEW_THRESHOLD_MS = 5000;

export function start({ initialSecret = null, initialRoute = "#/ops" } = {}) {
  const modeTag = document.getElementById("mode-tag");
  const ribbonConfig = document.getElementById("ribbon-config");
  const ribbonConfigSource = document.getElementById("ribbon-config-source");
  const ribbonBackends = document.getElementById("ribbon-backends");
  const ribbonAttention = document.getElementById("ribbon-attention");
  const ribbonPollState = document.getElementById("ribbon-poll-state");
  const pauseBtn = document.getElementById("btn-pause");
  const tabBar = document.getElementById("tab-bar");
  const bannersEl = document.getElementById("banners");
  const announcerEl = document.getElementById("live-announcer");
  const mainEl = document.getElementById("main-content");
  const footerEl = document.getElementById("coverage-footer");
  const footerEndpointEl = document.getElementById("footer-endpoint");

  let token = null;
  let lastSubmittedSecret = null;
  let sessionGen = 0;
  let metaLoaded = false;
  let tabs = [
    { id: "ops", label: "Ops" },
    { id: "runs", label: "Runs" },
    { id: "profiles", label: "Profiles & Recipes" },
  ];
  let currentRoute =
    typeof initialRoute === "string" && initialRoute.startsWith("#/")
      ? initialRoute
      : "#/ops";
  let activeTabId = parseHashRoute(currentRoute).tab;
  let mountedTabId = null;
  let pollTimer = null;
  let ageTimer = null;
  let opsInFlight = false;
  const activeAborts = new Map();
  let paused = false;
  let awaitingResumePoll = false;
  let lastReceiptMono = null;
  let lastReceiptWall = null;
  let degradedReason = null; // null | "connection_lost" | "clock_skew"
  let serverTimingUncertain = false;
  let configNotice = null;
  let sessionEnded = false;
  let storageWarning = false;
  let bootstrapError = null;
  let lastBannerSig = "";
  let lastAnnouncedAttentionKey = null;
  let lastOpsCoverageNote = "";
  let configTriggerDigest = "";
  let loadedConfigDigest = "";
  let runsLoaded = false;
  let configLoaded = false;

  function announceMessage(msg) {
    if (!announcerEl) {
      return;
    }
    setTextIfChanged(announcerEl, msg);
  }

  function activeReportMeta() {
    if (activeTabId === "runs") {
      return {
        title: "Share Runs telemetry report (.md)",
        filename: "golem-workbench-runs-report.md",
        markdown: runsTab.buildMarkdownReport(),
      };
    }
    if (activeTabId === "profiles") {
      return {
        title: "Share Profiles & Recipes report (.md)",
        filename: "golem-workbench-profiles-report.md",
        markdown: profilesTab.buildMarkdownReport(),
      };
    }
    return {
      title: "Share Ops snapshot (.md)",
      filename: "golem-workbench-ops-report.md",
      markdown: opsTab.buildMarkdownReport(),
    };
  }

  function openReportPopover() {
    const pop = document.getElementById("report-popover");
    const titleEl = document.getElementById("report-popover-title");
    const preview = document.getElementById("report-preview");
    const copyBtn = document.getElementById("report-copy-btn");
    const rep = activeReportMeta();
    if (titleEl) {
      setTextIfChanged(titleEl, rep.title);
    }
    if (preview) {
      setTextIfChanged(preview, rep.markdown);
    }
    if (copyBtn) {
      setTextIfChanged(copyBtn, "Copy to clipboard");
    }
    if (pop && typeof pop.showPopover === "function") {
      try {
        pop.showPopover();
      } catch {
        // Ignore already-open popover.
      }
    }
  }

  function navigateTo(route) {
    if (typeof route !== "string" || !route.startsWith("#/")) {
      return;
    }
    currentRoute = route;
    if (window.location && window.location.hash !== route) {
      window.location.hash = route;
      // In minimal test harnesses where hash assignment does not fire hashchange,
      // apply immediately; idempotent if hashchange also fires.
      applyRouteState(route);
      return;
    }
    applyRouteState(route);
  }

  const opsTab = createOpsTab({
    onShareReport: openReportPopover,
    onAnnounce: announceMessage,
    onNavigate: navigateTo,
  });

  const runsTab = createRunsTab({
    onRefresh: () => void fetchRuns(),
    onShareReport: openReportPopover,
    onAnnounce: announceMessage,
    onNavigate: navigateTo,
  });

  const profilesTab = createProfilesTab({
    onRefresh: () => void fetchConfig(),
    onShareReport: openReportPopover,
    onAnnounce: announceMessage,
    onNavigate: navigateTo,
  });

  function tabInstance(id) {
    if (id === "runs") return runsTab;
    if (id === "profiles") return profilesTab;
    return opsTab;
  }

  function updateFooterForActiveTab() {
    if (activeTabId === "runs") {
      setTextIfChanged(
        footerEl,
        "Run Telemetry is global user history (telemetry.jsonl); Mutation Receipts are scoped to the current workspace ledger."
      );
      if (footerEndpointEl) setTextIfChanged(footerEndpointEl, "GET /api/v1/runs");
      return;
    }
    if (activeTabId === "profiles") {
      setTextIfChanged(
        footerEl,
        "Read-only catalog & offline Ops route-health projection; credentials, recipe templates, and consultant paths are withheld."
      );
      if (footerEndpointEl) setTextIfChanged(footerEndpointEl, "GET /api/v1/config");
      return;
    }
    if (lastOpsCoverageNote) {
      setTextIfChanged(footerEl, lastOpsCoverageNote);
    }
    if (footerEndpointEl) setTextIfChanged(footerEndpointEl, "GET /api/v1/ops/board");
  }

  function mountActiveTab() {
    if (!token && !mountedTabId) {
      return;
    }
    const inst = tabInstance(activeTabId);
    if (mountedTabId !== activeTabId) {
      mainEl.replaceChildren(inst.root);
      mountedTabId = activeTabId;
    }
    updateFooterForActiveTab();
  }

  function applyRouteState(route) {
    const parsed = parseHashRoute(route);
    activeTabId = parsed.tab;
    renderTabs();
    const inst = tabInstance(activeTabId);
    if (typeof inst.applyRoute === "function") {
      inst.applyRoute(parsed.params);
    }
    if (token && !sessionEnded) {
      mountActiveTab();
      if (activeTabId === "runs") {
        void fetchRuns();
      } else if (activeTabId === "profiles") {
        void fetchConfig();
      }
    }
  }

  function updateBootPlaceholder(msg) {
    if (mountedTabId) {
      return;
    }
    const statusEl = document.getElementById("boot-status");
    if (statusEl) {
      setTextIfChanged(statusEl, msg);
    }
  }

  function persistToken(nextToken) {
    token = nextToken;
    try {
      window.sessionStorage.setItem(SESSION_STORAGE_KEY, nextToken);
      storageWarning = false;
    } catch {
      storageWarning = true;
    }
    renderBanners();
  }

  function loadStoredToken() {
    try {
      return window.sessionStorage.getItem(SESSION_STORAGE_KEY);
    } catch {
      storageWarning = true;
      renderBanners();
      return null;
    }
  }

  function clearToken() {
    token = null;
    metaLoaded = false;
    runsLoaded = false;
    configLoaded = false;
    try {
      window.sessionStorage.removeItem(SESSION_STORAGE_KEY);
    } catch {
      // Ignore blocked storage on cleanup.
    }
  }

  function renderBanners() {
    const specs = [];
    if (storageWarning) {
      specs.push({
        cls: "banner banner-warn",
        role: "status",
        text: "sessionStorage unavailable: this session will not survive a page reload.",
      });
    }
    if (bootstrapError) {
      specs.push({
        cls: "banner banner-err",
        role: "alert",
        text: bootstrapError,
      });
    }
    if (sessionEnded) {
      specs.push({
        cls: "banner banner-err",
        role: "alert",
        text: `Session ended: press Enter in the workbench terminal for a new link. ${REDIRECTED_INPUT_HINT}`,
      });
    } else if (degradedReason === "connection_lost") {
      specs.push({
        cls: "banner banner-warn",
        role: "alert",
        text: "Console connection lost — showing last observed (stale — reconnecting).",
      });
    } else if (degradedReason === "clock_skew") {
      specs.push({
        cls: "banner banner-warn",
        role: "status",
        text: "System sleep or clock jump detected — showing last observed (stale — reconnecting).",
      });
    } else if (serverTimingUncertain) {
      specs.push({
        cls: "banner banner-warn",
        role: "status",
        text: "Collector detected a system clock jump and discarded prior samples while refreshing.",
      });
    }
    if (configNotice && configNotice.message && !sessionEnded) {
      specs.push({
        cls: configNotice.tone === "err" ? "banner banner-err" : "banner banner-warn",
        role: "status",
        text: configNotice.message,
      });
    }

    const sig = JSON.stringify(specs);
    if (sig === lastBannerSig) {
      return;
    }
    lastBannerSig = sig;
    const nodes = specs.map((s) =>
      el("div", {
        className: s.cls,
        attrs: { role: s.role },
        text: s.text,
      })
    );
    bannersEl.replaceChildren(...nodes);
  }

  function updatePollRibbon() {
    if (pauseBtn) {
      setTextIfChanged(pauseBtn, paused ? "Resume" : "Pause");
      pauseBtn.setAttribute("aria-pressed", paused ? "true" : "false");
    }
    if (sessionEnded) {
      setTextIfChanged(ribbonPollState, "Session ended");
      setClassIfChanged(ribbonPollState, "state-error");
      mainEl.classList.add("board-stale");
      updateBootPlaceholder(`Session ended. Press Enter in the workbench terminal for a new link. ${REDIRECTED_INPUT_HINT}`);
      return;
    }
    if (bootstrapError) {
      setTextIfChanged(ribbonPollState, "Session error");
      setClassIfChanged(ribbonPollState, "state-error");
      mainEl.classList.add("board-stale");
      updateBootPlaceholder(bootstrapError);
      return;
    }
    if (degradedReason) {
      setTextIfChanged(ribbonPollState, "last observed (stale — reconnecting)");
      setClassIfChanged(ribbonPollState, "state-degraded");
      mainEl.classList.add("board-stale");
      return;
    }
    mainEl.classList.remove("board-stale");
    if (paused) {
      setTextIfChanged(ribbonPollState, "Paused");
      setClassIfChanged(ribbonPollState, "");
      return;
    }
    if (lastReceiptMono !== null && pollTimer !== null) {
      setTextIfChanged(ribbonPollState, "Live (2s)");
      setClassIfChanged(ribbonPollState, "");
    } else {
      setTextIfChanged(ribbonPollState, "Connecting");
      setClassIfChanged(ribbonPollState, "");
    }
  }

  function renderTabs() {
    // Preserve cold-open deep links (#/runs?..., #/profiles?...) until /api/v1/meta loads.
    if (metaLoaded && !tabs.some((t) => t.id === activeTabId) && tabs.length > 0) {
      activeTabId = tabs[0].id;
    }
    reconcileKeyed(
      tabBar,
      tabs,
      (t) => t.id,
      (t) =>
        el("a", {
          className: "tab-link",
          text: t.label,
          attrs: { href: `#/${t.id}` },
        }),
      (node, t) => {
        setTextIfChanged(node, t.label);
        const href = `#/${t.id}`;
        if (node.getAttribute("href") !== href) {
          node.setAttribute("href", href);
        }
        if (t.id === activeTabId) {
          node.setAttribute("aria-current", "page");
        } else {
          node.removeAttribute("aria-current");
        }
      }
    );
    const active = tabs.find((t) => t.id === activeTabId);
    document.title = active ? `${active.label} | Golem Workbench` : "Golem Workbench";
  }

  function announceAttention(attns) {
    const count = attns.length;
    const top = count > 0 ? attns[0] : null;
    const key = top
      ? JSON.stringify([count, top.severity, top.subject, top.text])
      : "0";
    if (lastAnnouncedAttentionKey === null) {
      lastAnnouncedAttentionKey = key;
      if (count > 0) {
        announceMessage(
          `${count} attention ${count === 1 ? "item" : "items"}. Top: ${top.severity} ${top.subject}: ${top.text}`
        );
      }
      return;
    }
    if (key === lastAnnouncedAttentionKey) {
      return;
    }
    lastAnnouncedAttentionKey = key;
    if (count === 0) {
      announceMessage("Attention cleared: no active items.");
    } else {
      announceMessage(
        `${count} attention ${count === 1 ? "item" : "items"}. Top: ${top.severity} ${top.subject}: ${top.text}`
      );
    }
  }

  function abortAllInFlight() {
    for (const controller of activeAborts.values()) {
      controller.abort();
    }
    activeAborts.clear();
  }

  function stopTimers() {
    abortAllInFlight();
    if (pollTimer !== null) {
      window.clearInterval(pollTimer);
      pollTimer = null;
    }
    if (ageTimer !== null) {
      window.clearInterval(ageTimer);
      ageTimer = null;
    }
  }

  function startTimers() {
    if (pollTimer !== null) return;
    pollTimer = window.setInterval(() => {
      if (!paused) {
        void pollBoard();
      }
    }, POLL_INTERVAL_MS);
    ageTimer = window.setInterval(tickAges, AGE_TICK_MS);
    updatePollRibbon();
  }

  async function fetchJSON(endpointKey, url, init, { readErrorBody = false } = {}) {
    const prev = activeAborts.get(endpointKey);
    if (prev) {
      prev.abort();
    }
    const controller = new AbortController();
    activeAborts.set(endpointKey, controller);
    const timer = window.setTimeout(() => controller.abort(), FETCH_TIMEOUT_MS);
    try {
      const response = await fetch(url, { ...init, signal: controller.signal });
      // Fetch resolves at headers. The deadline also covers the body read.
      let data = null;
      if (response.ok) {
        data = await response.json();
      } else if (readErrorBody) {
        data = await response.json().catch(() => null);
      }
      return { status: response.status, ok: response.ok, data };
    } finally {
      window.clearTimeout(timer);
      if (activeAborts.get(endpointKey) === controller) {
        activeAborts.delete(endpointKey);
      }
    }
  }

  function tickAges() {
    if (
      paused ||
      awaitingResumePoll ||
      sessionEnded ||
      bootstrapError ||
      degradedReason ||
      lastReceiptMono === null ||
      lastReceiptWall === null
    ) {
      return;
    }
    const monoElapsed = performance.now() - lastReceiptMono;
    const wallElapsed = Date.now() - lastReceiptWall;
    if (Math.abs(wallElapsed - monoElapsed) > CLOCK_SKEW_THRESHOLD_MS) {
      degradedReason = "clock_skew";
      renderBanners();
      updatePollRibbon();
      return;
    }
    if (monoElapsed > STALE_POLL_GRACE_MS) {
      degradedReason = "connection_lost";
      renderBanners();
      updatePollRibbon();
      return;
    }
    const nodes = mainEl.querySelectorAll("[data-age-base-ms]");
    for (const node of nodes) {
      const base = Number(node.dataset.ageBaseMs);
      if (!Number.isFinite(base)) {
        continue;
      }
      const prefix = node.dataset.agePrefix || "";
      const suffix = node.dataset.ageSuffix || "";
      setTextIfChanged(node, `${prefix}${formatAgeMs(base + monoElapsed)}${suffix}`);
    }
  }

  async function loadMeta(gen) {
    if (!token) {
      return false;
    }
    try {
      const resp = await fetchJSON("meta", "/api/v1/meta", {
        method: "GET",
        headers: { "X-Golem-Workbench-Session": token },
      });
      if (gen !== sessionGen) {
        return false;
      }
      if (resp.status === 401) {
        handleSessionEnded(gen);
        return false;
      }
      if (!resp.ok) {
        degradedReason = "connection_lost";
        renderBanners();
        updatePollRibbon();
        return false;
      }
      const meta = resp.data;
      if (meta.mode) {
        setTextIfChanged(modeTag, String(meta.mode).replaceAll("_", "-"));
      }
      if (Array.isArray(meta.tabs) && meta.tabs.length > 0) {
        tabs = meta.tabs;
      }
      metaLoaded = true;
      renderTabs();
      return true;
    } catch {
      if (gen !== sessionGen) {
        return false;
      }
      degradedReason = "connection_lost";
      renderBanners();
      updatePollRibbon();
      return false;
    }
  }

  async function fetchRuns() {
    if (!token || sessionEnded || activeAborts.has("runs")) {
      return;
    }
    const gen = sessionGen;
    try {
      const resp = await fetchJSON("runs", "/api/v1/runs", {
        method: "GET",
        headers: { "X-Golem-Workbench-Session": token },
      });
      if (gen !== sessionGen) return;
      if (resp.status === 401) {
        handleSessionEnded(gen);
        return;
      }
      if (!resp.ok) return;
      runsLoaded = true;
      runsTab.render(resp.data);
      if (activeTabId === "runs") {
        mountActiveTab();
      }
    } catch {
      // Aborted or transient network failure; Ops loop reports connection loss.
    }
  }

  async function fetchConfig() {
    if (!token || sessionEnded || activeAborts.has("config")) {
      return;
    }
    const gen = sessionGen;
    try {
      const digest = configTriggerDigest;
      const resp = await fetchJSON("config", "/api/v1/config", {
        method: "GET",
        headers: { "X-Golem-Workbench-Session": token },
      });
      if (gen !== sessionGen) return;
      if (resp.status === 401) {
        handleSessionEnded(gen);
        return;
      }
      if (!resp.ok) return;
      configLoaded = true;
      loadedConfigDigest = digest;
      profilesTab.render(resp.data);
      if (activeTabId === "profiles") {
        mountActiveTab();
      }
    } catch {
      // Aborted or transient network failure; Ops loop reports connection loss.
    }
  }

  function handleSessionEnded(gen) {
    if (gen !== sessionGen) {
      return;
    }
    clearToken();
    stopTimers();
    awaitingResumePoll = false;
    sessionEnded = true;
    degradedReason = null;
    renderBanners();
    updatePollRibbon();
  }

  async function pollBoard() {
    if (!token || opsInFlight || sessionEnded) {
      return;
    }
    const gen = sessionGen;
    opsInFlight = true;
    try {
      if (!metaLoaded) {
        const ok = await loadMeta(gen);
        if (gen !== sessionGen || !ok) {
          return;
        }
      }
      const resp = await fetchJSON("ops", "/api/v1/ops/board", {
        method: "GET",
        headers: { "X-Golem-Workbench-Session": token },
      });
      if (gen !== sessionGen) {
        return;
      }
      if (resp.status === 401) {
        handleSessionEnded(gen);
        return;
      }
      if (!resp.ok) {
        awaitingResumePoll = false;
        degradedReason = "connection_lost";
        renderBanners();
        updatePollRibbon();
        return;
      }
      applyBoard(resp.data);
    } catch {
      if (gen !== sessionGen) {
        return;
      }
      awaitingResumePoll = false;
      degradedReason = "connection_lost";
      renderBanners();
      updatePollRibbon();
    } finally {
      if (gen === sessionGen) {
        opsInFlight = false;
      }
    }
  }

  function applyBoard(board) {
    const snap = board.snapshot || {};
    const disp = board.display || {};

    lastReceiptMono = performance.now();
    lastReceiptWall = Date.now();
    awaitingResumePoll = false;
    degradedReason = null;
    serverTimingUncertain = Boolean(snap.timing_uncertain);
    configNotice = disp.config_notice || null;
    bootstrapError = null;
    sessionEnded = false;

    const cfgSource = snap.config ? snap.config.source || "-" : "-";
    const cfgRev = disp.config_revision_short || "-";
    setTextIfChanged(ribbonConfig, `rev ${cfgRev}`);
    if (ribbonConfig && typeof ribbonConfig.setAttribute === "function") {
      ribbonConfig.setAttribute("title", `Config source: ${cfgSource} (rev ${cfgRev})`);
    }
    if (ribbonConfigSource) {
      setTextIfChanged(ribbonConfigSource, `${cfgSource} (${cfgRev})`);
    }
    setTextIfChanged(ribbonBackends, disp.backend_summary || "-");
    const attns = Array.isArray(snap.attention) ? snap.attention : [];
    setTextIfChanged(ribbonAttention, String(attns.length));

    opsTab.render(board);
    if (disp.coverage_note) {
      lastOpsCoverageNote = disp.coverage_note;
    }

    // Mount strictly the active tab (never hijacking Runs or Profiles back to Ops).
    mountActiveTab();

    // Auto-refresh /api/v1/config when config.revision, config_notice, or backend
    // reachability digest changes.
    const backends = Array.isArray(snap.backends) ? snap.backends : [];
    const reachDigest = backends.map((b) => `${b.id}:${b.reachability?.state || ""}`).join(",");
    configTriggerDigest = JSON.stringify([
      snap.config?.revision || "",
      disp.config_notice || null,
      reachDigest,
    ]);
    if ((activeTabId === "profiles" || configLoaded) &&
        (!configLoaded || loadedConfigDigest !== configTriggerDigest)) {
      void fetchConfig();
    }

    if (activeTabId === "runs" && !runsLoaded) {
      void fetchRuns();
    }

    announceAttention(attns);
    renderBanners();
    updatePollRibbon();
  }

  async function exchangeSecret(secret, gen) {
    bootstrapError = null;
    sessionEnded = false;
    awaitingResumePoll = false;
    degradedReason = null;
    metaLoaded = false;
    runsLoaded = false;
    configLoaded = false;
    opsInFlight = false;
    renderBanners();
    updatePollRibbon();

    try {
      const resp = await fetchJSON("session", "/api/v1/session", {
        method: "POST",
        mode: "cors",
        headers: {
          "X-Golem-Workbench": "1",
          "Content-Type": "application/json",
        },
        body: JSON.stringify({ k: secret }),
      }, { readErrorBody: true });
      if (gen !== sessionGen) {
        return;
      }
      if (resp.status === 201) {
        persistToken(resp.data.token);
        applyRouteState(currentRoute);
        await pollBoard();
        if (gen === sessionGen && !sessionEnded) {
          startTimers();
        }
        return;
      }
      bootstrapError = resp.data?.message ||
        `Launch link invalid, expired, or already used. Press Enter in the workbench terminal for a new link. ${REDIRECTED_INPUT_HINT}`;
      stopTimers();
      renderBanners();
      updatePollRibbon();
    } catch {
      if (gen !== sessionGen) {
        return;
      }
      bootstrapError =
        `Could not reach the workbench server to start a session. Check the terminal and retry with a fresh link. ${REDIRECTED_INPUT_HINT}`;
      stopTimers();
      renderBanners();
      updatePollRibbon();
    }
  }

  function togglePause() {
    paused = !paused;
    awaitingResumePoll = !paused && Boolean(token && !sessionEnded);
    announceMessage(paused ? "Polling paused" : "Polling resumed");
    updatePollRibbon();
    if (!paused && token && !sessionEnded) {
      void pollBoard();
    }
  }

  function wireShellControls() {
    if (pauseBtn) {
      pauseBtn.addEventListener("click", togglePause);
    }

    // Theme appearance switcher inside View options popover
    if (typeof document.querySelectorAll === "function") {
      const schemeBtns = Array.from(document.querySelectorAll("[data-scheme]"));
      const applyScheme = (value) => {
        const meta =
          typeof document.querySelector === "function"
            ? document.querySelector('meta[name="color-scheme"]')
            : null;
        if (meta) {
          meta.content = value;
        }
        try {
          if (value === "light dark") {
            window.localStorage.removeItem(SCHEME_STORAGE_KEY);
          } else {
            window.localStorage.setItem(SCHEME_STORAGE_KEY, value);
          }
        } catch {
          // Ignore blocked localStorage.
        }
        for (const b of schemeBtns) {
          b.setAttribute("aria-pressed", b.dataset.scheme === value ? "true" : "false");
        }
      };
      for (const b of schemeBtns) {
        b.addEventListener("click", () => applyScheme(b.dataset.scheme));
      }
      const meta =
        typeof document.querySelector === "function"
          ? document.querySelector('meta[name="color-scheme"]')
          : null;
      if (meta && schemeBtns.length > 0) {
        applyScheme(meta.content || "light dark");
      }
    }

    // Share report (.md) popover actions
    const closeReportBtn = document.getElementById("report-close-btn");
    if (closeReportBtn) {
      closeReportBtn.addEventListener("click", () => {
        const pop = document.getElementById("report-popover");
        if (pop && typeof pop.hidePopover === "function") {
          try {
            pop.hidePopover();
          } catch {
            // Ignore already-closed popover.
          }
        }
      });
    }

    const copyReportBtn = document.getElementById("report-copy-btn");
    if (copyReportBtn) {
      let copyResetTimer = null;
      copyReportBtn.addEventListener("click", () => {
        const preview = document.getElementById("report-preview");
        const md = preview ? preview.textContent : "";
        const flashLabel = (label, announcement) => {
          setTextIfChanged(copyReportBtn, label);
          announceMessage(announcement);
          if (copyResetTimer !== null) {
            window.clearTimeout(copyResetTimer);
          }
          copyResetTimer = window.setTimeout(() => {
            copyResetTimer = null;
            setTextIfChanged(copyReportBtn, "Copy to clipboard");
          }, 1500);
        };
        if (
          typeof navigator === "undefined" ||
          !navigator.clipboard ||
          typeof navigator.clipboard.writeText !== "function"
        ) {
          flashLabel(
            "Clipboard unavailable",
            "Clipboard API unavailable; select and copy the preview manually"
          );
          return;
        }
        Promise.resolve(navigator.clipboard.writeText(md)).then(
          () => flashLabel("Copied ✓", "Copied redacted Markdown report"),
          () => flashLabel("Copy failed", "Failed to copy redacted Markdown report")
        );
      });
    }

    const downloadReportBtn = document.getElementById("report-download-btn");
    if (downloadReportBtn) {
      downloadReportBtn.addEventListener("click", () => {
        const preview = document.getElementById("report-preview");
        const md = preview ? preview.textContent : "";
        const rep = activeReportMeta();
        if (typeof Blob === "undefined" || typeof URL === "undefined" || typeof URL.createObjectURL !== "function") {
          return;
        }
        const blob = new Blob([md + "\n"], { type: "text/markdown;charset=utf-8" });
        const url = URL.createObjectURL(blob);
        const link = el("a", {
          attrs: { href: url, download: rep.filename },
        });
        if (document.body) {
          document.body.appendChild(link);
          link.click();
          link.remove();
        }
        window.setTimeout(() => URL.revokeObjectURL(url), 1000);
        announceMessage(`Downloaded ${rep.filename}`);
      });
    }

    // Keyboard shortcuts: 1/2/3 global tab switching, Ops-only j/k///w gated to activeTabId === "ops".
    if (typeof document.addEventListener === "function") {
      document.addEventListener("keydown", (e) => {
        const tag = e.target && e.target.tagName;
        const typing =
          tag === "INPUT" ||
          tag === "TEXTAREA" ||
          tag === "SELECT" ||
          Boolean(e.target && e.target.isContentEditable);
        if (typing) {
          if (e.key === "Escape" && activeTabId === "ops" && e.target.id === "ops-filter-input") {
            opsTab.clearFilter();
            if (typeof e.target.blur === "function") {
              e.target.blur();
            }
          }
          return;
        }
        if (e.metaKey || e.ctrlKey || e.altKey) {
          return;
        }
        if (e.key === "1") {
          navigateTo("#/ops");
        } else if (e.key === "2") {
          navigateTo("#/runs");
        } else if (e.key === "3") {
          navigateTo("#/profiles");
        } else if (e.key === "p") {
          togglePause();
        } else if (e.key === "?") {
          const pop = document.getElementById("shortcuts-menu");
          if (pop && typeof pop.togglePopover === "function") {
            try {
              pop.togglePopover();
            } catch {
              // Ignore unsupported popover toggle.
            }
          }
        } else if (activeTabId === "ops") {
          if (e.key === "w") {
            opsTab.toggleWindow();
          } else if (e.key === "/") {
            e.preventDefault();
            opsTab.focusFilter();
          } else if (e.key === "j") {
            opsTab.stepSelection(1);
          } else if (e.key === "k") {
            opsTab.stepSelection(-1);
          }
        }
      });
    }
  }

  window.addEventListener("hashchange", () => {
    const rawHash = window.location.hash || "";
    const match = LAUNCH_HASH_RE.exec(rawHash);
    if (match) {
      const secret = match[1];
      window.history.replaceState(null, "", window.location.pathname + currentRoute);
      if (secret === lastSubmittedSecret) {
        return;
      }
      lastSubmittedSecret = secret;
      sessionGen += 1;
      stopTimers();
      void exchangeSecret(secret, sessionGen);
      return;
    }
    if (rawHash.startsWith("#/")) {
      if (rawHash === currentRoute) {
        return;
      }
      currentRoute = rawHash;
      applyRouteState(rawHash);
    }
  });

  wireShellControls();
  renderTabs();
  const initialParsed = parseHashRoute(currentRoute);
  const initInst = tabInstance(initialParsed.tab);
  if (typeof initInst.applyRoute === "function") {
    initInst.applyRoute(initialParsed.params);
  }

  // Check if a newer #k= link arrived while boot.js was dynamically importing app.js.
  let bootSecret = initialSecret;
  const lateMatch = LAUNCH_HASH_RE.exec(window.location.hash || "");
  if (lateMatch) {
    bootSecret = lateMatch[1];
    window.history.replaceState(null, "", window.location.pathname + currentRoute);
  }

  // Initial bootstrap path.
  if (bootSecret) {
    lastSubmittedSecret = bootSecret;
    sessionGen += 1;
    void exchangeSecret(bootSecret, sessionGen);
    return;
  }

  const stored = loadStoredToken();
  if (stored) {
    token = stored;
    sessionGen += 1;
    const gen = sessionGen;
    applyRouteState(currentRoute);
    void (async () => {
      await pollBoard();
      if (gen === sessionGen && !sessionEnded) {
        startTimers();
      }
    })();
    return;
  }

  bootstrapError =
    `No active session. Open the launch link printed by golem workbench (or press Enter in its terminal for a fresh link). ${REDIRECTED_INPUT_HINT}`;
  renderBanners();
  updatePollRibbon();
}
