package webui

import (
	"embed"
	"io/fs"
	"net/http"
)

// assets holds the browser UI. Embedding keeps plundrio a single
// self-contained binary — the container needs no extra mount, and the UI can
// never drift out of step with the API it talks to.
//
//go:embed assets
var assets embed.FS

// assetHandler serves the embedded UI at the root.
//
// Unknown paths fall through to index.html rather than 404ing, so the UI can
// grow client-side routes later without a server change.
func assetHandler() http.Handler {
	sub, err := fs.Sub(assets, "assets")
	if err != nil {
		// Only reachable if the embed directive and this path disagree, which
		// is a build-time mistake, not a runtime condition.
		panic("webui: embedded assets missing: " + err.Error())
	}
	fileServer := http.FileServer(http.FS(sub))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := fs.Stat(sub, trimLeadingSlash(r.URL.Path)); err != nil {
			r = r.Clone(r.Context())
			r.URL.Path = "/"
		}
		fileServer.ServeHTTP(w, r)
	})
}

func trimLeadingSlash(p string) string {
	if p == "" || p == "/" {
		return "index.html"
	}
	if p[0] == '/' {
		return p[1:]
	}
	return p
}
