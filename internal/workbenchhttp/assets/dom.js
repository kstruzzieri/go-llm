// Safe DOM helpers (zero HTML-string parsing; textContent + createElementNS only),
// focus-preserving keyed reconciliation, and accessible field-definition tooltips.

export const SVG_NS = "http://www.w3.org/2000/svg";

export function el(tag, opts = {}, ...children) {
  const node = document.createElement(tag);
  if (opts.className) {
    node.className = opts.className;
  }
  if (opts.text !== undefined && opts.text !== null) {
    node.textContent = String(opts.text);
  }
  if (opts.attrs) {
    for (const [k, v] of Object.entries(opts.attrs)) {
      if (v === undefined || v === null || v === false) {
        continue;
      }
      const lower = k.toLowerCase();
      if (lower === "style" || lower.startsWith("on")) {
        continue;
      }
      node.setAttribute(k, v === true ? "" : String(v));
    }
  }
  if (opts.dataset) {
    for (const [k, v] of Object.entries(opts.dataset)) {
      node.dataset[k] = String(v);
    }
  }
  if (opts.events) {
    for (const [ev, handler] of Object.entries(opts.events)) {
      node.addEventListener(ev, handler);
    }
  }
  appendChildren(node, children);
  return node;
}

function appendChildren(node, children) {
  for (const child of children) {
    if (child === null || child === undefined || child === false) {
      continue;
    }
    if (Array.isArray(child)) {
      appendChildren(node, child);
      continue;
    }
    if (typeof child === "string" || typeof child === "number") {
      node.appendChild(document.createTextNode(String(child)));
    } else {
      node.appendChild(child);
    }
  }
}

export function svgEl(tag, attrs = {}, ...children) {
  const node = document.createElementNS(SVG_NS, tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) {
      continue;
    }
    if (k === "text") {
      node.textContent = String(v);
      continue;
    }
    const lower = k.toLowerCase();
    if (lower === "style" || lower.startsWith("on")) {
      continue;
    }
    node.setAttribute(k, String(v));
  }
  appendChildren(node, children);
  return node;
}

export function setTextIfChanged(node, text) {
  const next = text === undefined || text === null ? "" : String(text);
  if (node.textContent !== next) {
    node.textContent = next;
  }
}

export function setClassIfChanged(node, cls) {
  if (node.className !== cls) {
    node.className = cls;
  }
}

export function parseHashRoute(hash) {
  const raw = typeof hash === "string" && hash.startsWith("#/") ? hash.slice(2) : "ops";
  const qIdx = raw.indexOf("?");
  const tabPart = (qIdx >= 0 ? raw.slice(0, qIdx) : raw).split(/[/?#]/)[0] || "ops";
  const params = new URLSearchParams(qIdx >= 0 ? raw.slice(qIdx + 1) : "");
  return { tab: tabPart, params };
}

export function buildHashRoute(tab, paramsObj = {}) {
  const parts = [];
  for (const [k, v] of Object.entries(paramsObj)) {
    if (v === undefined || v === null || v === "") {
      continue;
    }
    parts.push(`${encodeURIComponent(k)}=${encodeURIComponent(String(v))}`);
  }
  return parts.length > 0 ? `#/${encodeURIComponent(tab)}?${parts.join("&")}` : `#/${encodeURIComponent(tab)}`;
}

// formatAgeMs mirrors opsview.FormatAge for local 1 s monotonic ticking.
export function formatAgeMs(ms) {
  const clamped = Math.max(0, Number(ms) || 0);
  const sec = Math.floor(clamped / 1000);
  if (sec < 60) {
    return `${sec}s`;
  }
  const min = Math.floor(sec / 60);
  if (min < 60) {
    return `${min}m`;
  }
  const hr = Math.floor(min / 60);
  if (hr < 48) {
    return `${hr}h`;
  }
  return `${Math.floor(hr / 24)}d`;
}

// reconcileKeyed updates container's direct children to match items in order:
// - skips no-op DOM moves when a node is already at its target index
// - uses Element.prototype.moveBefore when available to preserve focus/state
// - captures and restores document.activeElement across fallback insertBefore
//   moves or preceding-sibling removals.
export function reconcileKeyed(container, items, getKey, createNode, updateNode) {
  const existing = new Map();
  for (const child of Array.from(container.children)) {
    if (child.dataset && child.dataset.key !== undefined) {
      existing.set(child.dataset.key, child);
    }
  }

  const active = document.activeElement;
  const hadFocusInside = Boolean(active && container.contains(active));

  const desiredKeys = new Set();
  const orderedNodes = [];
  for (let idx = 0; idx < items.length; idx++) {
    const item = items[idx];
    let key = String(getKey(item, idx));
    if (desiredKeys.has(key)) {
      key = `${key}#${idx}`;
    }
    desiredKeys.add(key);
    let node = existing.get(key);
    if (!node) {
      node = createNode(item, key);
      node.dataset.key = key;
    }
    updateNode(node, item);
    orderedNodes.push(node);
  }

  // Remove stale children not in the desired set.
  for (const child of Array.from(container.children)) {
    const k = child.dataset ? child.dataset.key : undefined;
    if (k === undefined || !desiredKeys.has(k)) {
      container.removeChild(child);
    }
  }

  const supportsMoveBefore =
    typeof container.moveBefore === "function" && container.isConnected;

  for (let i = 0; i < orderedNodes.length; i++) {
    const node = orderedNodes[i];
    const currentAtIndex = container.children[i] || null;
    if (currentAtIndex === node) {
      continue;
    }
    if (supportsMoveBefore && node.parentNode === container) {
      container.moveBefore(node, currentAtIndex);
    } else {
      container.insertBefore(node, currentAtIndex);
    }
  }

  if (
    hadFocusInside &&
    active &&
    container.contains(active) &&
    document.activeElement !== active &&
    typeof active.focus === "function"
  ) {
    active.focus({ preventScroll: true });
  }
}

/* ── Plain-English glossary for hover / focus / click field tooltips ──────── */

export const FIELD_HELP = {
  reachability: {
    title: "Reachability",
    body: "Whether the local collector reached this loopback backend on its latest load-safe probe. Remote endpoints are never contacted.",
  },
  residency: {
    title: "Residency",
    body: "Whether the model is currently loaded in local backend memory. Absence from Ollama /api/ps or an unconfirmed alias reads Unknown — never guessed as Unloaded.",
  },
  roles: {
    title: "Roles",
    body: "Configured use cases in models.json (agent, fast, coding, embedding, judge) that route to this model as primary or fallback.",
  },
  calls: {
    title: "Calls (window)",
    body: "Completed requests recorded in the backend's retained ring buffer during the selected 15m or 1h window, with any non-2xx responses called out separately.",
  },
  decode: {
    title: "Decode p50",
    body: "Median output-token generation speed (tok/s) over retained requests in this window. Shows n/a when fewer than 5 samples exist.",
  },
  prefill: {
    title: "Prefill p50",
    body: "Median prompt-processing speed (tok/s) before the first output token begins streaming.",
  },
  duration: {
    title: "Request duration (p50)",
    body: "Median end-to-end wall time per request across retained samples in this window.",
  },
  activity: {
    title: "Activity",
    body: "In-flight request status. Stage 1 reports Unknown because llama-swap and Ollama do not expose a reliable live in-flight snapshot.",
  },
  coverage: {
    title: "History coverage",
    body: "Honesty note on whether the backend's fixed-size ring buffer retained every request in the selected window or evicted older rows.",
  },
  loads: {
    title: "Observed loads",
    body: "Times this model transitioned into a loaded state since workbench startup, sampled every 2s. Gaps mean a poll was missed.",
  },
  swapTimeline: {
    title: "Residency & swap timeline",
    body: "Shared timeline across all local models so memory thrashing (two models repeatedly evicting each other) is immediately visible. Unknown intervals are dashed and never guessed as Unloaded.",
  },
  latencySplit: {
    title: "Prefill vs. decode split",
    body: "Estimates how much of median request time went into reading the prompt (prefill) versus generating tokens (decode). Only drawn when n ≥ 5 retained samples exist for both.",
  },
  telemetryScope: {
    title: "Run Telemetry scope",
    body: "Read from the user's global telemetry.jsonl across workspaces. Carries content-light timing, token, pressure, and tool metadata only — never prompts, file contents, or tool outputs.",
  },
  timingSource: {
    title: "Span timing source",
    body: "Recorded timing uses per-span started_at timestamps so parallel tool calls show genuine overlap. Legacy v2 runs without child started_at are laid out sequentially from durations.",
  },
  promptCache: {
    title: "Prompt cache hit ratio",
    body: "Fraction of prompt tokens served from backend KV cache when reported by the provider. Reads not reported when a backend omits cache counters.",
  },
  contextPressure: {
    title: "Context pressure",
    body: "Percentage of effective model input budget occupied during assembly at each step, aligned with the span waterfall clock.",
  },
  mutationReceipts: {
    title: "Workspace Mutation Receipts",
    body: "Independent Ed25519-signed ledger in the current workspace's checkpoints database (last 100 rows). Verifies signature and workspace binding without exposing file paths, goals, or prior bytes.",
  },
  routeHealth: {
    title: "Live route health",
    body: "Computed offline by joining configured primary and fallback providers against live Ops backend reachability. Unloaded local models stay honest and are never marked ineligible.",
  },
  whatIfOutage: {
    title: "What-if outage simulator",
    body: "Strictly in-memory browser simulation to preview fallback blast radius if a local provider goes down. Sends zero HTTP requests and never modifies live backends or config.",
  },
  authRef: {
    title: "Credential reference",
    body: "Shows whether a provider uses no key, an ${ENV_VAR} reference (boolean set/unset only), or a redacted literal key. Secret values never cross the Workbench boundary.",
  },
  slashRecipes: {
    title: "Slash Recipes",
    body: "Metadata-only view of valid *.recipe.json files in Golem's commands directory. Prompt goals, context blocks, and input default values are withheld in Stage 1.",
  },
  consultStatus: {
    title: "/consult adapters",
    body: "Read-only status from consultants.json showing adapter, model, transport, and trust flags. Executable paths, argv, and SHA-256 digests are withheld.",
  },
};

let tipCounter = 0;
let activeTip = null;
let showTipTimer = null;
let hideTipTimer = null;
let toggleListenerBound = false;

function detectPopoverHint() {
  if (typeof document === "undefined") {
    return false;
  }
  const d = document.createElement("div");
  if (typeof d.setAttribute !== "function") {
    return false;
  }
  d.setAttribute("popover", "hint");
  return d.popover === "hint";
}

function detectNativeInterest() {
  return (
    typeof HTMLButtonElement !== "undefined" &&
    "interestForElement" in HTMLButtonElement.prototype
  );
}

function detectAnchorPos() {
  return (
    typeof CSS !== "undefined" &&
    typeof CSS.supports === "function" &&
    CSS.supports("position-area: block-end")
  );
}

function clearTipTimers() {
  if (showTipTimer) {
    clearTimeout(showTipTimer);
    showTipTimer = null;
  }
  if (hideTipTimer) {
    clearTimeout(hideTipTimer);
    hideTipTimer = null;
  }
}

export function closeActiveTip() {
  clearTipTimers();
  if (
    activeTip &&
    activeTip.isConnected &&
    typeof activeTip.matches === "function" &&
    activeTip.matches(":popover-open")
  ) {
    try {
      activeTip.hidePopover();
    } catch {
      // Ignore already-closed popover.
    }
  }
  activeTip = null;
}

function positionTipFallback(btn, tip) {
  if (detectAnchorPos() || !btn || !tip || typeof btn.getBoundingClientRect !== "function") {
    return;
  }
  const r = btn.getBoundingClientRect();
  const tw = tip.offsetWidth || 260;
  const th = tip.offsetHeight || 72;
  const vw = typeof window !== "undefined" ? window.innerWidth : 1024;
  const vh = typeof window !== "undefined" ? window.innerHeight : 768;
  let left = r.left;
  if (left + tw > vw - 8) {
    left = Math.max(8, r.right - tw);
  }
  let top = r.bottom + 6;
  if (top + th > vh - 8 && r.top - th - 6 > 8) {
    top = r.top - th - 6;
  }
  if (tip.style) {
    tip.style.position = "fixed";
    tip.style.left = `${Math.round(Math.max(8, left))}px`;
    tip.style.top = `${Math.round(Math.max(8, top))}px`;
    tip.style.insetInlineEnd = "auto";
    tip.style.insetBlockEnd = "auto";
  }
}

function showTip(btn, tip) {
  clearTipTimers();
  if (
    activeTip &&
    activeTip !== tip &&
    activeTip.isConnected &&
    typeof activeTip.matches === "function" &&
    activeTip.matches(":popover-open")
  ) {
    try {
      activeTip.hidePopover();
    } catch {
      // Ignore already-closed popover.
    }
  }
  activeTip = tip;
  if (
    typeof tip.showPopover === "function" &&
    (!tip.matches || !tip.matches(":popover-open"))
  ) {
    try {
      tip.showPopover({ source: btn });
    } catch {
      try {
        tip.showPopover();
      } catch {
        // Ignore unsupported popover invocation.
      }
    }
  }
  positionTipFallback(btn, tip);
}

function scheduleHideTip(tip) {
  if (tip && tip._pinnedByClick) {
    return;
  }
  clearTipTimers();
  hideTipTimer = setTimeout(() => {
    if (tip && tip._pinnedByClick) {
      return;
    }
    if (
      tip.isConnected &&
      typeof tip.matches === "function" &&
      tip.matches(":popover-open")
    ) {
      try {
        tip.hidePopover();
      } catch {
        // Ignore already-closed popover.
      }
    }
    if (activeTip === tip) {
      activeTip = null;
    }
  }, 180);
}

function bindToggleListenerOnce() {
  if (
    toggleListenerBound ||
    typeof document === "undefined" ||
    typeof document.addEventListener !== "function"
  ) {
    return;
  }
  toggleListenerBound = true;
  // Keep aria-expanded synchronized and apply non-anchor positioning on open.
  document.addEventListener(
    "toggle",
    (e) => {
      const tip = e.target;
      if (!tip || !tip.classList || !tip.classList.contains("help-tip")) {
        return;
      }
      const isOpen = e.newState === "open";
      const btn =
        typeof document.querySelector === "function"
          ? document.querySelector(`.term-help[popovertarget="${tip.id}"]`)
          : null;
      if (btn) {
        btn.setAttribute("aria-expanded", isOpen ? "true" : "false");
      }
      if (isOpen) {
        activeTip = tip;
        positionTipFallback(btn, tip);
      } else {
        tip._pinnedByClick = false;
        if (activeTip === tip) {
          activeTip = null;
        }
      }
    },
    true
  );
  // WCAG 1.4.13 Dismissible: Escape closes an open field tooltip even while
  // its trigger button retains focus or hover.
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
      closeActiveTip();
    }
  });
}

export function helpTerm(label, key) {
  const entry = FIELD_HELP[key];
  if (!entry) {
    return [document.createTextNode(String(label))];
  }
  bindToggleListenerOnce();
  const id = `help-tip-${++tipCounter}`;
  const btn = el("button", {
    className: "term-help",
    text: label,
    attrs: {
      type: "button",
      interestfor: id,
      popovertarget: id,
      popovertargetaction: "toggle",
      "aria-expanded": "false",
    },
  });
  const tip = el(
    "div",
    {
      className: "help-tip",
      attrs: {
        id,
        popover: detectPopoverHint() ? "hint" : "auto",
        role: "tooltip",
      },
    },
    el("span", { className: "help-tip-title", text: entry.title }),
    el("span", { className: "help-tip-body", text: entry.body })
  );

  // Stop clicks on header/label help buttons from triggering parent row selection,
  // and pin a hover-opened tooltip open on first click instead of toggling it closed.
  btn.addEventListener("click", (e) => {
    e.stopPropagation();
    const isOpen =
      typeof tip.matches === "function" && tip.matches(":popover-open");
    if (isOpen && !tip._pinnedByClick) {
      e.preventDefault();
      clearTipTimers();
      tip._pinnedByClick = true;
      return;
    }
    tip._pinnedByClick = !isOpen;
  });

  // Progressive enhancement: WCAG 1.4.13 hover/focus fallback when interestfor is unsupported.
  if (!detectNativeInterest()) {
    btn.addEventListener("mouseenter", () => {
      clearTipTimers();
      showTipTimer = setTimeout(() => showTip(btn, tip), 220);
    });
    btn.addEventListener("mouseleave", () => scheduleHideTip(tip));
    btn.addEventListener("focus", () => {
      if (typeof btn.matches === "function" && btn.matches(":focus-visible")) {
        showTip(btn, tip);
      }
    });
    btn.addEventListener("blur", () => scheduleHideTip(tip));
    tip.addEventListener("mouseenter", () => clearTipTimers());
    tip.addEventListener("mouseleave", () => scheduleHideTip(tip));
  }

  return [btn, tip];
}
