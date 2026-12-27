// Package openaistatus reads only the public status feed. No account data or
// application HTTP clients enter this package.
package openaistatus

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"time"
)

const (
	base      = "https://status.openai.com/api/v2/"
	pageID    = "01JMDK9XYNY6RXSED6SDWW50WY"
	freshness = 3 * time.Minute
	maxAge    = 2 * time.Hour
	timeout   = 5 * time.Second
	maxRetry  = 24 * time.Hour
)

var (
	invalid     = errors.New("OpenAI 状态页格式有变")
	stale       = errors.New("OpenAI 状态页数据已过期")
	unavailable = errors.New("暂时读不到 OpenAI 状态页")
	ambiguous   = errors.New("无法确认 OpenAI 故障影响范围")
)

type Result struct {
	Checked    time.Time
	Until      time.Time
	Incidents  []Incident
	Resolved   []string
	RetryAfter time.Time
	RetryDelay time.Duration
}

func Client() *http.Client {
	return &http.Client{
		Transport:     &http.Transport{IdleConnTimeout: 90 * time.Second, MaxResponseHeaderBytes: 64 << 10},
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (r *Result) retryAfter(value string) {
	if n, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		r.RetryDelay = time.Duration(min(n, uint64(maxRetry/time.Second))) * time.Second
		return
	}
	r.RetryAfter, _ = http.ParseTime(value)
	if limit := r.Checked.Add(maxRetry); r.RetryAfter.After(limit) {
		r.RetryAfter = limit
	}
}

func (r *Result) read(ctx context.Context, client *http.Client, name string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+name+".json", nil)
	if err != nil {
		return unavailable
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	res, err := client.Do(req)
	if err != nil {
		return unavailable
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		if res.StatusCode == http.StatusTooManyRequests {
			r.retryAfter(res.Header.Get("Retry-After"))
		}
		return unavailable
	}
	typ, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || typ != "application/json" {
		return invalid
	}
	date, err := http.ParseTime(res.Header.Get("Date"))
	if err != nil || date.After(r.Checked.Add(30*time.Second)) {
		return invalid
	}
	age := 0
	if v := res.Header.Get("Age"); v != "" {
		age, err = strconv.Atoi(v)
		if err != nil || age < 0 {
			return invalid
		}
	}
	if age >= int(freshness.Seconds()) {
		return stale
	}
	// A cache can rewrite Date, or omit Age. Take the earlier deadline.
	for _, until := range []time.Time{date.Add(freshness), r.Checked.Add(freshness - time.Duration(age)*time.Second)} {
		if until.Before(r.Until) {
			r.Until = until
		}
	}
	if !r.Until.After(r.Checked) {
		return stale
	}
	const limit = 2 << 20
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return unavailable
	}
	if len(raw) > limit || json.Unmarshal(raw, dst) != nil {
		return invalid
	}
	return nil
}

// Fetch bounds the entire cycle, including the optional second request.
func Fetch(parent context.Context, client *http.Client, now time.Time) (Result, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	r := Result{Checked: now, Until: now.Add(freshness)}
	var summary struct {
		Page       struct{ ID string }
		Status     struct{ Indicator string }
		Components []component
	}
	if err := r.read(ctx, client, "summary", &summary); err != nil {
		return r, err
	}
	if summary.Page.ID != pageID {
		return r, invalid
	}
	affected, err := targets(summary.Components)
	if err != nil {
		return r, err
	}
	switch summary.Status.Indicator {
	case "none", "maintenance":
		if len(affected) > 0 {
			return r, ambiguous
		}
	case "minor", "major", "critical":
	default:
		return r, invalid
	}
	if len(affected) == 0 {
		return r, nil
	}
	var list struct {
		Page      struct{ ID string }
		Incidents []event
	}
	if err := r.read(ctx, client, "incidents", &list); err != nil {
		return r, err
	}
	if list.Page.ID != pageID || list.Incidents == nil {
		return r, invalid
	}
	if err := r.match(affected, list.Incidents); err != nil {
		r.Incidents = nil
		return r, err
	}
	return r, nil
}
