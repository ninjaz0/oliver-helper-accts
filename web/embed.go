package web

import "embed"

// Assets embeds the compiled-in customer portal (served at /) and admin console (served at /admin/) static files.
//
//go:embed *.html *.css *.js *.svg admin
var Assets embed.FS

// TokensCSS shares the web color, type and spacing variables with desktop clients.
//
//go:embed tokens.css
var TokensCSS []byte
