package workbenchhttp

import (
	"encoding/json"
	"net/http"
	"strings"
)

const (
	// HeaderWorkbench is the required custom request header on POST /api/v1/session.
	HeaderWorkbench = "X-Golem-Workbench"
	// HeaderSession is the per-tab capability session token header required on
	// authenticated /api/v1/* endpoints.
	HeaderSession = "X-Golem-Workbench-Session"

	newLinkHint = "press Enter in the workbench terminal or restart golem workbench for a new link"

	workbenchCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'; require-trusted-types-for 'script'"
)

type authMode int

const (
	authNone authMode = iota
	authBootstrap
	authSession
)

type routeSpec struct {
	method  string
	auth    authMode
	handler http.HandlerFunc
}

type apiError struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
}

func writeSecurityHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Content-Security-Policy", workbenchCSP)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, apiError{Error: code, Message: msg})
}

// newBoundaryHandler returns an http.Handler enforcing the §4.2 universal
// security headers and the §4.3 ordered boundary checks before dispatching to
// an explicit exact-path route table (never http.ServeMux).
func newBoundaryHandler(expectedHost string, sessions *SessionStore, routes map[string]routeSpec) http.Handler {
	expectedOrigin := "http://" + expectedHost
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSecurityHeaders(w.Header())

		raw := rawRequestTarget(r)
		if !validRawTarget(r, raw) {
			writeError(w, http.StatusBadRequest, "invalid_request_target", "request target must be a canonical origin-form path")
			return
		}

		if hasDuplicateBoundaryHeaders(r.Header) {
			writeError(w, http.StatusBadRequest, "duplicate_header", "duplicate boundary or authentication header")
			return
		}

		if r.Host != expectedHost {
			writeError(w, http.StatusForbidden, "forbidden_host", "request host does not match listener")
			return
		}

		if r.Method == http.MethodOptions {
			writeError(w, http.StatusForbidden, "forbidden_method", "CORS preflight is not supported")
			return
		}

		if !validOrigin(r, expectedOrigin) {
			writeError(w, http.StatusForbidden, "forbidden_origin", "request origin is not allowed")
			return
		}

		if !validFetchSite(r, raw) {
			writeError(w, http.StatusForbidden, "forbidden_fetch_site", "cross-origin fetch is not allowed")
			return
		}

		spec, ok := routes[raw]
		if !ok {
			writeError(w, http.StatusNotFound, "not_found", "route not found")
			return
		}

		if r.Method != spec.method {
			w.Header().Set("Allow", spec.method)
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}

		switch spec.auth {
		case authBootstrap:
			if r.Header.Get(HeaderWorkbench) != "1" {
				writeError(w, http.StatusForbidden, "missing_workbench_header", "X-Golem-Workbench: 1 header required")
				return
			}
		case authSession:
			tok := r.Header.Get(HeaderSession)
			if sessions == nil || !sessions.Validate(tok) {
				writeError(w, http.StatusUnauthorized, "unauthorized", "session ended: "+newLinkHint)
				return
			}
		}

		spec.handler(w, r)
	})
}

func rawRequestTarget(r *http.Request) string {
	if r.RequestURI != "" {
		return r.RequestURI
	}
	if r.URL != nil {
		return r.URL.RequestURI()
	}
	return ""
}

func validRawTarget(r *http.Request, raw string) bool {
	if r.Method == http.MethodOptions && raw == "*" {
		return true
	}
	if !strings.HasPrefix(raw, "/") {
		return false
	}
	if r.URL != nil && ((r.RequestURI == "" && r.URL.IsAbs()) || r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.Opaque != "") {
		return false
	}
	if strings.ContainsAny(raw, "?#\\") || strings.Contains(raw, "//") {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return false
		}
	}
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%00") {
		return false
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func hasDuplicateBoundaryHeaders(h http.Header) bool {
	for _, key := range []string{"Origin", HeaderWorkbench, HeaderSession, "Sec-Fetch-Site", "Sec-Fetch-Mode"} {
		if len(h.Values(key)) > 1 {
			return true
		}
	}
	return false
}

func validOrigin(r *http.Request, expectedOrigin string) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return r.Method == http.MethodGet || r.Method == http.MethodHead
	}
	return origins[0] == expectedOrigin
}

func validFetchSite(r *http.Request, raw string) bool {
	sites := r.Header.Values("Sec-Fetch-Site")
	if len(sites) == 0 {
		return true
	}
	site := sites[0]
	if site == "same-origin" {
		return true
	}
	isRootGet := r.Method == http.MethodGet && raw == "/"
	if !isRootGet {
		return false
	}
	switch site {
	case "none":
		return true
	case "same-site", "cross-site":
		return r.Header.Get("Sec-Fetch-Mode") == "navigate"
	default:
		return false
	}
}
