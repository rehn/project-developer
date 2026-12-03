package main

import (
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Download counterpart to projectupload.go: lists and serves files under <project>/.uploaded.

type uploadedFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// uploadedRoot returns the real path of .uploaded, or "" when it doesn't exist yet.
func uploadedRoot(p project) (string, error) {
	root, err := resolveIn(p, projectUploadDir)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return "", nil
	}
	return root, nil
}

// GET /api/projects/{id}/uploaded -> [{path, size}] relative to .uploaded/, recursive.
// Symlinks and special files are skipped.
func handleListUploaded(w http.ResponseWriter, r *http.Request) {
	p, err := getProject(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	out := []uploadedFile{}
	root, err := uploadedRoot(p)
	if err != nil {
		fail(w, err)
		return
	}
	if root != "" {
		filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			info, err := d.Info()
			rel, rerr := filepath.Rel(root, path)
			if err != nil || rerr != nil {
				return nil
			}
			out = append(out, uploadedFile{filepath.ToSlash(rel), info.Size()})
			return nil
		})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Path) < strings.ToLower(out[j].Path) })
	writeJSON(w, out)
}

// GET /api/projects/{id}/uploaded/file?path=<relative to .uploaded>
func handleDownloadUploaded(w http.ResponseWriter, r *http.Request) {
	p, err := getProject(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	rel := strings.Trim(filepath.ToSlash(filepath.Clean("/"+r.URL.Query().Get("path"))), "/")
	if rel == "" || hasGitSegment(rel) {
		writeErr(w, 400, "Invalid file path")
		return
	}
	root, err := uploadedRoot(p)
	if err != nil {
		fail(w, err)
		return
	}
	path, err := resolveIn(p, projectUploadDir+"/"+rel)
	// resolveIn only keeps the path inside the checkout; a symlink in .uploaded must not lead elsewhere in it (e.g. .git).
	if err != nil || root == "" || !strings.HasPrefix(path, root+string(filepath.Separator)) {
		writeErr(w, 404, "File not found")
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, 404, "File not found")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		writeErr(w, 404, "File not found")
		return
	}
	// Always an opaque attachment: uploaded HTML/SVG must not render on the app's origin.
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(path)}))
	http.ServeContent(w, r, "", st.ModTime(), f)
}
