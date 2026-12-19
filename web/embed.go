package web

import "embed"

// Assets embeds the compiled-in admin console and customer portal static files.
//
//go:embed *.html *.css *.js *.svg portal
var Assets embed.FS
