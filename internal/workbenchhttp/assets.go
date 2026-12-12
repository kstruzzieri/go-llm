package workbenchhttp

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed assets/golem.svg assets/index.html assets/workbench.css assets/boot.js assets/app.js assets/dom.js assets/tabs/ops.js assets/tabs/runs.js assets/tabs/profiles.js
var embeddedAssets embed.FS

type assetEntry struct {
	file        string
	contentType string
}

// allowedAssets maps exact HTTP paths to embedded files and explicit MIME types.
// index.html is served only at "/" (never under /assets/).
var allowedAssets = map[string]assetEntry{
	"/assets/golem.svg":        {file: "assets/golem.svg", contentType: "image/svg+xml"},
	"/":                        {file: "assets/index.html", contentType: "text/html; charset=utf-8"},
	"/assets/workbench.css":    {file: "assets/workbench.css", contentType: "text/css; charset=utf-8"},
	"/assets/boot.js":          {file: "assets/boot.js", contentType: "text/javascript; charset=utf-8"},
	"/assets/app.js":           {file: "assets/app.js", contentType: "text/javascript; charset=utf-8"},
	"/assets/dom.js":           {file: "assets/dom.js", contentType: "text/javascript; charset=utf-8"},
	"/assets/tabs/ops.js":      {file: "assets/tabs/ops.js", contentType: "text/javascript; charset=utf-8"},
	"/assets/tabs/runs.js":     {file: "assets/tabs/runs.js", contentType: "text/javascript; charset=utf-8"},
	"/assets/tabs/profiles.js": {file: "assets/tabs/profiles.js", contentType: "text/javascript; charset=utf-8"},
}

func makeAssetHandler(entry assetEntry) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		data, err := fs.ReadFile(embeddedAssets, entry.file)
		if err != nil {
			writeError(w, http.StatusNotFound, "not_found", "asset not found")
			return
		}
		w.Header().Set("Content-Type", entry.contentType)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}
