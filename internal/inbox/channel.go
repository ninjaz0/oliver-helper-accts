package inbox

import (
	"context"
	"net/http"
)

// Channel is a way to get the codes that OpenAI sends to an account's address.
// Whatever it is, an administrator enters the code if nothing comes of it. For
// another way that a server can go by itself, add it to channels, and to the
// choice in web/admin/mail-sources.js.
type Channel struct {
	// Check cleans the address that an administrator has entered for it. It is
	// nil if the channel has none.
	Check func(raw string) (string, error)
	// Read gets the latest mail. It is nil if only a person can do that, say
	// because a website wants to know that it is one.
	Read func(ctx context.Context, hc *http.Client, address, email string) (Mail, error)
}

const (
	Link   = "link"   // answers with the latest mail
	Site   = "site"   // a website that an administrator opens
	Visit  = "visit"  // a website that the client opens, and its user passes the check
	Person = "manual" // the administrator knows where to look
)

var channels = map[string]Channel{
	Link:   {Check: CheckURL, Read: Read},
	Site:   {Check: CheckURL},
	Visit:  {}, // where that is, the server knows for all accounts
	Person: {},
}

// ChannelOf returns the channel of a name.
func ChannelOf(name string) (Channel, bool) {
	c, ok := channels[name]
	return c, ok
}
