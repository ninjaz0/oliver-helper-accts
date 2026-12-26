package inbox

import (
	"encoding/json"
	"net/url"
	"regexp"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/mailsite"
)

// The list is only looked at here, nothing connects to what is in it.
func TestWebsitesAreComplete(t *testing.T) {
	ids, names := map[string]bool{Link: true, Site: true, Person: true, Proof: true}, map[string]bool{}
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
	// Accounts from before the list have this one.
	if w, ok := WebsiteOf("visit"); !ok || w.Method != Visit {
		t.Error("the first website to visit is missing")
	}
	for id, want := range map[string]string{Link: Link, Site: Site, Person: Person, Proof: "", "": "", "pigeon": ""} {
		if got, ok := ChannelOf(id); got != want || ok != (want != "") {
			t.Errorf("%q: %q", id, got)
		}
	}
}
