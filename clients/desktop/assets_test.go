package main

import (
	"bytes"
	"encoding/xml"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/web"
)

func serve(h http.Handler, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestAssetSecurityHeadersOnEveryResponse(t *testing.T) {
	h := newAssetHandler()
	cases := []struct {
		method, path string
		status       int
	}{
		{"GET", "/popover.html?platform=mac&theme=dark", 200},
		{"GET", "/tokens.css", 200},
		{"HEAD", "/settings.html", 200},
		{"GET", "/", 404},
		{"GET", "/missing.js", 404},
		{"GET", "/../go.mod", 404},
		{"GET", "/frontend/popover.html", 404},
		{"GET", "/%2e%2e/app.go", 404},
		{"POST", "/popover.html", 405},
		{"PUT", "/tokens.css", 405},
	}
	for _, tc := range cases {
		rec := serve(h, tc.method, tc.path)
		if rec.Code != tc.status {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, rec.Code, tc.status)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != contentSecurityPolicy {
			t.Errorf("%s %s CSP = %q", tc.method, tc.path, got)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s %s nosniff = %q", tc.method, tc.path, got)
		}
	}
	if got := serve(h, "POST", "/x").Header().Get("Allow"); got != "GET, HEAD" {
		t.Errorf("Allow = %q", got)
	}
}

func TestAssetCSPIsStrict(t *testing.T) {
	for _, want := range []string{
		"default-src 'self'", "script-src 'self'", "style-src 'self'", "img-src 'self' data:", "font-src 'self'",
		"connect-src 'self'", "object-src 'none'", "base-uri 'none'", "frame-ancestors 'none'",
	} {
		if !strings.Contains(contentSecurityPolicy, want) {
			t.Errorf("CSP lacks %q", want)
		}
	}
	for _, bad := range []string{"unsafe-inline", "unsafe-eval", "http:", "https:", "*"} {
		if strings.Contains(contentSecurityPolicy, bad) {
			t.Errorf("CSP contains %q", bad)
		}
	}
}

func TestAssetServing(t *testing.T) {
	h := newAssetHandler()
	rec := serve(h, "GET", "/tokens.css")
	if !bytes.Equal(rec.Body.Bytes(), web.TokensCSS) || rec.Header().Get("Content-Type") != "text/css; charset=utf-8" {
		t.Fatalf("/tokens.css: %q, %d bytes", rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	rec = serve(h, "GET", "/motion.js")
	if len(web.MotionJS) == 0 || !bytes.Equal(rec.Body.Bytes(), web.MotionJS) || rec.Header().Get("Content-Type") != "text/javascript; charset=utf-8" {
		t.Fatalf("/motion.js: %q, %d bytes", rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	rec = serve(h, "GET", "/qr.js")
	if len(web.QRJS) == 0 || !bytes.Equal(rec.Body.Bytes(), web.QRJS) || rec.Header().Get("Content-Type") != "text/javascript; charset=utf-8" {
		t.Fatalf("/qr.js: %q, %d bytes", rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	sub, _ := fs.Sub(frontendAssets, "frontend")
	for name, ctype := range servedFiles {
		want, err := fs.ReadFile(sub, name)
		if err != nil {
			t.Fatalf("%s is allow-listed but not embedded: %v", name, err)
		}
		if bytes.Contains(want, []byte("/* placeholder */")) {
			t.Errorf("%s is still a placeholder", name)
		}
		rec := serve(h, "GET", "/"+name)
		if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), want) || rec.Header().Get("Content-Type") != ctype {
			t.Errorf("/%s: %d %q", name, rec.Code, rec.Header().Get("Content-Type"))
		}
		head := serve(h, "HEAD", "/"+name)
		if head.Body.Len() != 0 || head.Header().Get("Content-Length") != rec.Header().Get("Content-Length") {
			t.Errorf("HEAD /%s: body %d, length %q", name, head.Body.Len(), head.Header().Get("Content-Length"))
		}
	}
	// Every embedded file is allow-listed (nothing ships that cannot be loaded).
	_ = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if _, ok := servedFiles[p]; !ok {
				t.Errorf("embedded file %s is not served", p)
			}
		}
		return nil
	})
}

func frontendFiles(t *testing.T, ext string) map[string]string {
	t.Helper()
	out := map[string]string{}
	matches, _ := filepath.Glob(filepath.Join("frontend", "*"+ext))
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(m)] = strings.ReplaceAll(string(b), "\r\n", "\n")
	}
	if len(out) == 0 {
		t.Fatalf("no frontend/*%s files", ext)
	}
	return out
}

// The CSP forbids inline script/style; make sure no page relies on them.
func TestFrontendHTMLIsCSPClean(t *testing.T) {
	inlineScript := regexp.MustCompile(`(?is)<script(?:\s[^>]*)?>\s*[^<\s]`)
	scriptSrc := regexp.MustCompile(`(?i)<script\b[^>]*\bsrc="([^"]+)"`)
	linkHref := regexp.MustCompile(`(?i)<link\b[^>]*\bhref="([^"]+)"`)
	for name, src := range frontendFiles(t, ".html") {
		if inlineScript.MatchString(src) {
			t.Errorf("%s has an inline <script>", name)
		}
		for _, bad := range []string{"<style", " style=", "javascript:", "http://", "https://", "<iframe", "<object", "<embed"} {
			if strings.Contains(strings.ToLower(src), bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
		if regexp.MustCompile(`(?i)\son[a-z]+\s*=`).MatchString(src) {
			t.Errorf("%s has an inline event handler", name)
		}
		win := strings.TrimSuffix(name, ".html")
		if !strings.Contains(src, `data-window="`+win+`"`) {
			t.Errorf("%s does not declare data-window=%q", name, win)
		}
		if i, j := strings.Index(src, `src="boot.js"`), strings.Index(src, `<link`); i < 0 || i > j {
			t.Errorf("%s must load boot.js synchronously before any stylesheet", name)
		}
		for _, m := range append(scriptSrc.FindAllStringSubmatch(src, -1), linkHref.FindAllStringSubmatch(src, -1)...) {
			ref := m[1]
			if _, ok := servedFiles[ref]; !ok && ref != "tokens.css" {
				t.Errorf("%s references %q which is not served", name, ref)
			}
		}
	}
	for name, src := range frontendFiles(t, ".js") {
		src = strings.ReplaceAll(src, "'http://www.w3.org/2000/svg'", "SVGNS")
		for _, bad := range []string{".innerHTML", ".outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "setAttribute('style'", "localStorage", "http://", "https://"} {
			if strings.Contains(src, bad) {
				t.Errorf("%s uses %q", name, bad)
			}
		}
		if name != "boot.js" && name != "ui.js" && strings.Contains(src, "/wails/runtime.js") {
			t.Errorf("%s imports the runtime directly; go through ui.js", name)
		}
	}
	ui := frontendFiles(t, ".js")["ui.js"]
	if !strings.Contains(ui, `from '/wails/runtime.js'`) || !strings.Contains(ui, `'main.Bridge.Call'`) {
		t.Error("ui.js must call main.Bridge.Call through /wails/runtime.js")
	}
}

// boot.js is specified verbatim in the design doc (§1).
func TestBootJSMatchesSpec(t *testing.T) {
	doc := readDesignDoc(t)
	start := strings.Index(doc, "// boot.js")
	end := strings.Index(doc[start:], "```")
	want := strings.TrimSpace(doc[start : start+end])
	got := strings.TrimSpace(frontendFiles(t, ".js")["boot.js"])
	if got != want {
		t.Errorf("boot.js differs from docs §1:\n%s\n---\n%s", got, want)
	}
}

func readDesignDoc(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "desktop-ui-design.md"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

type sprite struct {
	Symbols []struct {
		ID    string `xml:"id,attr"`
		Inner []byte `xml:",innerxml"`
	} `xml:"symbol"`
}

func TestIconSprite(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("frontend", "icons.svg"))
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	var s sprite
	if err := xml.Unmarshal(raw, &s); err != nil {
		t.Fatalf("icons.svg is not valid XML: %v", err)
	}
	ids := map[string]bool{}
	for _, sym := range s.Symbols {
		ids[sym.ID] = true
		if bytes.Contains(sym.Inner, []byte("var(")) || bytes.Contains(sym.Inner, []byte("style=")) {
			t.Errorf("symbol %s uses var()/style, which CSP-safe sprites cannot", sym.ID)
		}
	}
	// Every path of docs §4.2 is copied verbatim (check-circle-solid inherits its
	// check stroke instead of var(--icon-on-fill)).
	doc := readDesignDoc(t)
	start := strings.Index(doc, "### 4.2")
	block := doc[start : start+strings.Index(doc[start:], "### 4.3")]
	specSyms := regexp.MustCompile(`<symbol id="(i-[a-z-]+)"[^\n]*</symbol>`).FindAllStringSubmatch(block, -1)
	if len(specSyms) < 35 {
		t.Fatalf("parsed only %d symbols from the spec", len(specSyms))
	}
	for _, m := range specSyms {
		line := m[0]
		if m[1] == "i-check-circle-solid" {
			line = strings.Replace(line, ` stroke="var(--icon-on-fill, #fff)" stroke-width="2"`, ` fill="none" stroke-width="2"`, 1)
		}
		if !bytes.Contains(raw, []byte(line)) {
			t.Errorf("icons.svg lacks the spec symbol %s verbatim", m[1])
		}
	}
	if !ids["i-brand"] {
		t.Error("icons.svg lacks the brand mark")
	}
	// Every icon the frontend references exists.
	used := map[string]bool{}
	ref := regexp.MustCompile(`icon(?:\(|:\s*)\s*'([a-z0-9-]+)'|return '([a-z-]+)';|: '(terminal|app-window|package)'`)
	for _, src := range frontendFiles(t, ".js") {
		for _, m := range ref.FindAllStringSubmatch(src, -1) {
			for _, g := range m[1:] {
				if g != "" {
					used[g] = true
				}
			}
		}
	}
	for _, n := range []string{"alert-circle", "alert-triangle", "hourglass", "info", "check-circle"} {
		used[n] = true // notice icons produced by view.go
	}
	var missing []string
	for n := range used {
		if !ids["i-"+n] {
			missing = append(missing, n)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("icons referenced but missing from the sprite: %v", missing)
	}
}
