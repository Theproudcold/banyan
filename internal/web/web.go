// Package web serves the self-contained Banyan dashboard.
package web

import (
	"embed"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"banyan/internal/deviceart"
)

//go:embed static/index.html static/styles.css static/js/*.js
var assets embed.FS

var dashboard = assembleDashboard()

func assembleDashboard() []byte {
	const (
		cssPlaceholder = "/*__BANYAN_CSS__*/"
		jsPlaceholder  = "/*__BANYAN_JS__*/"
	)
	read := func(path string) string {
		source, err := assets.ReadFile(path)
		if err != nil {
			panic(fmt.Errorf("load dashboard asset %s: %w", path, err))
		}
		return string(source)
	}

	template := read("static/index.html")
	for _, placeholder := range []string{cssPlaceholder, jsPlaceholder} {
		if strings.Count(template, placeholder) != 1 {
			panic(fmt.Sprintf("dashboard template must contain exactly one %s", placeholder))
		}
	}

	var script strings.Builder
	script.WriteString("(() => {\n")
	// Core defines the shared scope. Boot binds events after all modules are initialized.
	for _, module := range []string{"core", "nodes", "jobs", "ssh", "cluster", "workspace", "boot"} {
		source := read("static/js/" + module + ".js")
		script.WriteString(source)
		if !strings.HasSuffix(source, "\n") {
			script.WriteByte('\n')
		}
	}
	script.WriteString("})();")

	styles := strings.TrimRight(read("static/styles.css"), "\r\n")
	html := strings.NewReplacer(cssPlaceholder, styles, jsPlaceholder, script.String(),
		"<!--grove-->", deviceart.Grove,
		"<!--desktop-->", deviceart.Desktop,
		"<!--server-->", deviceart.Server,
		"<!--gpu-->", deviceart.GPU,
		"<!--laptop-->", deviceart.Laptop,
		"<!--mini-->", deviceart.Mini,
	).Replace(template)
	if strings.Contains(html, "/*__BANYAN_") {
		panic("dashboard contains an unexpanded asset placeholder")
	}
	return []byte(html)
}

func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Length", strconv.Itoa(len(dashboard)))
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src blob:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		if r.Method == http.MethodGet {
			_, _ = w.Write(dashboard)
		}
	})
}
