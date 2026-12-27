// Package webui embeds the dashboard and playground (a dependency-free
// single-page app) so sandboxd serves it without a separate web server.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed static
var files embed.FS

// contentSecurityPolicy allows only our own scripts and styles. Rich outputs
// from sandboxes (HTML tables) are shown in script-less sandboxed iframes and
// charts as data: images, so sandbox output can never run code in the app.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; connect-src 'self'; frame-src 'self'; frame-ancestors 'none'; " +
	"base-uri 'none'; form-action 'self'; object-src 'none'"

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}

// Index serves the app shell at "/".
func Index() http.Handler {
	page, err := files.ReadFile("static/index.html")
	if err != nil {
		panic(err) // embedded at build time
	}
	return secure(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	}))
}

// Static serves /static/*.
func Static() http.Handler {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic(err)
	}
	return secure(http.StripPrefix("/static/", http.FileServer(http.FS(sub))))
}
