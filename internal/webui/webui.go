// Package webui holds the browser client, embedded into the binary.
package webui

import (
	"embed"
	"io/fs"
)

//go:embed static
var embedded embed.FS

// FS returns the client's files rooted at the directory that holds index.html.
func FS() fs.FS {
	sub, err := fs.Sub(embedded, "static")
	if err != nil {
		panic(err) // unreachable: "static" is embedded above
	}
	return sub
}
