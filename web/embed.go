// Package web embeds the templates and the stylesheet.
package web

import "embed"

//go:embed templates static
var FS embed.FS
