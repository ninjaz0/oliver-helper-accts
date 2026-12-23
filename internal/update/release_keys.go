//go:build !trial

package update

import _ "embed"

// The keys that this program trusts. There are none in the source until the
// owner of the product has made them, see docs/auto-update/keys.md.
//
//go:embed release_keys.txt
var releaseKeys string
