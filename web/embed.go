// Package web embeds the reference web frontend.
package web

import "embed"

//go:embed index.html
var FS embed.FS
