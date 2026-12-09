package main

import (
	_ "embed"
	"net/http"
)

// indexHTML is the browser chat UI, baked into the binary so the server stays a
// single self-contained file. It talks to /run like any other client, sending
// the token the user types into the page.
//
//go:embed web/index.html
var indexHTML string

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(indexHTML))
}
