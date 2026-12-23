//go:build trial

package update

import _ "embed"

// Keys that cmd/accts-drill makes for one drill. The file is not in the repository.
//
//go:embed release_keys_trial.txt
var releaseKeys string
