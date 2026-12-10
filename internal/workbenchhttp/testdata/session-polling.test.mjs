// Run with node --test internal/workbenchhttp/testdata/session-polling.test.mjs.
// Exercise the real app with native Response/ReadableStream and virtual timers.
import assert from "node:assert/strict";
import { setImmediate as nextTurn } from "node:timers/promises";
import test from "node:test";
import { start } from "../assets/app.js";
import { helpTerm } from "../assets/dom.js";
import { createOpsTab } from "../assets/tabs/ops.js";

const session = "/api/v1/session";
const meta = "/api/v1/meta";
const board = "/api/v1/ops/board";

function success(path) {
  switch (path) {
    case session:
      return Response.json({ token: "fixture" }, { status: 201 });
    case meta:
      return Response.json({ mode: "read_only" });
    case board:
      return Response.json({ snapshot: {}, display: {} });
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

function openWorkbench(t, respond) {
  t.mock.timers.enable({ apis: ["setTimeout", "setInterval"] });
  const { doc, elements } = makeFakeDocument();
  globalThis.document = doc;
  const view = new EventTarget();
  const location = { hash: "#/ops", pathname: "/" };
  globalThis.window = Object.assign(view, {
    location,
    history: { replaceState() { location.hash = "#/ops"; } },
    sessionStorage: { setItem() {} },
    localStorage: { getItem() { return null; }, setItem() {}, removeItem() {} },
    setTimeout, clearTimeout, setInterval, clearInterval,
  });
  const calls = t.mock.method(globalThis, "fetch", async (...args) => respond(...args));
  t.after(() => {
    delete globalThis.window;
    delete globalThis.document;
  });
  start({ initialSecret: "first fixture" });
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
