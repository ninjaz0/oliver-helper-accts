package main

import (
	"crypto/tls"
	"net"
	"net/http"
	"strings"
	"testing"
)

func TestHeaderLimit(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := newWebServer("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }), tls.Certificate{})
	go s.Serve(ln)
	defer s.Close()
	for size, want := range map[int]int{0: 204, 16 << 10: 204, 64 << 10: http.StatusRequestHeaderFieldsTooLarge} {
		r, _ := http.NewRequest("GET", "http://"+ln.Addr().String(), nil)
		// About what a browser or a client sends, and then more.
		r.Header.Set("Cookie", "accts_session="+strings.Repeat("a", 64))
		r.Header.Set("Authorization", "Bearer "+strings.Repeat("b", 64))
		r.Header.Set("X-Fill", strings.Repeat("c", size))
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(size, err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Error(size, res.StatusCode, want)
		}
	}
}
