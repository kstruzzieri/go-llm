// Golem Workbench shell application:
// - Owns hashchange re-auth with strict #k=<43-char base64url> matching and sync scrub
// - Tracks monotonic sessionGen to discard late responses (including stale 401s)
// - Stores token in memory first, sessionStorage second (try/catch fallback banner)
// - Polls GET /api/v1/ops/board every 2 s (max 1 in flight, 5 s timeout), ticks ages locally every 1 s
// - Separates console connection lost, session ended (401), clock-skew stale, and backend errors.

import {
  el,
  setTextIfChanged,
  setClassIfChanged,
  formatAgeMs,
  reconcileKeyed,
} from "./dom.js";
import { createOpsTab } from "./tabs/ops.js";

const LAUNCH_HASH_RE = /^#k=([A-Za-z0-9_-]{43})$/;
const SESSION_STORAGE_KEY = "golem.workbench.session";
const REDIRECTED_INPUT_HINT = "If terminal input is redirected, restart golem workbench for a new link.";
const POLL_INTERVAL_MS = 2000;
const AGE_TICK_MS = 1000;
const FETCH_TIMEOUT_MS = 5000;
const STALE_POLL_GRACE_MS = 3 * POLL_INTERVAL_MS;
const CLOCK_SKEW_THRESHOLD_MS = 5000;

export function start({ initialSecret = null, initialRoute = "#/ops" } = {}) {
  const modeTag = document.getElementById("mode-tag");
  const ribbonConfig = document.getElementById("ribbon-config");
  const ribbonBackends = document.getElementById("ribbon-backends");
  const ribbonAttention = document.getElementById("ribbon-attention");
  const ribbonPollState = document.getElementById("ribbon-poll-state");
  const tabBar = document.getElementById("tab-bar");
  const bannersEl = document.getElementById("banners");
  const announcerEl = document.getElementById("live-announcer");
  const mainEl = document.getElementById("main-content");
  const footerEl = document.getElementById("coverage-footer");

  let token = null;
  let sessionGen = 0;
  let metaLoaded = false;
  let tabs = [{ id: "ops", label: "Ops" }];
  let currentRoute =
    typeof initialRoute === "string" && initialRoute.startsWith("#/")
      ? initialRoute
      : "#/ops";
  let activeTabId = parseTabFromRoute(currentRoute);
  let pollTimer = null;
  let ageTimer = null;
  let inFlight = false;
  let activeAbort = null;
  let hasMountedOps = false;
  let lastReceiptMono = null;
  let lastReceiptWall = null;
  let degradedReason = null; // null | "connection_lost" | "clock_skew"
  let serverTimingUncertain = false;
  let sessionEnded = false;
  let storageWarning = false;
  let bootstrapError = null;
  let lastBannerSig = "";
  let lastAnnouncedAttentionKey = null;

  const opsTab = createOpsTab();

  function parseTabFromRoute(route) {
    if (typeof route === "string" && route.startsWith("#/")) {
      const id = route.slice(2).split(/[/?#]/)[0];
      if (id) {
        return id;
      }
    }
    return "ops";
  }

  function updateBootPlaceholder(msg) {
    if (hasMountedOps) {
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
    if (lastReceiptMono !== null && pollTimer !== null) {
      setTextIfChanged(ribbonPollState, "Live (2s)");
      setClassIfChanged(ribbonPollState, "");
    } else {
      setTextIfChanged(ribbonPollState, "Connecting");
      setClassIfChanged(ribbonPollState, "");
    }
  }

  function renderTabs() {
    if (!tabs.some((t) => t.id === activeTabId) && tabs.length > 0) {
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
        setTextIfChanged(
          announcerEl,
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
      setTextIfChanged(announcerEl, "Attention cleared: no active items.");
    } else {
      setTextIfChanged(
        announcerEl,
        `${count} attention ${count === 1 ? "item" : "items"}. Top: ${top.severity} ${top.subject}: ${top.text}`
      );
    }
  }

  function abortInFlight() {
    if (activeAbort) {
      activeAbort.abort();
      activeAbort = null;
    }
  }

  function stopTimers() {
    abortInFlight();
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
    stopTimers();
    pollTimer = window.setInterval(() => {
      void pollBoard();
    }, POLL_INTERVAL_MS);
    ageTimer = window.setInterval(tickAges, AGE_TICK_MS);
    updatePollRibbon();
  }

  async function fetchJSON(url, init, { readErrorBody = false } = {}) {
    const controller = new AbortController();
    activeAbort = controller;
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
      if (activeAbort === controller) {
        activeAbort = null;
      }
    }
  }

  function tickAges() {
    if (sessionEnded || bootstrapError || degradedReason || lastReceiptMono === null || lastReceiptWall === null) {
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
      const resp = await fetchJSON("/api/v1/meta", {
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

  function handleSessionEnded(gen) {
    if (gen !== sessionGen) {
      return;
    }
    clearToken();
    stopTimers();
    sessionEnded = true;
    degradedReason = null;
    renderBanners();
    updatePollRibbon();
  }

  async function pollBoard() {
    if (!token || inFlight || sessionEnded) {
      return;
    }
    const gen = sessionGen;
    inFlight = true;
    try {
      if (!metaLoaded) {
        const ok = await loadMeta(gen);
        if (gen !== sessionGen || !ok) {
          return;
        }
      }
      const resp = await fetchJSON("/api/v1/ops/board", {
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
      degradedReason = "connection_lost";
      renderBanners();
      updatePollRibbon();
    } finally {
      if (gen === sessionGen) {
        inFlight = false;
      }
    }
  }

  function applyBoard(board) {
    const snap = board.snapshot || {};
    const disp = board.display || {};

    lastReceiptMono = performance.now();
    lastReceiptWall = Date.now();
    degradedReason = null;
    serverTimingUncertain = Boolean(snap.timing_uncertain);
    bootstrapError = null;
    sessionEnded = false;

    const cfgSource = snap.config ? snap.config.source || "-" : "-";
    const cfgRev = disp.config_revision_short || "-";
    setTextIfChanged(ribbonConfig, `${cfgSource} (${cfgRev})`);
    setTextIfChanged(ribbonBackends, disp.backend_summary || "-");
    const attns = Array.isArray(snap.attention) ? snap.attention : [];
    setTextIfChanged(ribbonAttention, String(attns.length));

    if (!hasMountedOps) {
      mainEl.replaceChildren(opsTab.root);
      hasMountedOps = true;
    }
    opsTab.render(board);
    if (disp.coverage_note) {
      setTextIfChanged(footerEl, disp.coverage_note);
    }

    announceAttention(attns);
    renderBanners();
    updatePollRibbon();
  }

  async function exchangeSecret(secret, gen) {
    bootstrapError = null;
    sessionEnded = false;
    degradedReason = null;
    metaLoaded = false;
    inFlight = false;
    renderBanners();
    updatePollRibbon();

    try {
      const resp = await fetchJSON("/api/v1/session", {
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

  window.addEventListener("hashchange", () => {
    const rawHash = window.location.hash || "";
    const match = LAUNCH_HASH_RE.exec(rawHash);
    if (match) {
      const secret = match[1];
      window.history.replaceState(null, "", window.location.pathname + currentRoute);
      sessionGen += 1;
      stopTimers();
      void exchangeSecret(secret, sessionGen);
      return;
    }
    if (rawHash.startsWith("#/")) {
      currentRoute = rawHash;
      activeTabId = parseTabFromRoute(rawHash);
      renderTabs();
    }
  });

  renderTabs();

  // Check if a newer #k= link arrived while boot.js was dynamically importing app.js.
  let bootSecret = initialSecret;
  const lateMatch = LAUNCH_HASH_RE.exec(window.location.hash || "");
  if (lateMatch) {
    bootSecret = lateMatch[1];
    window.history.replaceState(null, "", window.location.pathname + currentRoute);
  }

  // Initial bootstrap path.
  if (bootSecret) {
    sessionGen += 1;
    void exchangeSecret(bootSecret, sessionGen);
    return;
  }

  const stored = loadStoredToken();
  if (stored) {
    token = stored;
    sessionGen += 1;
    const gen = sessionGen;
    void (async () => {
      await pollBoard();
      if (gen === sessionGen && !sessionEnded) {
        startTimers();
      }
    })();
    return;
  }

  sessionEnded = true;
  renderBanners();
  updatePollRibbon();
  updateBootPlaceholder("No active session. Open the launch link printed by golem workbench.");
}
