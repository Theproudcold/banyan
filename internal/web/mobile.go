package web

import (
	"embed"
	"net/http"
	"strings"
)

//go:embed static/mobile/*
var phone embed.FS

func Mobile() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" && r.Method != "HEAD" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/mobile/")
		if name == "" {
			name = "index.html"
		}
		mime := map[string]string{
			"index.html":           "text/html; charset=utf-8",
			"app.css":              "text/css; charset=utf-8",
			"app.js":               "text/javascript; charset=utf-8",
			"sw.js":                "text/javascript; charset=utf-8",
			"manifest.webmanifest": "application/manifest+json",
			"icon.png":             "image/png", "mark.svg": "image/svg+xml",
		}[name]
		if mime == "" {
			http.NotFound(w, r)
			return
		}
		b, err := phone.ReadFile("static/mobile/" + name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Cache-Control", "no-cache")
		if r.Method == "GET" {
			_, _ = w.Write(b)
		}
	})
}
