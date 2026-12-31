package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHandlerReturns404ForMissingAssetsDotfilesAndNoCacheForIndex(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html><title>SMS Hub</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "index-NEW.js"), []byte("console.log('ok');"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=1"), 0o644); err != nil {
		t.Fatal(err)
	}

	h, ok := Handler(dir)
	if !ok {
		t.Fatalf("expected Handler(%s) ok=true", dir)
	}

	// 1. Existing hashed asset -> 200 immutable
	req1 := httptest.NewRequest(http.MethodGet, "/assets/index-NEW.js", nil)
	res1 := httptest.NewRecorder()
	h.ServeHTTP(res1, req1)
	if res1.Code != http.StatusOK || !strings.Contains(res1.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("expected 200 immutable for existing asset, got %d (%q)", res1.Code, res1.Header().Get("Cache-Control"))
	}

	// 2. Stale/missing static assets, existing/missing dotfiles, and /api -> MUST return 404
	for _, p := range []string{
		"/assets/EsimProfilesPage-OLDHASH.js",
		"/stale.css",
		"/missing.woff2",
		"/site.webmanifest",
		"/robots.txt",
		"/.env",
		"/.git/HEAD",
		"/assets/.DS_Store",
		"/api",
		"/api/unknown",
	} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		if res.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for %s, got %d body=%q", p, res.Code, res.Body.String())
		}
	}

	// 3. Root, direct /index.html (no 301 redirect!), and client-side SPA route -> 200 index.html with no-cache, no-store
	for _, p := range []string{"/", "/index.html", "/esim-profiles"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "SMS Hub") {
			t.Fatalf("expected 200 SPA index.html for %s, got %d", p, res.Code)
		}
		cc := res.Header().Get("Cache-Control")
		if !strings.Contains(cc, "no-store") || !strings.Contains(cc, "no-cache") {
			t.Fatalf("expected no-cache, no-store on %s, got %q", p, cc)
		}
	}
}
