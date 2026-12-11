// Run with node --test internal/workbenchhttp/testdata/session-polling.test.mjs.
// Exercise the real app with native Response/ReadableStream and virtual timers.
import assert from "node:assert/strict";
import { setImmediate as nextTurn } from "node:timers/promises";
import test from "node:test";
import { start } from "../assets/app.js";
import { helpTerm } from "../assets/dom.js";
import { createOpsTab } from "../assets/tabs/ops.js";
import { createRunsTab } from "../assets/tabs/runs.js";
import { createProfilesTab } from "../assets/tabs/profiles.js";

const session = "/api/v1/session";
const meta = "/api/v1/meta";
const board = "/api/v1/ops/board";
const runsAPI = "/api/v1/runs";
const configAPI = "/api/v1/config";

function success(path) {
  switch (path) {
    case session:
      return Response.json({ token: "fixture" }, { status: 201 });
    case meta:
      return Response.json({
        version: 1,
        mode: "read_only",
        tabs: [
          { id: "ops", label: "Ops" },
          { id: "runs", label: "Runs" },
          { id: "profiles", label: "Profiles & Recipes" },
        ],
      });
    case board:
      return Response.json({ snapshot: {}, display: {} });
    case runsAPI:
      return Response.json({ version: 1, telemetry: { state: "empty", runs: [] }, receipts: { state: "not_present", receipts: [] }, display: {} });
    case configAPI:
      return Response.json({ version: 1, active: { profile: { id: "active", providers: [], roles: [] } }, profiles: { profiles: [] }, recipes: { recipes: [], problems: [] }, consult: { status: "disabled", consultants: [] }, display: {} });
    default:
      throw new Error("unexpected request " + path);
  }
}

// Minimal DOM for the shell, tables, SVG charts, and inspector.
class Element extends EventTarget {
  constructor(tag = "div") {
    super();
    this.tagName = String(tag).toUpperCase();
    this.children = [];
    this.dataset = {};
    this.attributes = new Map();
    this.classList = { add() {}, remove() {}, contains: () => false };
    this.textContent = "";
    this.className = "";
    this.hidden = false;
  }

  append(...children) { this.children.push(...children); }
  appendChild(child) { this.append(child); return child; }
  removeChild(child) {
    const idx = this.children.indexOf(child);
    if (idx >= 0) this.children.splice(idx, 1);
  }
  replaceChildren(...children) { this.children = children; }
  insertBefore(child, next) {
    if (next === null || next === undefined) {
      this.append(child);
      return;
    }
    const existing = this.children.indexOf(child);
    if (existing >= 0) this.children.splice(existing, 1);
    const idx = this.children.indexOf(next);
    if (idx < 0) this.append(child);
    else this.children.splice(idx, 0, child);
  }
  setAttribute(key, value) { this.attributes.set(key, String(value)); }
  getAttribute(key) { return this.attributes.get(key); }
  removeAttribute(key) { this.attributes.delete(key); }
  querySelectorAll() { return []; }
  contains(node) {
    if (node === this) return true;
    return this.children.some((c) => typeof c.contains === "function" && c.contains(node));
  }
}

function makeFakeDocument() {
  const elements = new Map();
  const doc = {
    createElement: (tag) => new Element(tag),
    createElementNS: (_ns, tag) => new Element(tag),
    createTextNode: (text) => Object.assign(new Element("#text"), { textContent: String(text) }),
    getElementById(id) {
      if (!elements.has(id)) elements.set(id, new Element());
      return elements.get(id);
    },
    querySelector: () => null,
    querySelectorAll: () => [],
    addEventListener: () => {},
  };
  return { doc, elements };
}

function openWorkbench(t, respond, initialRoute = "#/ops") {
  t.mock.timers.enable({ apis: ["setTimeout", "setInterval"] });
  const { doc, elements } = makeFakeDocument();
  globalThis.document = doc;
  const view = new EventTarget();
  const location = { hash: initialRoute, pathname: "/" };
  globalThis.window = Object.assign(view, {
    location,
    history: { replaceState() { location.hash = initialRoute; } },
    sessionStorage: { setItem() {} },
    localStorage: { getItem() { return null; }, setItem() {}, removeItem() {} },
    setTimeout, clearTimeout, setInterval, clearInterval,
  });
  const calls = t.mock.method(globalThis, "fetch", async (...args) => respond(...args));
  t.after(() => {
    delete globalThis.window;
    delete globalThis.document;
  });
  start({ initialSecret: "first fixture", initialRoute });
  return {
    elements,
    status: () => elements.get("ribbon-poll-state").textContent,
    banner: () => elements.get("banners").children[0]?.textContent || "",
    requests: (path) => calls.mock.calls.filter(call => call.arguments[0] === path).length,
    rotate() {
      location.hash = "#k=" + "n".repeat(43);
      view.dispatchEvent(new Event("hashchange"));
    },
  };
}

function findByClass(className, node) {
  const cls = node.className || (typeof node.getAttribute === "function" ? node.getAttribute("class") : "") || "";
  const classes = String(cls).split(/\s+/);
  if (classes.includes(className)) return node;
  for (const child of node.children || []) {
    const match = findByClass(className, child);
    if (match) return match;
  }
  return undefined;
}

function collectText(node) {
  const parts = [];
  if (node.textContent) parts.push(node.textContent);
  for (const child of node.children || []) {
    parts.push(collectText(child));
  }
  return parts.join(" ");
}

for (const stalledPath of [session, meta, board]) {
  test(stalledPath + " deadline covers a partial JSON body", async t => {
    let stalledSignal;
    const app = openWorkbench(t, (path, { signal }) => {
      if (path !== stalledPath || stalledSignal) return success(path);
      stalledSignal = signal;
      const stream = new ReadableStream({
        start(controller) {
          controller.enqueue(new TextEncoder().encode("{"));
          signal.addEventListener("abort", () => controller.error(signal.reason));
        },
      });
      return new Response(stream, { status: path === session ? 201 : 200 });
    });
    await nextTurn();
    t.mock.timers.tick(4999);
    assert.equal(stalledSignal.aborted, false);
    t.mock.timers.tick(1);
    await nextTurn();
    assert.equal(stalledSignal.aborted, true);
    if (stalledPath === session) {
      assert.equal(app.status(), "Session error");
    } else {
      assert.equal(app.status(), "last observed (stale — reconnecting)");
      t.mock.timers.tick(2000);
      await nextTurn();
      assert.equal(app.requests(stalledPath), 2);
      assert.equal(app.status(), "Live (2s)");
    }
  });
}

test("late failed exchange cannot stop a newer session", async t => {
  let finishOldBody;
  const app = openWorkbench(t, path => {
    if (path !== session || finishOldBody) return success(path);
    // Control completion independently of abort to exercise a response already
    // delivered to fetch whose JSON result reaches the app after rotation.
    const stream = new ReadableStream({
      start(controller) {
        finishOldBody = () => {
          controller.enqueue(new TextEncoder().encode('{"message":"Expired fixture"}'));
          controller.close();
        };
      },
    });
    return new Response(stream, { status: 401 });
  });
  await nextTurn();
  app.rotate();
  await nextTurn();
  assert.equal(app.status(), "Live (2s)");
  finishOldBody();
  await nextTurn();
  assert.equal(app.status(), "Live (2s)");
  t.mock.timers.tick(2000);
  await nextTurn();
  assert.equal(app.requests(board), 2);
});

test("duplicate hashchange with identical launch secret does not replay POST /api/v1/session", async t => {
  const app = openWorkbench(t, path => success(path));
  await nextTurn();
  assert.equal(app.requests(session), 1);
  app.rotate();
  await nextTurn();
  assert.equal(app.requests(session), 2);
  // Repeating the exact same secret must be ignored rather than replaying a single-use secret.
  app.rotate();
  await nextTurn();
  assert.equal(app.requests(session), 2);
  assert.equal(app.status(), "Live (2s)");
});

test("expired link and revoked session offer recovery for redirected terminal input", async t => {
  for (const deniedPath of [session, board]) {
    await t.test(deniedPath, async t => {
      const app = openWorkbench(t, path => path === deniedPath
        ? new Response(null, { status: 401 })
        : success(path));
      await nextTurn();
      assert.match(app.banner(), /press Enter in the workbench terminal for a new link/i);
      assert.match(app.banner(), /restart golem workbench/i);
    });
  }
});

test("ops master-detail renders role labels, window toggle, latency split gate, timeline, and markdown report", t => {
  const { doc } = makeFakeDocument();
  globalThis.document = doc;
  t.after(() => { delete globalThis.document; });

  let shareOpened = false;
  const tab = createOpsTab({ onShareReport: () => { shareOpened = true; } });
  const model = {
    configured: true,
    provider: "llamacpp",
    backend_model: "gemma4:31b",
    id: "llamacpp/gemma4:31b",
    residency: { state: "loaded" },
  };
  const display = {
    residency: { state: "loaded", detail: "llama-swap /running" },
    activity: { state: "unknown", detail: "no reliable in-flight snapshot" },
    used_by_text: "embedding",
    used_by_labels: ["embedding (role: embed)"],
    loads_text: "2 observed loads (sampled every 2s)",
    stats: [
      {
        window: "15m",
        available: true,
        calls_text: "4",
        calls_short: "4",
        decode_short: "n/a",
        duration_short: "n/a",
        latency_split: null,
        coverage_text: "retained history unknown",
      },
      {
        window: "1h",
        available: true,
        calls_text: "19",
        calls_short: "19",
        decode_short: "40.9 tok/s",
        duration_short: "5.1s",
        latency_split: { prefill_pct: 24, decode_pct: 76, verdict: "Output-bound (76% decode)" },
        coverage_text: "retained history incomplete",
      },
    ],
  };
  const populated = {
    snapshot: {
      config: { source: "file" },
      backends: [{ id: "llamacpp", endpoint: "http://127.0.0.1:8080", reachability: { state: "ok" } }],
      models: [model],
    },
    display: {
      config_revision_short: "3f9c8a1",
      coverage_note: "stats are retained history",
      finding: { lead: "Finding:", tone: "", text: "1 local model currently loaded." },
      timeline: {
        span_label: "42m",
        ticks: [{ pos: 0, label: "start" }, { pos: 1, label: "now" }],
        lanes: [{
          id: model.id, provider: model.provider, backend_model: model.backend_model, configured: true,
          segments: [{ from: 0, to: 1, state: "loaded", note: "Currently loaded" }],
        }],
        has_error: false,
      },
      backends: [{ id: "llamacpp", runtime_text: "llama-swap v235 (supported)", reachability_text: "OK", reachability_tone: "ok", observation_text: "since 42m · 0 gaps" }],
      models: [display],
    },
  };

  tab.render(populated);
  assert.equal(findByClass("used-by-pill", tab.root).textContent, "embedding (role: embed)");
  assert.match(collectText(tab.root), /Output-bound \(76% decode\)/);
  assert.ok(findByClass("term-help", tab.root), "expected accessible .term-help tooltip button");
  assert.ok(findByClass("svg-frame", tab.root), "expected shared timeline SVG");

  // Switching to 15m (n < 5) hides the latency split bar and shows the honesty explanation.
  const [shortBtn, longBtn] = findByClass("window-toggle", tab.root).children;
  assert.equal(longBtn.getAttribute("aria-pressed"), "true");
  shortBtn.dispatchEvent(new Event("click"));
  assert.equal(shortBtn.getAttribute("aria-pressed"), "true");
  assert.match(collectText(tab.root), /requires n ≥ 5 retained samples/);

  // Re-polling preserves the chosen 15m window.
  tab.render(populated);
  assert.equal(shortBtn.getAttribute("aria-pressed"), "true");

  // Share report button invokes callback and Markdown export includes sanitized model/backend rows.
  const shareBtn = findByClass("insight-actions", tab.root).children[0];
  shareBtn.dispatchEvent(new Event("click"));
  assert.equal(shareOpened, true);
  const md = tab.buildMarkdownReport();
  assert.match(md, /## Golem Workbench — Ops Snapshot/);
  assert.match(md, /`gemma4:31b`/);
  assert.match(md, /Redacted read-only export/);
});

test("resuming after a >6s pause does not flash connection_lost before resume poll settles", async t => {
  let releaseResumeBoard;
  let boardCalls = 0;
  const app = openWorkbench(t, path => {
    if (path !== board) return success(path);
    boardCalls += 1;
    if (boardCalls === 2) {
      return new Promise(resolve => {
        releaseResumeBoard = () => resolve(success(path));
      });
    }
    return success(path);
  });
  await nextTurn();
  assert.equal(app.status(), "Live (2s)");

  // Pause polling, advance virtual clock well past STALE_POLL_GRACE_MS (6000ms), then resume.
  const pauseBtn = app.elements.get("btn-pause");
  pauseBtn.dispatchEvent(new Event("click"));
  assert.equal(app.status(), "Paused");
  t.mock.timers.tick(10000);
  pauseBtn.dispatchEvent(new Event("click"));
  assert.equal(app.status(), "Live (2s)");

  // Age tick while resume poll is still in flight must NOT flash connection_lost.
  t.mock.timers.tick(1000);
  assert.equal(app.status(), "Live (2s)");
  assert.equal(app.banner(), "");

  releaseResumeBoard();
  await nextTurn();
  assert.equal(app.status(), "Live (2s)");
});

test("report copy button surfaces clipboard errors instead of claiming Copied", async t => {
  const app = openWorkbench(t, path => success(path));
  await nextTurn();

  const origNav = Object.getOwnPropertyDescriptor(globalThis, "navigator");
  t.after(() => {
    if (origNav) Object.defineProperty(globalThis, "navigator", origNav);
    else delete globalThis.navigator;
  });

  const copyBtn = document.getElementById("report-copy-btn");
  document.getElementById("report-preview").textContent = "# sample";

  Object.defineProperty(globalThis, "navigator", {
    configurable: true,
    value: { clipboard: { writeText: () => Promise.reject(new Error("denied")) } },
  });
  copyBtn.dispatchEvent(new Event("click"));
  await nextTurn();
  assert.equal(copyBtn.textContent, "Copy failed");

  Object.defineProperty(globalThis, "navigator", {
    configurable: true,
    value: {},
  });
  copyBtn.dispatchEvent(new Event("click"));
  assert.equal(copyBtn.textContent, "Clipboard unavailable");
});

test("markdown export escapes backticks and strips newlines in finding and model names", t => {
  const { doc } = makeFakeDocument();
  globalThis.document = doc;
  t.after(() => { delete globalThis.document; });

  const tab = createOpsTab();
  tab.render({
    snapshot: {
      config: { source: "file" },
      backends: [{ id: "local`id", reachability: { state: "ok" } }],
      models: [{ configured: true, provider: "local`id", backend_model: "m`1|bad\nline", id: "x" }],
    },
    display: {
      config_revision_short: "abc12345",
      coverage_note: "line1\nline2",
      finding: { lead: "Finding:", tone: "warn", text: "first line\n## injected heading" },
      backends: [{ id: "local`id", reachability_text: "OK" }],
      models: [{ residency: { state: "loaded" }, used_by_text: "agent", stats: [] }],
    },
  });

  const md = tab.buildMarkdownReport();
  assert.ok(!md.includes("\n## injected heading"), "finding newlines must be flattened");
  assert.match(md, /``m`1\\\|bad line``/);
  assert.match(md, /- \*\*Coverage:\*\* line1 line2/);
});

test("clicking a hover-opened helpTerm pins tooltip open instead of toggling it closed", t => {
  const { doc } = makeFakeDocument();
  globalThis.document = doc;
  t.after(() => { delete globalThis.document; });

  const [btn, tip] = helpTerm("Reachability", "reachability");
  // Simulate a tooltip already opened via hover/interest (not yet pinned by click).
  tip.matches = (sel) => sel === ":popover-open";

  let prevented = false;
  const ev = new Event("click", { cancelable: true });
  const origPrevent = ev.preventDefault.bind(ev);
  ev.preventDefault = () => { prevented = true; origPrevent(); };
  btn.dispatchEvent(ev);
  assert.equal(prevented, true, "first click on hover-opened tooltip must prevent native toggle-close");
  assert.equal(tip._pinnedByClick, true);

  // Second click allows native toggle-close and clears pinned state.
  let secondPrevented = false;
  const ev2 = new Event("click", { cancelable: true });
  ev2.preventDefault = () => { secondPrevented = true; };
  btn.dispatchEvent(ev2);
  assert.equal(secondPrevented, false);
  assert.equal(tip._pinnedByClick, false);
});

test("cold-open deep link to #/runs survives /api/v1/meta and stays mounted across Ops polls", async t => {
  t.mock.timers.enable({ apis: ["setTimeout", "setInterval"] });
  const { doc, elements } = makeFakeDocument();
  globalThis.document = doc;
  const view = new EventTarget();
  const location = { hash: "#/runs?run=r1", pathname: "/" };
  globalThis.window = Object.assign(view, {
    location,
    history: { replaceState() {} },
    sessionStorage: { setItem() {}, getItem() { return null; }, removeItem() {} },
    localStorage: { getItem() { return null; }, setItem() {}, removeItem() {} },
    setTimeout, clearTimeout, setInterval, clearInterval,
  });
  const calls = t.mock.method(globalThis, "fetch", async (path) => success(path));
  t.after(() => {
    delete globalThis.window;
    delete globalThis.document;
  });

  start({ initialSecret: "first fixture", initialRoute: "#/runs?run=r1" });
  await nextTurn();
  await nextTurn();

  const mainChild = elements.get("main-content").children[0];
  assert.equal(mainChild?.getAttribute("id"), "runs-tab-root", "Runs tab must stay mounted after Ops poll");
  assert.ok(calls.mock.calls.some((c) => c.arguments[0] === runsAPI), "Runs tab should fetch /api/v1/runs");
  assert.equal(elements.get("footer-endpoint").textContent, "GET /api/v1/runs");

  // Advance another 2s Ops poll: Runs tab MUST stay mounted (never hijacked back to Ops).
  t.mock.timers.tick(2000);
  await nextTurn();
  assert.equal(elements.get("main-content").children[0]?.getAttribute("id"), "runs-tab-root");
});

test("Profiles What-if outage simulator is strictly in-memory (zero HTTP) and labels simulated state", t => {
  const { doc } = makeFakeDocument();
  globalThis.document = doc;
  const fetchMock = t.mock.method(globalThis, "fetch", async () => {
    throw new Error("What-if simulator must never emit HTTP requests");
  });
  t.after(() => { delete globalThis.document; });

  const tab = createProfilesTab();
  tab.render({
    active: { ready: true, revision: "abc12345" },
    profiles: {
      profiles: [{
        id: "active",
        label: "Active models.json",
        provenance: "active",
        providers: [
          { name: "local", endpoint: "http://127.0.0.1:8080", api_format: "openai-compat", loopback: true, ops_state: "ok", auth_kind: "none", auth_label: "None (loopback)" },
          { name: "ollama", endpoint: "http://localhost:11434", api_format: "ollama", loopback: true, ops_state: "ok", auth_kind: "none", auth_label: "None (loopback)" },
        ],
        roles: [{
          use_case: "chat",
          primary: "local/qwen3:8b",
          primary_provider: "local",
          primary_model: "qwen3:8b",
          fallbacks: [{ selector: "ollama/llama3:latest", provider: "ollama", backend_model: "llama3:latest", reachability: "ok", is_fallback: true }],
          chain: [
            { selector: "local/qwen3:8b", provider: "local", backend_model: "qwen3:8b", reachability: "ok", is_fallback: false },
            { selector: "ollama/llama3:latest", provider: "ollama", backend_model: "llama3:latest", reachability: "ok", is_fallback: true },
          ],
          health: "primary_reachable",
          health_label: "Primary reachable",
        }],
      }],
    },
    recipes: { state: "empty", recipes: [], problems: [] },
    consult: { status: "disabled", consultants: [] },
    display: { headline: "All 1 observed local route(s) reachable on primary", tone: "ok", finding_text: "1 primary reachable", markdown_report: "# Report" },
  });

  const toggleBtn = findByClass("whatif-toggle", tab.root);
  assert.ok(toggleBtn, "expected what-if toggle button for local provider");
  toggleBtn.dispatchEvent(new Event("click"));

  const text = collectText(tab.root);
  assert.match(text, /Simulated — live backends untouched/);
  assert.match(text, /\(Simulated\) Fallback available/);
  assert.equal(fetchMock.mock.calls.length, 0, "What-if simulator must emit zero HTTP calls");
});

test("Profiles What-if simulator reports Unknown instead of Blocked when fallback reachability is unobserved", t => {
  const { doc } = makeFakeDocument();
  globalThis.document = doc;
  t.after(() => { delete globalThis.document; });

  const tab = createProfilesTab();
  tab.render({
    active: { ready: true, revision: "abc12345" },
    profiles: {
      profiles: [{
        id: "active",
        label: "Active models.json",
        provenance: "active",
        providers: [
          { name: "local", endpoint: "http://127.0.0.1:8080", api_format: "openai-compat", loopback: true, ops_state: "ok", auth_kind: "none", auth_label: "None (loopback)" },
          { name: "direct", endpoint: "http://127.0.0.1:8081", api_format: "openai-compat", loopback: true, ops_state: "not_observed", auth_kind: "none", auth_label: "None (loopback)" },
        ],
        roles: [{
          use_case: "chat",
          primary: "local/qwen3:8b",
          primary_provider: "local",
          primary_model: "qwen3:8b",
          fallbacks: [{ selector: "direct/qwen3:4b", provider: "direct", backend_model: "qwen3:4b", reachability: "not_observed", is_fallback: true }],
          chain: [
            { selector: "local/qwen3:8b", provider: "local", backend_model: "qwen3:8b", reachability: "ok", is_fallback: false },
            { selector: "direct/qwen3:4b", provider: "direct", backend_model: "qwen3:4b", reachability: "not_observed", is_fallback: true },
          ],
          health: "primary_reachable",
          health_label: "Primary reachable",
        }],
      }],
    },
    recipes: { state: "empty", recipes: [], problems: [] },
    consult: { status: "disabled", consultants: [] },
    display: { headline: "All 1 observed local route(s) reachable on primary", tone: "ok", finding_text: "1 primary reachable", markdown_report: "# Report" },
  });

  // Toggle only "local" down -> fallback "direct" is not_observed, so health must be Unknown, not Blocked.
  const toggles = [];
  (function walk(n) {
    const cls = String(n.className || "").split(/\s+/);
    if (cls.includes("whatif-toggle")) toggles.push(n);
    for (const c of n.children || []) walk(c);
  })(tab.root);
  assert.equal(toggles.length, 2);
  toggles[0].dispatchEvent(new Event("click"));

  let text = collectText(tab.root);
  assert.match(text, /\(Simulated\) Unknown \(not observed\)/);
  assert.doesNotMatch(text, /\(Simulated\) Blocked/);
  assert.match(text, /1 unknown across 1 use case\(s\)/);

  // Now also simulate "direct" down -> all hops unreachable -> Blocked.
  const refreshedToggles = [];
  (function walk(n) {
    const cls = String(n.className || "").split(/\s+/);
    if (cls.includes("whatif-toggle")) refreshedToggles.push(n);
    for (const c of n.children || []) walk(c);
  })(tab.root);
  refreshedToggles[1].dispatchEvent(new Event("click"));
  text = collectText(tab.root);
  assert.match(text, /\(Simulated\) Blocked \(unreachable\)/);
});

test("Runs tab renders recorded waterfall, point markers, and independent receipt ledger", t => {
  const { doc } = makeFakeDocument();
  globalThis.document = doc;
  t.after(() => { delete globalThis.document; });

  const tab = createRunsTab();
  tab.render({
    telemetry: {
      state: "ok",
      runs: [{
        run_id: "run-937",
        status: "completed",
        duration_ms: 500,
        steps: 1,
        tool_calls: 1,
        max_used_pct: 0.42,
        timing_source: "recorded",
        primary_model: "local/qwen3:8b",
        spans: [
          { span_id: "s-stage", kind: "runtime_stage", step: 0, label: "assemble", offset_ms: 0, duration_ms: 0, point_marker: true },
          { span_id: "s-step", kind: "model_step", step: 0, label: "local/qwen3:8b", provider: "local", backend_model: "qwen3:8b", offset_ms: 10, duration_ms: 300, point_marker: false },
          { span_id: "s-tool", kind: "tool_call", step: 0, label: "read_file", tool_name: "read_file", offset_ms: 315, duration_ms: 80, point_marker: false, invoked: true },
        ],
        pressure_points: [{ step: 0, offset_ms: 10, used_pct: 0.42, cached_reported: true, cached_ratio: 0.75 }],
      }],
    },
    receipts: {
      state: "ok",
      key_state: "available",
      receipts: [{ sequence: 1, mutation_id: "MUT123", timestamp: "2026-12-10T12:00:00Z", status: "verified_applied", operation: "modify", before_hash_short: "aaaa", after_hash_short: "bbbb" }],
    },
    display: {
      summary_line: "1 recent runs",
      telemetry_scope_notice: "Global user telemetry",
      receipts_scope_notice: "Current workspace ledger",
      traces_disclosure: "Stage 2 -include-traces",
      receipts_headline: "1/1 recent workspace receipts verified",
      receipts_tone: "ok",
      runs: [{ run_id: "run-937", headline: "Completed cleanly", tone: "ok", finding_text: "1 step", timing_notice: "Recorded", markdown_report: "# Run 937" }],
    },
  });

  const text = collectText(tab.root);
  assert.match(text, /run-937/);
  assert.match(text, /Verified \(applied\)/);
  assert.match(text, /Stage 2 -include-traces/);
  assert.equal(tab.buildMarkdownReport(), "# Run 937");
  const inspect = findVisible(tab.root, node => node.getAttribute("aria-label") === "Inspect span");
  assert.equal(inspect.tagName, "SELECT");
  inspect.value = "s-tool";
  inspect.dispatchEvent(new Event("change"));
  assert.equal(inspect.value, "s-tool");
  assert.ok(findVisible(tab.root, node => node.textContent === "s-tool"));
});

function findVisible(node, match) {
  if (node.hidden) return undefined;
  if (match(node)) return node;
  for (const child of node.children || []) {
    const found = findVisible(child, match);
    if (found) return found;
  }
}

for (const [route, api] of [["#/profiles", configAPI], ["#/runs", runsAPI]]) {
  test(route + " retries a failed cold load and lets a slow response finish across polls", async t => {
    let attempts = 0;
    let finished = 0;
    const app = openWorkbench(t, (path, { signal }) => {
      if (path !== api) return success(path);
      if (++attempts === 1) return new Response(null, { status: 503 });
      return new Promise((resolve, reject) => {
        const timer = setTimeout(() => {
          finished++;
          resolve(success(path));
        }, 3000);
        signal.addEventListener("abort", () => {
          clearTimeout(timer);
          reject(signal.reason);
        });
      });
    }, route);
    await nextTurn();
    for (let i = 0; i < 6; i++) {
      t.mock.timers.tick(1000);
      await nextTurn();
    }
    assert.ok(app.requests(board) >= 3);
    assert.ok(finished > 0, "polls must allow the retried request to finish");
  });
}

test("Runs matches provider and model together, and offers the report with no matching runs", t => {
  globalThis.document = makeFakeDocument().doc;
  t.after(() => { delete globalThis.document; });
  const tab = createRunsTab();
  const params = new URLSearchParams({ provider: "alpha", model: "org/model" });
  tab.applyRoute(params);
  tab.render({
    telemetry: { runs: [
      { run_id: "alpha-run", models: ["alpha/org/model"] },
      { run_id: "beta-run", models: ["beta/org/model"] },
    ] },
    receipts: { state: "ok", receipts: [] },
    display: { default_markdown_report: "# Receipts" },
  });
  assert.match(collectText(tab.root), /alpha-run/);
  assert.doesNotMatch(collectText(tab.root), /beta-run/);
  params.set("provider", "other");
  tab.applyRoute(params);
  assert.ok(findVisible(tab.root, n => n.textContent === "Share report (.md)"));
  assert.equal(tab.buildMarkdownReport(), "# Receipts");
});

test("Profiles links to Ops only for a matched endpoint and supports keyboard diagram selection", t => {
  globalThis.document = makeFakeDocument().doc;
  t.after(() => { delete globalThis.document; });
  const tab = createProfilesTab({ onNavigate() {} });
  function profile(id, port, matched) {
    return {
      id, label: id, provenance: id === "active" ? "active" : "user",
      providers: [{ name: "local", endpoint: "http://localhost:" + port, loopback: true, ops_matched: matched }],
      roles: [{ use_case: "chat", primary: "local/org/model", primary_provider: "local", primary_model: "org/model", chain: [] }],
    };
  }
  tab.render({ profiles: { profiles: [profile("active", 8000, true), profile("user/saved", 9000, false)] } });
  const link = n => n.textContent === "Inspect in Ops →";
  assert.ok(findVisible(tab.root, link));
  tab.applyRoute(new URLSearchParams({ profile: "user/saved" }));
  assert.equal(findVisible(tab.root, link), undefined);
  const select = findVisible(tab.root, n => n.tagName === "SELECT" && n.getAttribute("aria-label") === "Focus route diagram");
  assert.ok(select);
  const value = select.children.at(-1).getAttribute("value");
  select.value = value;
  select.dispatchEvent(new Event("change"));
  assert.equal(select.value, value);
});
