// Package web renders the server's pages. Templates and styles are embedded in
// the binary, so a page needs nothing from anywhere else.
package web

import (
	"bytes"
	"embed"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"

	"github.com/voidgrid/voidgrid-stack/internal/version"
)

//go:embed templates static
var files embed.FS

var home = template.Must(template.ParseFS(files, "templates/layout.html", "templates/home.html"))

// Register adds the pages and their static files to mux.
func Register(mux *http.ServeMux) {
	static, err := fs.Sub(files, "static")
	if err != nil {
		panic(err) // the directory is embedded above
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		render(w, home, map[string]string{"Title": "Home", "Version": version.Version})
	})
}

// render builds the whole page before sending any of it, so a template error
// gives a 500 and not half a page.
func render(w http.ResponseWriter, page *template.Template, data any) {
	var buf bytes.Buffer
	if err := page.ExecuteTemplate(&buf, "layout", data); err != nil {
		slog.Error("render", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := buf.WriteTo(w); err != nil {
		slog.Debug("write page", "err", err)
	}
}
