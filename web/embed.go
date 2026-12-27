package web

import "embed"

// Assets embeds the compiled-in customer portal (served at /) and admin console (served at /admin/) static files.
//
//go:embed *.html *.css *.js *.svg *.png *.jpg admin medals
var Assets embed.FS

// TokensCSS shares the web color, type and spacing variables with desktop clients.
//
//go:embed tokens.css
var TokensCSS []byte

// MotionJS is the one implementation of motion, shared in the same way.
//
//go:embed motion.js
var MotionJS []byte

// QRJS draws QR codes, for the two-step key of an administrator and for payments
// in the desktop client.
//
//go:embed qr.js
var QRJS []byte
