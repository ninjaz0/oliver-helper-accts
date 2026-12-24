package agent

import "time"

// AddressQuality is what the server knows about the address that this computer
// reaches it from. It never says the address itself.
type AddressQuality struct {
	Place string `json:"place,omitempty"`
	Score *int   `json:"score,omitempty"`
	Grade string `json:"grade,omitempty"`
	Type  string `json:"type,omitempty"`
	Low   bool   `json:"low,omitempty"` // below what is accepted
}

// addressAge is how long that may be shown without hearing from the server. By
// then the computer may well be in another network.
const addressAge = 2 * time.Minute

// addressLocked returns what is still worth showing. Called with mu held.
func (c *Core) addressLocked() *AddressQuality {
	if c.address == nil || c.addressRead.IsZero() || c.NowMono().Sub(c.addressRead) > addressAge {
		return nil
	}
	return c.address
}
