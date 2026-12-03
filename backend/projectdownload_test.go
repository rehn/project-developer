package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUploadedDownload(t *testing.T) {
	api, _ := testDB(t)
	up := filepath.Join(api.Dir, ".uploaded")
	os.MkdirAll(filepath.Join(up, "sub"), 0o755)
	os.WriteFile(filepath.Join(up, "a.html"), []byte("<b>hi</b>"), 0o644)
	os.WriteFile(filepath.Join(up, "sub", "b.txt"), []byte("bee"), 0o644)
	os.MkdirAll(filepath.Join(api.Dir, ".git"), 0o755)
	os.WriteFile(filepath.Join(api.Dir, ".git", "config"), []byte("secret"), 0o644)
	os.WriteFile(filepath.Join(api.Dir, "outside.txt"), []byte("inside checkout"), 0o644)
	os.Symlink(filepath.Join(api.Dir, ".git", "config"), filepath.Join(up, "link-git"))
	os.Symlink(filepath.Join(api.Dir, "outside.txt"), filepath.Join(up, "link-out"))

	get := func(h http.HandlerFunc, url string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", url, nil)
		r.SetPathValue("id", itoa(api.ID))
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}

	w := get(handleListUploaded, "/")
	if got := w.Body.String(); !strings.Contains(got, `"a.html"`) || !strings.Contains(got, `"sub/b.txt"`) || strings.Contains(got, "link-") {
		t.Fatalf("list = %s", got)
	}

	w = get(handleDownloadUploaded, "/?path=sub/b.txt")
	if w.Code != 200 || w.Body.String() != "bee" {
		t.Fatalf("download = %d %q", w.Code, w.Body.String())
	}
	w = get(handleDownloadUploaded, "/?path=a.html")
	if ct := w.Header().Get("Content-Type"); ct != "application/octet-stream" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("headers = %v", w.Header())
	}

	for _, bad := range []string{"link-git", "link-out", "../outside.txt", "../.git/config", "sub", "missing", ""} {
		if w := get(handleDownloadUploaded, "/?path="+bad); w.Code == 200 {
			t.Errorf("path %q was served: %q", bad, w.Body.String())
		}
	}
}
