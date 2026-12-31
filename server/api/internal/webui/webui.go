package webui

import (
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
)

// Handler serves a built single-page application and falls back to index.html
// for client-side routes, while returning strict 404s for missing static assets
// so stale hashed ES module imports never receive HTML with a text/html MIME type.
func Handler(directory string) (http.Handler, bool) {
	root := os.DirFS(directory)
	if _, err := fs.Stat(root, "index.html"); err != nil {
		return nil, false
	}

	files := http.FileServer(http.FS(root))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}

		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if name == "." || name == "" {
			name = "index.html"
		}
		if hasDotPathSegment(name) {
			w.Header().Set("Cache-Control", "no-store")
			http.NotFound(w, r)
			return
		}
		if name == "index.html" {
			setNoCacheHeaders(w)
			clone := r.Clone(r.Context())
			clone.URL.Path = "/"
			files.ServeHTTP(w, clone)
			return
		}
		if info, err := fs.Stat(root, name); err != nil || info.IsDir() {
			if isStaticAssetPath(name) {
				w.Header().Set("Cache-Control", "no-store")
				http.NotFound(w, r)
				return
			}
			setNoCacheHeaders(w)
			clone := r.Clone(r.Context())
			clone.URL.Path = "/"
			files.ServeHTTP(w, clone)
			return
		}
		if strings.HasPrefix(name, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		files.ServeHTTP(w, r)
	}), true
}

func hasDotPathSegment(cleanRel string) bool {
	for _, seg := range strings.Split(cleanRel, "/") {
		if len(seg) > 0 && seg[0] == '.' {
			return true
		}
	}
	return false
}

func setNoCacheHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
}

func isStaticAssetPath(cleanRel string) bool {
	if strings.HasPrefix(cleanRel, "assets/") {
		return true
	}
	switch strings.ToLower(path.Ext(cleanRel)) {
	case ".js", ".mjs", ".cjs", ".css", ".map", ".wasm", ".json", ".webmanifest", ".txt", ".xml",
		".png", ".jpg", ".jpeg", ".gif", ".svg", ".ico", ".webp", ".avif",
		".woff", ".woff2", ".ttf", ".otf":
		return true
	default:
		return false
	}
}
