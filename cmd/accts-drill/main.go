// Command accts-drill rehearses updates with trial builds of the real client:
// one-time keys, a folder of releases and a server on this computer. drill.sh
// puts it together. See docs/auto-update/drill.md.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "accts-drill:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("用法 accts-drill keys | pack | push | serve")
	}
	fl := flag.NewFlagSet(args[0], flag.ContinueOnError)
	dir := fl.String("dir", "", "folder of the drill")
	keys := fl.String("keys", "internal/update/release_keys_trial.txt", "where to put the public keys")
	version := fl.String("version", "", "")
	build := fl.Int("build", 0, "")
	mac := fl.String("mac", "", "trial application")
	win := fl.String("windows-amd64", "", "trial program")
	arm := fl.String("windows-arm64", "", "trial program")
	listen := fl.String("listen", "127.0.0.1:18787", "")
	if err := fl.Parse(args[1:]); err != nil {
		return err
	}
	if *dir == "" {
		return errors.New("需要 -dir")
	}
	switch args[0] {
	case "keys":
		return makeKeys(*dir, *keys)
	case "pack":
		return pack(*dir, *version, *build, *mac, map[string]string{"amd64": *win, "arm64": *arm})
	case "push":
		return os.WriteFile(filepath.Join(*dir, "push"), []byte(strconv.Itoa(*build)), 0o644)
	case "serve":
		log.Printf("serving %s on http://%s", *dir, *listen)
		return http.ListenAndServe(*listen, handler(*dir))
	}
	return errors.New("未知命令")
}

func makeKeys(dir, keys string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	text := ""
	for _, name := range []string{"main", "backup"} {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		text += update.ReleaseKey{Name: name, Public: pub}.String() + "\n"
		if name == "main" {
			if err := os.WriteFile(filepath.Join(dir, "seed"), []byte(hex.EncodeToString(priv.Seed())), 0o600); err != nil {
				return err
			}
		}
	}
	return os.WriteFile(keys, []byte(text), 0o644)
}

func pack(dir, version string, build int, mac string, windows map[string]string) error {
	text, err := os.ReadFile(filepath.Join(dir, "seed"))
	if err != nil {
		return err
	}
	seed, err := hex.DecodeString(string(text))
	if err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("演练密钥无效")
	}
	r := update.Release{Product: update.Product, Version: version, Build: build, PublishedAt: time.Now().UTC().Format(time.RFC3339), Notes: "更新演练"}
	if mac != "" {
		r.MacOS = &update.BundleRelease{}
		err := filepath.WalkDir(mac, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(mac, p)
			return add(dir, r.MacOS, p, filepath.ToSlash(rel))
		})
		if err != nil {
			return err
		}
	}
	for arch, exe := range windows {
		if exe == "" {
			continue
		}
		b := &update.BundleRelease{}
		if err := add(dir, b, exe, update.WindowsProgram); err != nil {
			return err
		}
		if r.Windows == nil {
			r.Windows = map[string]*update.BundleRelease{}
		}
		r.Windows[arch] = b
	}
	payload, err := json.Marshal(r)
	if err != nil {
		return err
	}
	signed, err := update.SignRelease(payload, ed25519.NewKeyFromSeed(seed))
	if err != nil {
		return err
	}
	return write(filepath.Join(dir, "signed", strconv.Itoa(build)+".json"), signed)
}

func add(dir string, b *update.BundleRelease, src, rel string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	mode := uint32(info.Mode().Perm())
	if rel == update.WindowsProgram {
		mode = 0o755
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(data); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	sum := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	name := sum(gz.Bytes())
	b.Files = append(b.Files, update.FileArtifact{Path: rel, SHA256: sum(data), Size: int64(len(data)), Mode: mode, GzURL: "/downloads/files/" + name + ".gz", GzSHA256: name, GzSize: int64(gz.Len())})
	return write(filepath.Join(dir, "files", name+".gz"), gz.Bytes())
}

func write(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o644)
}

// handler is all that a client needs that is not signed in. The build to push is
// in the file push.
func handler(dir string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/releases/policy", func(w http.ResponseWriter, _ *http.Request) {
		text, _ := os.ReadFile(filepath.Join(dir, "push"))
		build, _ := strconv.Atoi(strings.TrimSpace(string(text)))
		_ = json.NewEncoder(w).Encode(map[string]any{"build": build, "required": build > 0})
	})
	mux.HandleFunc("GET /api/releases/signed/{build}", func(w http.ResponseWriter, r *http.Request) {
		if _, err := strconv.Atoi(r.PathValue("build")); err != nil {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join(dir, "signed", r.PathValue("build")+".json"))
	})
	files := http.StripPrefix("/downloads/files/", http.FileServer(http.Dir(filepath.Join(dir, "files"))))
	mux.HandleFunc("GET /downloads/files/", func(w http.ResponseWriter, r *http.Request) {
		// The file slow holds each one up for so many seconds.
		text, _ := os.ReadFile(filepath.Join(dir, "slow"))
		if s, _ := strconv.Atoi(strings.TrimSpace(string(text))); s > 0 {
			time.Sleep(time.Duration(s) * time.Second)
		}
		files.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /signin", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!doctype html><title>更新演练</title><h2 style=\"font-family:sans-serif;padding:40px\">这是演练用的登录窗口</h2>"))
	})
	mux.Handle("GET /install/", http.StripPrefix("/install/", http.FileServer(http.Dir(filepath.Join(dir, "install")))))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s build=%s", r.Method, r.URL.Path, r.Header.Get("X-ACCTS-Build"))
		mux.ServeHTTP(w, r)
	})
}
