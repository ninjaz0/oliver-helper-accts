package main

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/web"
)

// block returns the body of the first `{ ... }` rule that follows marker (nested
// braces are followed, so a media query returns its inner rule including selector).
func block(t *testing.T, css, marker string) string {
	t.Helper()
	i := strings.Index(css, marker)
	if i < 0 {
		t.Fatalf("tokens.css lacks %q", marker)
	}
	open := i + strings.Index(css[i:], "{")
	depth := 0
	for j := open; j < len(css); j++ {
		switch css[j] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return css[open+1 : j]
			}
		}
	}
	t.Fatalf("unterminated block after %q", marker)
	return ""
}

type decl struct{ name, value string }

var commentRE = regexp.MustCompile(`(?s)/\*.*?\*/`)

func declarations(body string) []decl {
	body = commentRE.ReplaceAllString(body, "")
	var out []decl
	for _, part := range strings.Split(body, ";") {
		name, value, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		out = append(out, decl{strings.TrimSpace(name), strings.Join(strings.Fields(value), " ")})
	}
	return out
}

// macOS 14 WebKit lacks light-dark(), so the dark palette is written twice; the two
// copies must declare exactly the same properties in the same order (docs §2).
func TestDarkTokensParity(t *testing.T) {
	css := string(web.TokensCSS)
	explicit := declarations(block(t, css, `[data-theme="dark"] {`))
	media := block(t, css, "@media (prefers-color-scheme: dark) {")
	if !strings.Contains(media, `:root:not([data-theme="light"])`) {
		t.Fatalf("system dark block must apply to :root:not([data-theme=\"light\"]); got %q", strings.TrimSpace(media)[:60])
	}
	system := declarations(block(t, media, `:root:not([data-theme="light"])`))
	if len(explicit) < 30 {
		t.Fatalf("parsed only %d dark declarations", len(explicit))
	}
	if len(explicit) != len(system) {
		t.Fatalf("explicit dark block has %d declarations, system block %d", len(explicit), len(system))
	}
	for i := range explicit {
		if explicit[i] != system[i] {
			t.Errorf("declaration %d differs: %s: %s vs %s: %s", i, explicit[i].name, explicit[i].value, system[i].name, system[i].value)
		}
	}
	// Every themed light token has a dark counterpart.
	light := map[string]bool{}
	for _, d := range declarations(block(t, css, `:root, [data-theme="light"] {`)) {
		light[d.name] = true
	}
	dark := map[string]bool{}
	for _, d := range explicit {
		dark[d.name] = true
	}
	for n := range light {
		if !dark[n] {
			t.Errorf("%s has no dark value", n)
		}
	}
}

// Sections 1–7 of tokens.css are the design doc's token block, byte for byte.
func TestTokensMatchDesignDoc(t *testing.T) {
	doc := readDesignDoc(t)
	start := strings.Index(doc, "## 2. Token")
	fence := start + strings.Index(doc[start:], "```css\n") + len("```css\n")
	spec := doc[fence : fence+strings.Index(doc[fence:], "```")]
	got := strings.ReplaceAll(string(web.TokensCSS), "\r\n", "\n")
	if !strings.HasPrefix(got, spec) {
		t.Error("web/tokens.css does not start with the docs §2 token block verbatim")
	}
}

var (
	varUseRE = regexp.MustCompile(`var\(\s*(--[A-Za-z0-9_-]+)`)
	varDefRE = regexp.MustCompile(`(?m)(--[A-Za-z0-9_-]+)\s*:`)
)

func definedVars(srcs ...string) map[string]bool {
	out := map[string]bool{}
	for _, s := range srcs {
		for _, m := range varDefRE.FindAllStringSubmatch(commentRE.ReplaceAllString(s, ""), -1) {
			out[m[1]] = true
		}
	}
	return out
}

func undefinedVars(t *testing.T, defined map[string]bool, allowed []string, files map[string]string) {
	t.Helper()
	for _, a := range allowed {
		defined[a] = true
	}
	var missing []string
	for name, src := range files {
		for _, m := range varUseRE.FindAllStringSubmatch(commentRE.ReplaceAllString(src, ""), -1) {
			if !defined[m[1]] {
				missing = append(missing, name+": "+m[1])
			}
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("undefined custom properties:\n  %s", strings.Join(missing, "\n  "))
	}
}

// The desktop stylesheet only uses tokens that exist (plus a few per-element
// custom properties set from JS or CSS).
func TestAppCSSUsesDefinedTokens(t *testing.T) {
	css := frontendFiles(t, ".css")
	defined := definedVars(string(web.TokensCSS), css["app.css"])
	undefinedVars(t, defined, []string{"--p", "--i", "--slot-gap", "--wails-draggable"}, css)
}

// The web console keeps working on the new token file: every var() it uses is
// still defined (legacy aliases live in tokens.css section 8).
func TestWebCSSUsesDefinedTokens(t *testing.T) {
	root := filepath.Join("..", "..", "web")
	files := map[string]string{}
	var own []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if ext := filepath.Ext(p); ext == ".css" || ext == ".html" || ext == ".js" {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			files[p] = string(b)
			own = append(own, string(b))
		}
		return nil
	})
	if len(files) < 2 {
		t.Fatalf("found only %d web files", len(files))
	}
	undefinedVars(t, definedVars(own...), nil, files)
}
