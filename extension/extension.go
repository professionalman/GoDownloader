// Package extension holds the browser extension. GoDownloader writes it to a folder from which the browser loads it.
package extension

import "embed"

//go:embed manifest.json *.js popup.html popup.css icons/*.png
var Files embed.FS

// ID is the ID browsers give the extension. It follows from "key" in manifest.json, which is a public key; the private
// key was never kept. A store gives the extension another key and ID.
const ID = "jdjnfhmcadepcinmmohnfcejfdjkacbm"
