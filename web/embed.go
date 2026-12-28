// Package web embeds the Diffuse web admin.
package web

import "embed"

// Files holds dist/ (the page, its scripts and its style).
//
//go:embed dist
var Files embed.FS
