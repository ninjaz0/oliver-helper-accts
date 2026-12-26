package inbox

import "github.com/ninjaz0/oliver-helper-accts/internal/mailsite"

// Website is a website that has the codes of accounts. Each is a channel of its
// own, under the name that the administrator knows it by.
type Website struct {
	// ID is stored with every account that uses the website, so it never changes
	// and is never used again for another one.
	ID, Name string
	Method   string        // Proof or Visit
	URL      string        // for Proof: https:// and the host
	Rules    mailsite.Site // for Visit
}

// Websites is all of them, in the order of the choice. For another website of a
// known method, an entry here is enough. An account whose website is no longer
// here is a matter for the administrator. Tests put their own ones in.
var Websites = []Website{
	{ID: "xxxxxn", Name: "xxxxxn", Method: Proof, URL: "https://xxxxxn.com"},
	// The first one to visit. Its ID is the name of the method, because older
	// servers know no other, and have its rules in their database.
	{ID: "visit", Name: "土豆", Method: Visit, Rules: mailsite.Site{
		URL:     "https://tukusui.com/mapt",
		Line:    "#inImport",
		Submit:  "#btnImportAndFetch",
		Refresh: "#btnRefreshActive",
		Code:    "#viewerContent .otp-code",
		Time:    "#viewerContent .meta-item:nth-child(3) .meta-v",
	}},
}

// WebsiteOf returns the website with an ID.
func WebsiteOf(id string) (Website, bool) {
	for _, w := range Websites {
		if w.ID == id {
			return w, true
		}
	}
	return Website{}, false
}

// Address is where a person finds the website.
func (w Website) Address() string {
	if w.Method == Visit {
		return w.Rules.URL
	}
	return w.URL
}
