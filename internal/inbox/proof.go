package inbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Some websites give the codes of an account's mailbox to whoever proves to have
// the key of its two-step codes. See Websites for which these are.
//
//	POST https://…/api/mailbox/match {"items":[{"email":"…","secret_hash":"…"}]} → {"matches":[true]}
//	POST https://…/api/mailbox/code  {"email":"…","secret_hash":"…"} → {"status":"pending"}, or
//	  {"status":"available","code":"123456","received_at":"…"}: the latest one of the last 15 minutes
//
// Neither the password nor the key is ever sent, only the address and the proof.

// ProofPause is how long a mailbox is left alone after an answer, like on the
// website's own page. It is a variable for tests.
var ProofPause = 10 * time.Second

const (
	proofLimit   = 15 * time.Second // for one answer, like on the page
	proofAnswer  = 64 << 10
	proofBusy    = time.Minute // if the website asks for a pause, but does not say how long
	proofBusyMax = 24 * time.Hour
	proofIdle    = 10 * time.Minute
)

var (
	// ErrClosed: the website will not give this mailbox's codes, so asking again
	// is of no use.
	ErrClosed = errors.New("取码网站没有这个账号的取件记录")

	errProofFormat = errors.New("取码网站的格式和预期不同")
)

// Later is an error that may pass by itself.
type Later struct{ until time.Time }

func (Later) Error() string { return "取码网站暂时没有回答" }

// In is how long until asking again makes sense.
func (l Later) In() time.Duration { return max(0, time.Until(l.until)) }

// proofEmail is the address as the website knows it, and as the proof has it.
func proofEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// ProofOf is what the website wants instead of the key itself, or empty if the
// key is none.
func ProofOf(email, seed string) string {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.TrimRight(seed, "="))
	defer clear(key)
	if err != nil || len(key) == 0 {
		return ""
	}
	h := sha256.New()
	io.WriteString(h, "reflash-mailbox-v1\x00"+proofEmail(email)+"\x00")
	h.Write(key)
	return hex.EncodeToString(h.Sum(nil))
}

// proofQuestion is one request to the website. Everybody who waits for it gets
// the same answer.
type proofQuestion struct {
	done chan struct{} // closed with the answer
	mail Mail
	err  error
	next time.Time // until then the answer has to do
}

func (q *proofQuestion) answered() bool {
	select {
	case <-q.done:
		return true
	default:
		return false
	}
}

// proofBox is a mailbox that somebody waits for.
type proofBox struct {
	used time.Time
	last *proofQuestion
}

var (
	proofMu    sync.Mutex
	proofBoxes = map[[sha256.Size]byte]*proofBox{}
	proofRest  = map[string]time.Time{} // when a website may be asked again. It may count by our address, so this is for all mailboxes.
)

func proofBoxLocked(box Box, now time.Time) *proofBox {
	for k, b := range proofBoxes {
		if (b.last == nil || b.last.answered()) && now.Sub(b.used) > proofIdle {
			delete(proofBoxes, k)
		}
	}
	k := sha256.Sum256([]byte(box.URL + "\x00" + proofEmail(box.Email) + "\x00" + box.Proof))
	b := proofBoxes[k]
	if b == nil {
		b = &proofBox{}
		proofBoxes[k] = b
	}
	b.used = now
	return b
}

// readProof returns the latest code. The question goes on if the caller cannot
// wait for the answer, which is there for the next one then. A fresh answer is to
// a question from now on, only a pause that the website wants still counts.
func readProof(ctx context.Context, hc *http.Client, box Box, fresh bool) (Mail, error) {
	proofMu.Lock()
	now := time.Now()
	b := proofBoxLocked(box, now)
	if fresh || b.last == nil || b.last.answered() && !now.Before(b.last.next) {
		if rest := proofRest[box.URL]; now.Before(rest) {
			proofMu.Unlock()
			return Mail{}, Later{rest}
		}
		b.last = &proofQuestion{done: make(chan struct{})}
		go b.last.ask(hc, box, ProofPause)
	}
	q := b.last
	proofMu.Unlock()
	select {
	case <-q.done:
		return q.mail, q.err
	default:
	}
	select {
	case <-q.done:
		return q.mail, q.err
	case <-ctx.Done():
		return Mail{}, Later{}
	}
}

func (q *proofQuestion) ask(hc *http.Client, box Box, pause time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), proofLimit)
	defer cancel()
	q.mail, q.err = latestProof(ctx, hc, box)
	q.next = time.Now().Add(pause)
	var later Later
	if errors.As(q.err, &later) && later.until.Before(q.next) {
		q.err = Later{q.next}
	}
	close(q.done)
}

type proofItem struct {
	Email string `json:"email"`
	Proof string `json:"secret_hash"`
}

func latestProof(ctx context.Context, hc *http.Client, box Box) (Mail, error) {
	var out struct {
		Status, Code string
		ReceivedAt   string `json:"received_at"`
	}
	if err := callProof(ctx, hc, box.URL, "code", proofItem{proofEmail(box.Email), box.Proof}, &out); err != nil {
		return Mail{}, err
	}
	if out.Status == "pending" {
		return Mail{}, nil
	}
	m := Mail{Address: box.Email, Digits: out.Code}
	// Without its time, an old code could pass for the one just asked for.
	at := quickTime(out.ReceivedAt, time.Now())
	if out.Status != "available" || m.Code() == "" || at.IsZero() {
		return Mail{}, errProofFormat
	}
	m.SentAt = at.UTC().Format(time.RFC3339Nano)
	return m, nil
}

// Registered reports whether the website knows the mailbox.
func Registered(ctx context.Context, hc *http.Client, box Box) (bool, error) {
	proofMu.Lock()
	rest := proofRest[box.URL]
	proofMu.Unlock()
	if time.Now().Before(rest) {
		return false, Later{rest}
	}
	var out struct{ Matches []bool }
	if err := callProof(ctx, hc, box.URL, "match", map[string]any{"items": []proofItem{{proofEmail(box.Email), box.Proof}}}, &out); err != nil {
		return false, err
	}
	if len(out.Matches) != 1 {
		return false, errProofFormat
	}
	return out.Matches[0], nil
}

// callProof never returns an error that quotes the website or what was sent.
func callProof(ctx context.Context, hc *http.Client, site, what string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return errProofFormat
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, site+"/api/mailbox/"+what, bytes.NewReader(raw))
	if err != nil {
		return errProofFormat
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	c := *hc
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := c.Do(req)
	if err != nil {
		return Later{}
	}
	defer res.Body.Close()
	raw, err = io.ReadAll(io.LimitReader(res.Body, proofAnswer+1))
	if res.StatusCode == http.StatusOK {
		switch {
		case err != nil:
			return Later{}
		case len(raw) > proofAnswer || json.Unmarshal(raw, out) != nil:
			return errProofFormat
		}
		return nil
	}
	var no struct{ Retryable *bool }
	json.Unmarshal(raw, &no)
	pause := retryAfter(res.Header.Get("Retry-After"), time.Now())
	switch {
	case res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusServiceUnavailable && pause > 0:
		if pause <= 0 {
			pause = proofBusy
		}
		until := time.Now().Add(pause)
		proofMu.Lock()
		if until.After(proofRest[site]) {
			proofRest[site] = until
		}
		proofMu.Unlock()
		return Later{until}
	case no.Retryable != nil && *no.Retryable, no.Retryable == nil && (res.StatusCode >= 500 || res.StatusCode == http.StatusForbidden):
		return Later{} // such a 403 may come from what protects the website
	case res.StatusCode < 400: // a redirect: this is not the website, or not anymore
		return errProofFormat
	}
	return ErrClosed
}

// retryAfter reads both ways to write that header, and is zero for others.
func retryAfter(s string, now time.Time) time.Duration {
	if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Duration(min(max(secs, 0), int64(proofBusyMax/time.Second))) * time.Second
	}
	if at, err := http.ParseTime(s); err == nil {
		return min(max(at.Sub(now), 0), proofBusyMax)
	}
	return 0
}
