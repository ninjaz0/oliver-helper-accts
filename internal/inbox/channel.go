package inbox

import (
	"context"
	"net/http"
)

// Method is a way to get the codes that OpenAI sends to an account's address.
// Whatever it is, an administrator enters the code if nothing comes of it.
type Method struct {
	// Check cleans the address that an administrator has entered for it. It is
	// nil if the method has none.
	Check func(raw string) (string, error)
	// Read gets the latest mail. It is nil if only a person can do that, say
	// because a website wants to know that it is one.
	Read func(ctx context.Context, hc *http.Client, box Box) (Mail, error)
	// Fresh is the same without anything that was known or asked before, for the
	// latest mail when a sign-in begins. If it is nil, Read has nothing of that.
	Fresh func(ctx context.Context, hc *http.Client, box Box) (Mail, error)
}

// Box is a mailbox as a method needs it.
type Box struct {
	URL   string // the link, or the website
	Email string
	Proof string // see ProofOf
}

func (Box) String() string   { return "[REDACTED Box]" }
func (Box) GoString() string { return "[REDACTED Box]" }

const (
	Link   = "link"   // answers with the latest mail
	Site   = "site"   // a website that an administrator opens
	Person = "manual" // the administrator knows where to look
	// These two need a website, see Websites.
	Proof = "proof" // it gives codes to who can prove to have the account's key
	Visit = "visit" // the client opens it, and its user passes the check
	// Before there were several websites to visit, accounts noted only this name,
	// see store.oldVisitTx. So it is never the ID of one.
)

var methods = map[string]Method{
	Link: {Check: CheckURL, Read: func(ctx context.Context, hc *http.Client, box Box) (Mail, error) {
		return Read(ctx, hc, box.URL, box.Email)
	}},
	Site:   {Check: CheckURL},
	Person: {},
	Proof: {Read: func(ctx context.Context, hc *http.Client, box Box) (Mail, error) {
		return readProof(ctx, hc, box, false)
	}, Fresh: func(ctx context.Context, hc *http.Client, box Box) (Mail, error) {
		return readProof(ctx, hc, box, true)
	}},
	Visit: {},
}

func MethodOf(name string) Method { return methods[name] }

// ChannelOf returns the method of a channel, which is what an account notes: the
// ID of a website, or a method that needs none.
func ChannelOf(id string) (method string, ok bool) {
	if w, ok := WebsiteOf(id); ok {
		return w.Method, true
	}
	switch id {
	case Link, Site, Person:
		return id, true
	}
	return "", false
}
