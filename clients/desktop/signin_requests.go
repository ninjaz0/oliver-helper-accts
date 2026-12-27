package main

import "net/http"

// refuseRequests is the whole server of the sign-in window: it only shows pages
// from outside, and scripts answer over the window itself. It goes around
// everything that Wails would serve, see application.AssetOptions.Middleware.
func refuseRequests(http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		refusedRequest() // nothing, except in a practice build
		w.WriteHeader(http.StatusForbidden)
	})
}
