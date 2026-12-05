// Safe DOM helpers (zero HTML-string parsing; textContent + createElementNS only)
// and focus-preserving keyed reconciliation.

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
      if (v === undefined || v === null) {
        continue;
      }
      const lower = k.toLowerCase();
      if (lower === "style" || lower.startsWith("on")) {
        continue;
      }
      node.setAttribute(k, String(v));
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
  for (const child of children) {
    if (child === null || child === undefined || child === false) {
      continue;
    }
    if (typeof child === "string" || typeof child === "number") {
      node.appendChild(document.createTextNode(String(child)));
    } else {
      node.appendChild(child);
    }
  }
  return node;
}

export function svgEl(tag, attrs = {}, ...children) {
  const node = document.createElementNS(SVG_NS, tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null) {
      continue;
    }
    const lower = k.toLowerCase();
    if (lower === "style" || lower.startsWith("on")) {
      continue;
    }
    node.setAttribute(k, String(v));
  }
  for (const child of children) {
    if (child === null || child === undefined || child === false) {
      continue;
    }
    if (typeof child === "string" || typeof child === "number") {
      node.appendChild(document.createTextNode(String(child)));
    } else {
      node.appendChild(child);
    }
  }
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
