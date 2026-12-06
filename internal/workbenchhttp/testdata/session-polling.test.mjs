// Run with node --test internal/workbenchhttp/testdata/session-polling.test.mjs.
// Exercise the real app with native Response/ReadableStream and virtual timers.
import assert from "node:assert/strict";
import { setImmediate as nextTurn } from "node:timers/promises";
import test from "node:test";
import { start } from "../assets/app.js";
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

// Minimal DOM for the shell and model cards.
class Element extends EventTarget {
  children = [];
  dataset = {};
  attributes = new Map();
  classList = { add() {}, remove() {} };
  textContent = "";

  append(...children) { this.children.push(...children); }
  appendChild(child) { this.append(child); }
  removeChild(child) { this.children.splice(this.children.indexOf(child), 1); }
  replaceChildren(...children) { this.children = children; }
  insertBefore(child, next) {
    assert.equal(next, null);
    this.append(child);
  }
  setAttribute(key, value) { this.attributes.set(key, value); }
  getAttribute(key) { return this.attributes.get(key); }
  removeAttribute(key) { this.attributes.delete(key); }
  querySelectorAll() { return []; }
}

function openWorkbench(t, respond) {
  t.mock.timers.enable({ apis: ["setTimeout", "setInterval"] });
  const elements = new Map();
  globalThis.document = {
    createElement: () => new Element(),
    getElementById(id) {
      if (!elements.has(id)) elements.set(id, new Element());
      return elements.get(id);
    },
  };
  const view = new EventTarget();
  const location = { hash: "#/ops", pathname: "/" };
  globalThis.window = Object.assign(view, {
    location,
    history: { replaceState() { location.hash = "#/ops"; } },
    sessionStorage: { setItem() {} },
    setTimeout, clearTimeout, setInterval, clearInterval,
  });
  const calls = t.mock.method(globalThis, "fetch", async (...args) => respond(...args));
  t.after(() => {
    delete globalThis.window;
    delete globalThis.document;
  });
  start({ initialSecret: "first fixture" });
  return {
    status: () => elements.get("ribbon-poll-state").textContent,
    banner: () => elements.get("banners").children[0].textContent,
    requests: (path) => calls.mock.calls.filter(call => call.arguments[0] === path).length,
    rotate() {
      location.hash = "#k=" + "n".repeat(43);
      view.dispatchEvent(new Event("hashchange"));
    },
  };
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

test("statistics window belongs to a card until it leaves the board", t => {
  globalThis.document = { createElement: () => new Element() };
  t.after(() => { delete globalThis.document; });
  const tab = createOpsTab();
  const model = { configured: true, provider: "local", backend_model: "example", id: "local/example" };
  const display = {
    residency: { state: "unknown" }, activity: { state: "unknown" },
    used_by_text: "embedding", used_by_labels: ["embedding (role: embed)"],
    stats: [{ window: "15m" }, { window: "1h" }],
  };
  const populated = { snapshot: { models: [model] }, display: { models: [display] } };
  function find(className, node = tab.root) {
    if (node.className === className) return node;
    for (const child of node.children) {
      const match = find(className, child);
      if (match) return match;
    }
  }
  tab.render(populated);
  assert.equal(find("used-by-pill").textContent, "embedding (role: embed)");
  const [short, long] = find("window-toggle").children;
  assert.equal(long.getAttribute("aria-pressed"), "true");
  short.dispatchEvent(new Event("click"));
  tab.render(populated);
  assert.equal(find("window-toggle").children[0], short);
  assert.equal(short.getAttribute("aria-pressed"), "true");

  tab.render({ snapshot: { models: [] }, display: { models: [] } });
  assert.equal(find("window-toggle"), undefined);
  tab.render(populated);
  const [newShort, newLong] = find("window-toggle").children;
  assert.notEqual(newShort, short);
  assert.equal(newShort.getAttribute("aria-pressed"), "false");
  assert.equal(newLong.getAttribute("aria-pressed"), "true");
});
