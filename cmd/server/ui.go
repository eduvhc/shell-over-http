package main

import (
	"embed"
	"io/fs"
	"net/http"
)

// indexHTML is the browser chat UI, baked into the binary so the server stays a
// single self-contained file. It talks to /run like any other client, sending
// the token the user types into the page.
//
//go:embed web/index.html
var indexHTML string

// liveHTML is the read-only session watcher: it lists sessions and tails the
// chosen one's output log live, without consuming the session's /output stream.
//
//go:embed web/live.html
var liveHTML string

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(indexHTML))
}

func handleLive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(liveHTML))
}

// vendorFS holds third-party browser assets (xterm.js) baked into the binary, so
// the UI needs no CDN and the server stays self-contained and offline-capable.
//
//go:embed web/vendor
var vendorFS embed.FS

// assetsHandler serves the embedded vendor assets under /assets/.
func assetsHandler() http.Handler {
	sub, _ := fs.Sub(vendorFS, "web/vendor")
	return http.StripPrefix("/assets/", http.FileServer(http.FS(sub)))
}
