package inbox

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/mailsite"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"github.com/ninjaz0/oliver-helper-accts/internal/testutil/browser"
)

// The list is only looked at here, nothing connects to what is in it.
func TestWebsitesAreComplete(t *testing.T) {
	ids, names := map[string]bool{Link: true, Site: true, Person: true, Proof: true, Visit: true}, map[string]bool{}
	for _, w := range Websites {
		if !regexp.MustCompile(`^[a-z0-9-]{1,32}$`).MatchString(w.ID) || ids[w.ID] || w.Name == "" || names[w.Name] {
			t.Errorf("%q: no ID or name of its own", w.ID)
		}
		ids[w.ID], names[w.Name] = true, true
		switch w.Method {
		case Proof:
			if u, err := url.Parse(w.URL); err != nil || u.Scheme != "https" || u.Host == "" || w.URL != "https://"+u.Host || w.Rules != (mailsite.Site{}) {
				t.Errorf("%s: %q should be https:// and the host", w.ID, w.URL)
			}
		case Visit:
			raw, _ := json.Marshal(w.Rules)
			if s, err := mailsite.ParseSite(raw); err != nil || s != w.Rules || w.URL != "" {
				t.Errorf("%s: %v", w.ID, err)
			}
			if w.Rules.Time == "" {
				t.Errorf("%s: without a time, an old code could pass for a new one", w.ID)
			}
		default:
			t.Errorf("%s: no method %q", w.ID, w.Method)
		}
	}
	for id, want := range map[string]string{Link: Link, Site: Site, Person: Person, Proof: "", Visit: "", "": "", "pigeon": ""} {
		if got, ok := ChannelOf(id); got != want || ok != (want != "") {
			t.Errorf("%q: %q", id, got)
		}
	}
}

// The page has the parts of the website that the rules name, in the same order.
const tudouPage = `<!doctype html><textarea id="inImport"></textarea><button id="btnImportAndFetch" disabled>导入并获取</button>
<span class="otp-code" id="emailOtpCode">------</span><button id="btnRefreshActive">刷新邮件</button><div id="viewerContent"></div><script>
const at = id => document.getElementById(id);
at('inImport').oninput = () => at('btnImportAndFetch').disabled = at('inImport').value !== 'a@example.test----test-pass----test-key';
at('btnImportAndFetch').onclick = () => {
  const d = new Date(), two = n => String(n).padStart(2, '0');
  const time = d.getFullYear() + '-' + two(d.getMonth() + 1) + '-' + two(d.getDate()) + ' ' + two(d.getHours()) + ':' + two(d.getMinutes()) + ':' + two(d.getSeconds()) + '（0秒前）';
  at('emailOtpCode').textContent = '482 913';
  at('viewerContent').innerHTML = '<div><div><div class="mail-meta-grid">' + [['邮件主题', 'ChatGPT'], ['发件人', 'x'], ['收件时间', time]].map(([k, v]) =>
    '<div class="meta-item"><span class="meta-k">' + k + '</span><span class="meta-v">' + v + '</span></div>').join('') +
    '</div><div class="mail-body-box">BODY</div></div><div class="msg-list"><button class="msg-item-btn active"><span>[最新] ChatGPT · 码 482913</span></button><button class="msg-item-btn"><span>ChatGPT · 码 111111</span></button></div></div>';
};</script>`

func TestTudouInARealBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	c := browser.Start(t)
	w, _ := WebsiteOf("tudou")
	for _, body := range []string{"你的 ChatGPT 代码为 482913", "验证码：482913"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, strings.Replace(tudouPage, "BODY", body, 1))
		}))
		t.Cleanup(srv.Close)
		site := w.Rules
		site.URL = srv.URL + "/mapt"
		v := &mailsite.Visitor{Window: c.Open(t, site.URL), Job: mailsite.Job{Site: site, Email: "a@example.test", Password: "test-pass", Secret: "test-key"},
			Since: time.Now(), Until: time.Now().Add(time.Minute), Say: func(signin.Status) {}}
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		code, err := v.Run(ctx)
		cancel()
		if err != nil || code != "482913" {
			t.Errorf("%s: %q %v", body, code, err)
		}
	}
}
