package appinstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The addresses come from OpenAI's own documentation, see docs/install-apps. They
// are fixed here on purpose: no server of ours may point somewhere else.
const (
	macImage     = "https://persistent.oaistatic.com/codex-app-prod/ChatGPT.dmg"
	downloadPage = "https://chatgpt.com/download/"
	// Microsoft's installer for ChatGPT, and its page in the Store.
	windowsInstaller = "https://get.microsoft.com/installer/download/9PLM9XGG6VKS?cid=website_cta_psi"
	windowsStore     = "https://apps.microsoft.com/detail/9plm9xgg6vks"
)

// Why an installation ended. Everything else is something on this computer.
var (
	errOffline = errors.New("the download broke off")
	errRefused = errors.New("the address does not deliver the file")
	errBroken  = errors.New("this is not what OpenAI has published")
	errPolicy  = errors.New("this Mac only opens applications from the App Store")
	errTaken   = errors.New("something else has the name")
)

// errSpace says how many bytes are missing.
type errSpace struct{ missing int64 }

func (e errSpace) Error() string { return fmt.Sprintf("the disk lacks %d bytes", e.missing) }

const (
	imageName = "ChatGPT.dmg"
	// The image had 604 MB in December 2026. What is far from that is something
	// else, such as the sign-in page of a hotel.
	leastImage = 100 << 20
	mostImage  = 4 << 30

	downloadStall = 45 * time.Second
	downloadTries = 5
)

// notes says which file a part belongs to.
type notes struct {
	URL  string `json:"url"`
	ETag string `json:"etag"`
	Size int64  `json:"size"`
}

// download gets one large file and goes on where it stopped, also after the
// program was closed. The address always has the newest version, so a part is only
// continued if the server confirms that it is of the same one.
type download struct {
	url         string
	dir         string
	name        string
	resolve     func(context.Context) error // finds out url, if it has the version in it
	client      *http.Client
	least, most int64
	stall       time.Duration
	pause       time.Duration // before the second try, doubled each time
	room        func(remaining int64) error
}

func (d *download) image() string { return filepath.Join(d.dir, d.name) }

func (d *download) notes() string { return d.image() + ".json" }

// have returns what is there of the file. Without usable notes that is nothing.
func (d *download) have() (n notes, at int64) {
	raw, err := os.ReadFile(d.notes())
	if err != nil || json.Unmarshal(raw, &n) != nil || d.url != "" && n.URL != d.url || n.ETag == "" || n.Size <= 0 {
		return notes{}, 0
	}
	st, err := os.Stat(d.image())
	if err != nil || !st.Mode().IsRegular() || st.Size() > n.Size {
		return notes{}, 0
	}
	return n, st.Size()
}

func (d *download) remove() error {
	return errors.Join(removeFile(d.image()), removeFile(d.notes()))
}

func removeFile(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// run returns the complete file. It tries again as long as it gets further than
// before.
func (d *download) run(ctx context.Context, on func(done, total int64)) (string, error) {
	if err := os.MkdirAll(d.dir, 0700); err != nil {
		return "", err
	}
	var best int64
	var last error
	known := d.resolve == nil
	for try := 0; try < downloadTries; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(d.pause << (try - 1)):
			}
		}
		if !known {
			if last = d.resolve(ctx); ctx.Err() != nil {
				return "", ctx.Err()
			} else if errors.Is(last, errOffline) {
				continue
			} else if last != nil {
				return "", last
			}
			known = true
		}
		n, at := d.have()
		if n.Size > 0 && at == n.Size {
			on(at, n.Size)
			return d.image(), nil
		}
		reached, err := d.part(ctx, n, at, on)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err == nil {
			return d.image(), nil
		}
		if !errors.Is(err, errOffline) {
			return "", err
		}
		last = err
		if reached > best {
			best, try = reached, 0
		}
	}
	return "", last
}

// part makes one request. It returns how far the file goes now.
func (d *download) part(ctx context.Context, n notes, at int64, on func(done, total int64)) (reached int64, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stall := time.AfterFunc(d.stall, cancel)
	defer stall.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.url, nil)
	if err != nil {
		return 0, err
	}
	if at > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(at, 10)+"-")
		req.Header.Set("If-Range", n.ETag)
	}
	res, err := d.client.Do(req)
	if err != nil {
		if errors.Is(err, errRefused) {
			return 0, err
		}
		return 0, fmt.Errorf("%w: %w", errOffline, err)
	}
	defer res.Body.Close()
	if err := d.check(res, n, &at); err != nil {
		return 0, err
	}
	if at == 0 {
		n = notes{URL: d.url, ETag: strongTag(res.Header.Get("ETag")), Size: res.ContentLength}
	}
	if d.room != nil {
		if err := d.room(n.Size - at); err != nil {
			return 0, err
		}
	}
	f, err := os.OpenFile(d.image(), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, d.full(f.Close(), n.Size-at)) }()
	// Shorten the file before the notes change, or bytes of the old version could
	// pass for some of the new one.
	if err := f.Truncate(at); err != nil {
		return 0, err
	}
	if at == 0 {
		raw, _ := json.Marshal(n)
		if err := os.WriteFile(d.notes(), raw, 0600); err != nil {
			return 0, d.full(err, n.Size)
		}
	}
	if _, err := f.Seek(at, io.SeekStart); err != nil {
		return 0, err
	}
	on(at, n.Size)
	buf := make([]byte, 256<<10)
	for at < n.Size {
		k, err := res.Body.Read(buf[:min(int64(len(buf)), n.Size-at)])
		if k > 0 {
			stall.Reset(d.stall)
			if _, err := f.Write(buf[:k]); err != nil {
				return at, d.full(err, n.Size-at)
			}
			at += int64(k)
			on(at, n.Size)
		}
		if err != nil && at < n.Size {
			return at, fmt.Errorf("%w: %w", errOffline, err)
		}
	}
	return at, nil
}

// check decides whether an answer is the file, and where it goes on. It runs
// before anything on the disk changes.
func (d *download) check(res *http.Response, n notes, at *int64) error {
	if kind := res.Header.Get("Content-Type"); strings.HasPrefix(kind, "text/") {
		return fmt.Errorf("%w: a page came instead of the file", errOffline)
	}
	switch code := res.StatusCode; {
	case code == http.StatusPartialContent && *at > 0:
		if want := fmt.Sprintf("bytes %d-%d/%d", *at, n.Size-1, n.Size); res.Header.Get("Content-Range") != want {
			return errors.Join(fmt.Errorf("%w: another part came", errOffline), d.remove())
		}
		return nil
	case code == http.StatusOK:
		*at = 0
		if res.ContentLength < d.least || res.ContentLength > d.most {
			return fmt.Errorf("%w: %d bytes", errRefused, res.ContentLength)
		}
		return nil
	case code == http.StatusRequestedRangeNotSatisfiable:
		return errors.Join(fmt.Errorf("%w: the part does not fit", errOffline), d.remove())
	case code == http.StatusTooManyRequests || code >= 500 || code == http.StatusProxyAuthRequired:
		return fmt.Errorf("%w: status %d", errOffline, code)
	default:
		return fmt.Errorf("%w: status %d", errRefused, code)
	}
}

// strongTag drops a tag that does not promise the same bytes.
func strongTag(tag string) string {
	if strings.HasPrefix(tag, "W/") {
		return ""
	}
	return tag
}

// full turns the error of a full disk into one that says how much is missing.
func (d *download) full(err error, missing int64) error {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		return errSpace{missing}
	}
	return err
}

// downloadClient only follows OpenAI's address to the same host. Certificates are
// checked as usual.
func downloadClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 proxyFor,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   20 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			ForceAttemptHTTP2:     true,
			DisableCompression:    true,
		},
		CheckRedirect: sameHost,
	}
}

func sameHost(req *http.Request, via []*http.Request) error {
	if len(via) > 3 || req.URL.Scheme != "https" || req.URL.Host != via[0].URL.Host {
		return fmt.Errorf("%w: it leads elsewhere", errRefused)
	}
	return nil
}

// proxyFor follows the environment and then the system, which also knows proxy
// scripts.
func proxyFor(req *http.Request) (*url.URL, error) {
	if p, err := http.ProxyFromEnvironment(req); err != nil || p != nil {
		return p, err
	}
	kind, host, port := systemProxy(req.URL.String())
	if host == "" {
		return nil, nil
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	}
	return &url.URL{Scheme: kind, Host: host}, nil
}
