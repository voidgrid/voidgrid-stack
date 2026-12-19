package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCacheStatic(t *testing.T) {
	h := cacheStatic(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for name, tc := range map[string]struct{ url, want string }{
		"current version": {"/terminal.css?v=" + assetVersion(), "public, max-age=31536000, immutable"},
		"old version":     {"/terminal.css?v=old", "no-cache"},
		"no version":      {"/terminal.css", "no-cache"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.url, nil))
		if got := w.Header().Get("Cache-Control"); got != tc.want {
			t.Errorf("%s: Cache-Control = %q, want %q", name, got, tc.want)
		}
	}
}

func TestAssetVersionChangesNothingBetweenCalls(t *testing.T) {
	if v := assetVersion(); len(v) != 12 || v != assetVersion() {
		t.Errorf("assetVersion = %q", v)
	}
}
