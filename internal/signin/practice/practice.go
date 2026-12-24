// Package practice imitates OpenAI's sign-in, so that the window and the filling
// can be tried without an account. Only tests and practice builds use it.
package practice

import (
	"crypto/hmac"
	"crypto/sha1"
	_ "embed"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

//go:embed site.html
var html []byte

//go:embed check.html
var checkPage string

// CheckPage is a website with mail behind a check for people. With a key, that is
// one of Cloudflare's own for tests. Without one it is a button that looks like
// nothing, and self says that it passes without a click.
func CheckPage(key string, self bool) string {
	return strings.NewReplacer("__KEY__", key, "__SELF__", fmt.Sprint(self)).Replace(checkPage)
}

// ClickKey is Cloudflare's key for tests that always wants a click.
const ClickKey = "3x00000000000000000000FF"

// The practice account. Every other address at example.test has one as well,
// with the same password.
const (
	Email    = "practice@example.test"
	Password = "practice-Password-1"
	Seed     = "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"
)

// Site listens on this computer only. Its scene is a comma separated list of
// deviations from the usual course, see site.html.
type Site struct {
	URL string

	scene  string
	server *http.Server

	mu       sync.Mutex
	redirect string
	state    string
	tries    map[string]int
	codes    map[string]bool
	email    string            // who is signing in
	refresh  map[string]string // the address behind each refresh token
	access   map[string]string // and behind each access token
	mail     string
	given    string
	n        int

	opened, returning bool
}

func Start(scene, address string) (*Site, error) {
	l, err := net.Listen("tcp", address)
	if err != nil {
		return nil, err
	}
	s := &Site{URL: "http://" + l.Addr().String(), scene: scene, tries: map[string]int{}, codes: map[string]bool{}, refresh: map[string]string{}, access: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.redirect, s.state = r.URL.Query().Get("redirect_uri"), r.URL.Query().Get("state")
		// A window that opens the page again still has its own cookie.
		if _, err := r.Cookie("practice"); err == nil && !s.opened {
			s.returning = true
		}
		s.opened = true
		s.mu.Unlock()
		http.SetCookie(w, &http.Cookie{Name: "practice", Value: "1", Path: "/", MaxAge: 86400})
		http.Redirect(w, r, "/log-in", http.StatusFound)
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(strings.ReplaceAll(string(html), "__SCENE__", s.scene)))
	})
	mux.HandleFunc("POST /mock/step", s.step)
	mux.HandleFunc("POST /oauth/token", s.token)
	mux.HandleFunc("POST /oauth/revoke", func(_ http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if email, ok := s.refresh[r.FormValue("token")]; ok {
			ended := func(_, of string) bool { return of == email }
			maps.DeleteFunc(s.refresh, ended)
			maps.DeleteFunc(s.access, ended)
		}
	})
	mux.HandleFunc("GET /backend-api/wham/usage", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":12,"limit_window_seconds":18000,"reset_at":%d},"secondary_window":{"used_percent":34,"limit_window_seconds":604800,"reset_at":%d}}}`,
			time.Now().Add(3*time.Hour).Unix(), time.Now().Add(90*time.Hour).Unix())
	})
	s.server = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go s.server.Serve(l)
	return s, nil
}

func (s *Site) Close() { _ = s.server.Close() }

// Mail returns the code of a mail that nobody has read yet.
func (s *Site) Mail() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mail == s.given {
		return ""
	}
	s.given = s.mail
	return s.mail
}

// Returning reports whether a browser came back with the cookie of an earlier
// sign-in.
func (s *Site) Returning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.returning
}

// Tries counts how often a value of this kind was sent.
func (s *Site) Tries(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tries[kind]
}

// Code is what an authenticator app shows for the account, and for how long.
func Code(at time.Time) (string, time.Duration) {
	key, _ := base32.StdEncoding.DecodeString(Seed)
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(at.Unix()/30))
	mac := hmac.New(sha1.New, key)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	n := binary.BigEndian.Uint32(sum[sum[len(sum)-1]&15:]) & 0x7fffffff
	return fmt.Sprintf("%06d", n%1000000), time.Unix((at.Unix()/30+1)*30, 0).Sub(at)
}

func (s *Site) step(w http.ResponseWriter, r *http.Request) {
	var in struct{ Kind, Value string }
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tries[in.Kind]++
	ok, expired := false, false
	switch in.Kind {
	case "email":
		if ok = strings.HasSuffix(in.Value, "@example.test"); ok {
			s.email = in.Value
		}
	case "password":
		ok = in.Value == Password && !strings.Contains(s.scene, "refuse-password")
	case "code":
		now, _ := Code(time.Now())
		before, _ := Code(time.Now().Add(-30 * time.Second))
		ok = (in.Value == now || in.Value == before) && !s.codes[in.Value] && !strings.Contains(s.scene, "refuse-code")
		if strings.Contains(s.scene, "code-once-wrong") && s.tries["code"] == 1 {
			ok = false
		}
		s.codes[in.Value] = true
	case "consent":
		ok = true
	case "mail-send":
		ok = true
		s.mail = fmt.Sprintf("%06d", 100000+s.tries["mail-send"]*37)
	case "mail":
		ok = s.mail != "" && in.Value == s.mail
		if strings.Contains(s.scene, "mail-expire") && s.tries["mail"] == 1 {
			ok, expired = false, true
		}
	}
	reply := map[string]any{"ok": ok, "expired": expired}
	if ok && in.Kind == "consent" {
		reply["to"] = s.redirect + "?" + url.Values{"code": {"practice-code"}, "state": {s.state}}.Encode()
	}
	_ = json.NewEncoder(w).Encode(reply)
}

func (s *Site) token(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := r.FormValue("refresh_token")
	email, ok := s.refresh[old]
	if r.FormValue("code") == "practice-code" {
		email, ok = s.email, s.email != ""
	}
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":"invalid_grant"}`)
		return
	}
	delete(s.refresh, old)
	name, _, _ := strings.Cut(email, "@")
	s.n++
	part := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	jwt := part(map[string]string{"alg": "none"}) + "." + part(map[string]any{"exp": time.Now().Add(240 * time.Hour).Unix(), "email": email, "n": s.n,
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-" + name, "chatgpt_user_id": "user-" + name, "chatgpt_plan_type": "plus"}}) + ".practice"
	refresh := fmt.Sprintf("practice-refresh-%d", s.n)
	s.refresh[refresh], s.access[jwt] = email, email
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": jwt, "id_token": jwt, "refresh_token": refresh, "expires_in": 864000})
}

// Open lists the addresses with a login that still works.
func (s *Site) Open() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Values(s.refresh))
}
