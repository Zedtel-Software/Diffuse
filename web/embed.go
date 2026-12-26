// Package web embeds the Diffuse web admin.
package web

import "embed"

// Files holds dist/ (index.html, app.js, app.css).
//
//go:embed dist
var Files embed.FS
