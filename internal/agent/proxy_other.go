//go:build (!darwin && !windows) || (darwin && !cgo)

package agent

// readSystemProxy has no OS proxy source here; only the environment applies.
func readSystemProxy() proxySettings { return proxySettings{} }
