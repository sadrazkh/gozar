// Package web embeds the panel.
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:static
var files embed.FS

// Static is the content of web/static.
func Static() fs.FS {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic(err) // the directory is embedded above
	}
	return sub
}
