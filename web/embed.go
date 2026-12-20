package web

import "embed"

// Assets embeds the compiled-in customer portal (served at /) and admin console (served at /admin/) static files.
//
//go:embed *.html *.css *.js *.svg admin
var Assets embed.FS
