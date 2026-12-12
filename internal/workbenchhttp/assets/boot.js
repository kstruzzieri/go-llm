// Zero-import bootstrap entry script.
// 1. Applies any persisted Light (Stone) / Dark (Obsidian) color-scheme synchronously.
// 2. Captures #k=<43-char base64url> and scrubs location.hash synchronously BEFORE
//    any await, sessionStorage access, or child module import so a failed module
//    fetch can never leave the single-use launch secret in browser history.

try {
  const savedScheme = window.localStorage.getItem("golem-wb-scheme");
  if (savedScheme === "light" || savedScheme === "dark") {
    const metaScheme = document.querySelector('meta[name="color-scheme"]');
    if (metaScheme) {
      metaScheme.content = savedScheme;
    }
  }
} catch {
  // Ignore blocked localStorage.
}

const LAUNCH_HASH_RE = /^#k=([A-Za-z0-9_-]{43})$/;
const rawHash = window.location.hash || "";
const match = LAUNCH_HASH_RE.exec(rawHash);
const initialSecret = match ? match[1] : null;
const initialRoute = match
  ? "#/ops"
  : rawHash.startsWith("#/")
    ? rawHash
    : "#/ops";

if (match) {
  window.history.replaceState(null, "", window.location.pathname + initialRoute);
}

import("./app.js")
  .then((app) => {
    app.start({ initialSecret, initialRoute });
  })
  .catch(() => {
    const banners = document.getElementById("banners");
    if (banners) {
      const box = document.createElement("div");
      box.className = "banner banner-err";
      box.setAttribute("role", "alert");
      box.textContent =
        "Failed to load Golem Workbench module. Reload the page or press Enter in the workbench terminal for a new link. If terminal input is redirected, restart golem workbench for a new link.";
      banners.replaceChildren(box);
    }
    const status = document.getElementById("boot-status");
    if (status) {
      status.textContent = "Unable to initialize Workbench.";
    }
  });
