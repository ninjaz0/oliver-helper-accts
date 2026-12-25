package appinstall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// origin serves one file like OpenAI's address does.
type origin struct {
	*httptest.Server
	mu     sync.Mutex
	data   []byte
	tag    string
	breaks []int // after how many bytes the next answers break off, -1 to stay silent
	reply  func(http.ResponseWriter, *http.Request) bool
	ranges []string
}

func newOrigin(t *testing.T, size int) *origin {
	o := &origin{data: random(size), tag: `"one"`}
	o.Server = httptest.NewServer(http.HandlerFunc(o.serve))
	t.Cleanup(o.Close)
	return o
}

func random(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.Uint32())
	}
	return b
}

func (o *origin) serve(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	data, tag, reply, stop := o.data, o.tag, o.reply, len(o.data)
	o.ranges = append(o.ranges, r.Header.Get("Range"))
	if len(o.breaks) > 0 {
		stop, o.breaks = o.breaks[0], o.breaks[1:]
	}
	o.mu.Unlock()
	if reply != nil && reply(w, r) {
		return
	}
	at := 0
	w.Header().Set("ETag", tag)
	w.Header().Set("Content-Type", "application/x-apple-diskimage")
	if from, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes="); ok && r.Header.Get("If-Range") == tag {
		at, _ = strconv.Atoi(strings.TrimSuffix(from, "-"))
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", at, len(data)-1, len(data)))
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)-at))
	if at > 0 {
		w.WriteHeader(http.StatusPartialContent)
	}
	if stop < 0 {
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		return
	}
	if stop < len(data) {
		_, _ = w.Write(data[at:min(len(data), at+stop)])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	_, _ = w.Write(data[at:])
}

func (o *origin) change(data []byte, tag string) {
	o.mu.Lock()
	o.data, o.tag = data, tag
	o.mu.Unlock()
}

func (o *origin) download(dir string) *download {
	return &download{url: o.URL + "/ChatGPT.dmg", dir: dir, name: imageName, client: o.Client(), least: 1, most: 1 << 20, stall: 300 * time.Millisecond, pause: time.Millisecond}
}

func quiet(int64, int64) {}

func wantImage(t *testing.T, d *download, want []byte) {
	t.Helper()
	got, err := os.ReadFile(d.image())
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the file is not the one that was served (%d of %d bytes, %v)", len(got), len(want), err)
	}
}

func TestDownloadGoesOnWhereItStopped(t *testing.T) {
	o := newOrigin(t, 100_000)
	o.breaks = []int{30_000, 0, -1, 20_000}
	d := o.download(t.TempDir())
	var most int64
	if _, err := d.run(t.Context(), func(done, total int64) {
		if done < most || total != 100_000 {
			t.Errorf("went back from %d to %d of %d", most, done, total)
		}
		most = done
	}); err != nil {
		t.Fatal(err)
	}
	wantImage(t, d, o.data)
	if got := fmt.Sprint(o.ranges); got != "[ bytes=30000- bytes=30000- bytes=30000- bytes=50000-]" {
		t.Fatal(got)
	}
	// A complete file needs no network at all.
	o.Close()
	if _, err := d.run(t.Context(), quiet); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadGoesOnAfterARestart(t *testing.T) {
	o := newOrigin(t, 100_000)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	d := o.download(dir)
	o.breaks = []int{40_000, -1}
	_, err := d.run(ctx, func(done, _ int64) {
		if done == 40_000 {
			time.AfterFunc(20*time.Millisecond, cancel)
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	o.breaks, o.ranges = nil, nil
	d = o.download(dir)
	if n, at := d.have(); at != 40_000 || n.Size != 100_000 {
		t.Fatal(n, at)
	}
	if _, err := d.run(t.Context(), quiet); err != nil {
		t.Fatal(err)
	}
	wantImage(t, d, o.data)
	if o.ranges[0] != "bytes=40000-" {
		t.Fatal(o.ranges)
	}
}

// The address always has the newest version, so it changes on the way.
func TestDownloadNeverMixesVersions(t *testing.T) {
	for _, size := range []int{60_000, 100_000, 140_000} {
		o := newOrigin(t, 100_000)
		d := o.download(t.TempDir())
		o.breaks = []int{50_000}
		next, once := random(size), sync.Once{}
		if _, err := d.run(t.Context(), func(done, _ int64) {
			if done >= 50_000 {
				once.Do(func() { o.change(next, `"two"`) })
			}
		}); err != nil {
			t.Fatal(err)
		}
		wantImage(t, d, next)
	}
}

func TestDownloadWithoutTagStartsOver(t *testing.T) {
	for _, tag := range []string{"", `W/"weak"`} {
		o := newOrigin(t, 50_000)
		o.tag, o.breaks = tag, []int{20_000}
		d := o.download(t.TempDir())
		if _, err := d.run(t.Context(), quiet); err != nil {
			t.Fatal(err)
		}
		wantImage(t, d, o.data)
		if fmt.Sprint(o.ranges) != "[ ]" {
			t.Fatalf("%q", o.ranges)
		}
	}
}

func TestDownloadGivesUp(t *testing.T) {
	page := func(status int, kind, body string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", kind)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return true
		}
	}
	away := func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, "https://example.invalid/ChatGPT.dmg", http.StatusFound)
		return true
	}
	for name, c := range map[string]struct {
		reply func(http.ResponseWriter, *http.Request) bool
		want  error
		tries int
	}{
		"gone":          {page(404, "application/xml", ""), errRefused, 1},
		"not allowed":   {page(403, "application/xml", ""), errRefused, 1},
		"busy":          {page(503, "application/xml", ""), errOffline, downloadTries},
		"sign-in page":  {page(200, "text/html", strings.Repeat("x", 5000)), errOffline, downloadTries},
		"too small":     {page(200, "application/octet-stream", "x"), errRefused, 1},
		"leads away":    {away, errRefused, 1},
		"another range": {func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(206); return true }, errRefused, 1},
	} {
		t.Run(name, func(t *testing.T) {
			// What is already there survives.
			o := newOrigin(t, 50_000)
			o.breaks = []int{20_000}
			d := o.download(t.TempDir())
			d.client = &http.Client{CheckRedirect: sameHost}
			d.least = 100
			ctx, cancel := context.WithCancel(t.Context())
			_, _ = d.run(ctx, func(done, _ int64) {
				if done == 20_000 {
					cancel()
				}
			})
			o.reply, o.ranges = c.reply, nil
			if name == "another range" {
				_ = d.remove()
			}
			if _, err := d.run(t.Context(), quiet); !errors.Is(err, c.want) {
				t.Fatal(err)
			}
			if len(o.ranges) != c.tries {
				t.Fatalf("%d tries", len(o.ranges))
			}
			if _, at := d.have(); at != 20_000 && name != "another range" && name != "too small" {
				t.Fatalf("%d bytes left", at)
			}
		})
	}
}

// A server that starts over every time and breaks off at the same place must not
// be asked for ever.
func TestDownloadEndsWithoutProgress(t *testing.T) {
	o := newOrigin(t, 50_000)
	n := 0
	o.reply = func(http.ResponseWriter, *http.Request) bool {
		n++
		o.change(o.data, fmt.Sprintf(`"%d"`, n))
		return false
	}
	for range 50 {
		o.breaks = append(o.breaks, 20_000)
	}
	if _, err := o.download(t.TempDir()).run(t.Context(), quiet); !errors.Is(err, errOffline) {
		t.Fatal(err)
	}
	if n > 2*downloadTries {
		t.Fatalf("%d tries", n)
	}
}

func TestDownloadChecksTheSpace(t *testing.T) {
	o := newOrigin(t, 50_000)
	d := o.download(t.TempDir())
	d.room = func(remaining int64) error {
		if remaining != 50_000 {
			t.Errorf("asked for %d", remaining)
		}
		return errSpace{7}
	}
	if _, err := d.run(t.Context(), quiet); err != (errSpace{7}) {
		t.Fatal(err)
	}
	if exists(d.image()) {
		t.Fatal("began to write")
	}
}

// Ends the program at every write and goes on with another one.
func TestDownloadSurvivesNotes(t *testing.T) {
	o := newOrigin(t, 50_000)
	dir := t.TempDir()
	d := o.download(dir)
	for name, spoil := range map[string]func(){
		"no notes":         func() { _ = os.Remove(d.notes()) },
		"half the notes":   func() { _ = os.WriteFile(d.notes(), []byte(`{"url":`), 0600) },
		"no file":          func() { _ = os.Remove(d.image()) },
		"longer than said": func() { _ = os.WriteFile(d.image(), make([]byte, 60_000), 0600) },
		"another address": func() {
			_ = os.WriteFile(d.notes(), []byte(`{"url":"https://example.invalid","etag":"\"one\"","size":50000}`), 0600)
		},
	} {
		if _, err := d.run(t.Context(), quiet); err != nil {
			t.Fatal(name, err)
		}
		if err := os.Truncate(d.image(), 30_000); err != nil {
			t.Fatal(err)
		}
		spoil()
		if _, at := d.have(); at != 0 {
			t.Errorf("%s: trusts %d bytes", name, at)
		}
		if _, err := d.run(t.Context(), quiet); err != nil {
			t.Fatal(name, err)
		}
		wantImage(t, d, o.data)
	}
}

func TestSameHost(t *testing.T) {
	first, _ := http.NewRequest("GET", macImage, nil)
	for address, ok := range map[string]bool{
		"https://persistent.oaistatic.com/other.dmg":  true,
		"http://persistent.oaistatic.com/ChatGPT.dmg": false,
		"https://persistent.oaistatic.com.example/x":  false,
		"https://persistent.oaistatic.com:8443/x":     false,
	} {
		next, _ := http.NewRequest("GET", address, nil)
		if err := sameHost(next, []*http.Request{first}); (err == nil) != ok {
			t.Error(address, err)
		}
	}
}

// The system answers for every address, with or without a proxy.
func TestSystemProxy(t *testing.T) {
	kind, host, port := systemProxy(macImage)
	t.Logf("%q %q %q", kind, host, port)
	if (kind == "") != (host == "") {
		t.Fatal("half an answer")
	}
}

// brokenOff lets only so many bytes through and says so. Then nothing comes until
// somebody gives up, however fast the network is.
type brokenOff struct {
	http.RoundTripper
	after   int64
	once    sync.Once
	reached chan struct{}
}

func breakOff(d *download, after int64) *brokenOff {
	client := *d.client
	b := &brokenOff{RoundTripper: client.Transport, after: after, reached: make(chan struct{})}
	if b.RoundTripper == nil {
		b.RoundTripper = http.DefaultTransport
	}
	client.Transport = b
	d.client = &client
	return b
}

func (b *brokenOff) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := b.RoundTripper.RoundTrip(req)
	if err == nil {
		res.Body = &brokenBody{res.Body, b, req.Context()}
	}
	return res, err
}

type brokenBody struct {
	io.ReadCloser
	b   *brokenOff
	ctx context.Context
}

func (r *brokenBody) Read(p []byte) (int, error) {
	if r.b.after == 0 {
		r.b.once.Do(func() { close(r.b.reached) })
		<-r.ctx.Done()
		return 0, r.ctx.Err()
	}
	n, err := r.ReadCloser.Read(p[:min(int64(len(p)), r.b.after)])
	r.b.after -= int64(n)
	return n, err
}

// closeOnTheWay ends a program while it downloads, like somebody who shuts the
// computer down.
func closeOnTheWay(t *testing.T, j *Job, after int64) {
	t.Helper()
	b := breakOff(j.image, after)
	if err := j.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-b.reached:
	case <-time.After(5 * time.Minute):
		t.Fatalf("not there after 5 minutes: %+v", j.State())
	}
	j.Close()
	if _, at := j.image.have(); at != after {
		t.Fatalf("%d bytes are there to go on with, not %d", at, after)
	}
}
