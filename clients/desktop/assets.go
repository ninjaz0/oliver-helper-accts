package main

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/web"
)

//go:embed frontend/*
var frontendAssets embed.FS

// contentSecurityPolicy only allows same-origin resources: no inline scripts or
// styles, no remote fonts/images, no plugins, no framing (docs §5, §7.4).
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
	"font-src 'self'; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"

// servedFiles is the complete list of static files the WebView may load. Everything
// else (other paths, directory listings, traversal attempts) is a 404.
var servedFiles = map[string]string{
	"checkup.js":       "text/javascript; charset=utf-8",
	"checkup-model.js": "text/javascript; charset=utf-8",
	"checkup.css":      "text/css; charset=utf-8",

	"popover.html":  "text/html; charset=utf-8",
	"settings.html": "text/html; charset=utf-8",
	"login.html":    "text/html; charset=utf-8",
	"boot.js":       "text/javascript; charset=utf-8",
	"bulletins.js":  "text/javascript; charset=utf-8",
	"notices.js":    "text/javascript; charset=utf-8",
	"ui.js":         "text/javascript; charset=utf-8",
	"exclusive.js":  "text/javascript; charset=utf-8",
	"popover.js":    "text/javascript; charset=utf-8",
	"settings.js":   "text/javascript; charset=utf-8",
	"shop.js":       "text/javascript; charset=utf-8",
	"quota.js":      "text/javascript; charset=utf-8",
	"install.js":    "text/javascript; charset=utf-8",
	"login.js":      "text/javascript; charset=utf-8",
	"app.css":       "text/css; charset=utf-8",
	"icons.svg":     "image/svg+xml",
}

// securityHeaders adds the CSP and nosniff to every response, including the Wails
// runtime and event payloads (installed as Assets.Middleware, the outermost layer).
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// assetHandler serves the embedded frontend plus /tokens.css, /motion.js and /qr.js straight
// from the web package, so the web pages and the desktop app share one file each. It is
// served through Wails' in-process asset server: no TCP listener is ever opened.
type assetHandler struct {
	files  fs.FS
	tokens []byte
	motion []byte
	qr     []byte
}

func newAssetHandler() http.Handler {
	sub, err := fs.Sub(frontendAssets, "frontend")
	if err != nil {
		panic(err) // the embed pattern guarantees the directory exists
	}
	return securityHeaders(&assetHandler{files: sub, tokens: web.TokensCSS, motion: web.MotionJS, qr: web.QRJS})
}

func (a *assetHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	var body []byte
	var ctype string
	if name == "tokens.css" {
		body, ctype = a.tokens, "text/css; charset=utf-8"
	} else if name == "motion.js" {
		body, ctype = a.motion, "text/javascript; charset=utf-8"
	} else if name == "qr.js" {
		body, ctype = a.qr, "text/javascript; charset=utf-8"
	} else if t, ok := servedFiles[name]; ok {
		b, err := fs.ReadFile(a.files, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		body, ctype = b, t
	} else {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}
