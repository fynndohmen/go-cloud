package main

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func downloadRequest(path string) *http.Request {
	return httptest.NewRequest(http.MethodGet, "/api/download?"+url.Values{"path": {path}}.Encode(), nil)
}

func downloadFixture(t *testing.T, root, name string, data []byte) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0644); err != nil {
		t.Fatal(err)
	}
}

func TestDirectoryDownload(t *testing.T) {
	root := t.TempDir()
	folder := "Urlaub März"
	files := map[string][]byte{
		folder + "/readme.txt":     []byte("hello"),
		folder + "/sub/数据.bin":    {0, 1, 128, 255},
		folder + "/.hidden":        []byte("hidden content"),
	}
	for name, data := range files {
		downloadFixture(t, root, name, data)
	}
	// Include more than one Readdirnames batch, plus nested empty directories.
	for i := 0; i < 140; i++ {
		name := fmt.Sprintf("%s/item-%03d.txt", folder, i)
		files[name] = []byte(name)
		downloadFixture(t, root, name, files[name])
	}
	for _, name := range []string{"sub/empty/deeper", "empty"} {
		if err := os.MkdirAll(filepath.Join(root, folder, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	downloadFixture(t, root, "unrelated.txt", []byte("must not be included"))

	rec := httptest.NewRecorder()
	serveDownload(rec, downloadRequest("/"+folder), root)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("unexpected response: %d %v", rec.Code, rec.Header())
	}
	disposition, params, err := mime.ParseMediaType(rec.Header().Get("Content-Disposition"))
	if err != nil || disposition != "attachment" || params["filename"] != folder+".zip" {
		t.Fatalf("invalid download name: %q, %v", rec.Header().Get("Content-Disposition"), err)
	}

	archive, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	dirs := map[string]bool{
		folder + "/":                 true,
		folder + "/sub/":             true,
		folder + "/sub/empty/":       true,
		folder + "/sub/empty/deeper/": true,
		folder + "/empty/":           true,
	}
	for _, entry := range archive.File {
		if entry.FileInfo().IsDir() {
			if !dirs[entry.Name] {
				t.Fatalf("unexpected/duplicate directory %q", entry.Name)
			}
			delete(dirs, entry.Name)
			continue
		}
		expected, ok := files[entry.Name]
		if !ok {
			t.Fatalf("unexpected/duplicate file %q", entry.Name)
		}
		r, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil || !bytes.Equal(data, expected) {
			t.Fatalf("incorrect contents of %q: %v", entry.Name, err)
		}
		delete(files, entry.Name)
	}
	if len(files) != 0 || len(dirs) != 0 {
		t.Fatalf("missing entries: files=%v dirs=%v", files, dirs)
	}
}

func TestEmptyDirectoryDownload(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	serveDownload(rec, downloadRequest("/empty"), root)
	archive, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("empty folder response: %d %v", rec.Code, err)
	}
	if len(archive.File) != 1 || archive.File[0].Name != "empty/" || !archive.File[0].FileInfo().IsDir() {
		t.Fatal("empty folder was not preserved")
	}
}

func TestRegularFileDownloadAndRange(t *testing.T) {
	root := t.TempDir()
	downloadFixture(t, root, "file.txt", []byte("hello world"))
	for _, tc := range []struct {
		rangeHeader string
		want        string
		status      int
	}{
		{"", "hello world", http.StatusOK},
		{"bytes=6-10", "world", http.StatusPartialContent},
	} {
		rec := httptest.NewRecorder()
		req := downloadRequest("/file.txt")
		if tc.rangeHeader != "" {
			req.Header.Set("Range", tc.rangeHeader)
		}
		serveDownload(rec, req, root)
		if rec.Code != tc.status || rec.Body.String() != tc.want {
			t.Fatalf("unexpected single file response: %d %q", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Content-Disposition") != "" ||
			!strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
			t.Fatalf("inline file behavior changed: %v", rec.Header())
		}
	}
}

func TestDownloadRejectedPaths(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	downloadFixture(t, outside, "secret.txt", []byte("must not leak"))
	downloadFixture(t, root, "trash/entry/file.txt", []byte("trashed"))
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linked-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "bad:name"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		path string
		code int
	}{
		{"", http.StatusBadRequest},
		{"/", http.StatusBadRequest},
		{"/../secret.txt", http.StatusBadRequest},
		{"relative/../../secret.txt", http.StatusBadRequest},
		{"/missing", http.StatusNotFound},
		{"/link", http.StatusForbidden},
		{"/linked-dir", http.StatusForbidden},
		{"/linked-dir/secret.txt", http.StatusNotFound},
		{"/trash", http.StatusForbidden},
		{"/trash/entry", http.StatusForbidden},
		{"/bad:name", http.StatusBadRequest},
		{"/pipe", http.StatusBadRequest},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			serveDownload(rec, downloadRequest(tc.path), root)
			if rec.Code != tc.code || strings.Contains(rec.Body.String(), "must not leak") {
				t.Fatalf("unexpected response: %d %q", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("Content-Disposition") != "" {
				t.Fatal("an error response must not be a ZIP attachment")
			}
		})
	}
}

func TestFolderDownloadRejectsNestedSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	downloadFixture(t, outside, "secret.txt", []byte("must not leak"))
	if err := os.Mkdir(filepath.Join(root, "folder"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "folder", "symlink")); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	serveDownload(rec, downloadRequest("/folder"), root)
	if rec.Code != http.StatusInternalServerError ||
		rec.Header().Get("Content-Disposition") != "" ||
		strings.Contains(rec.Body.String(), "must not leak") {
		t.Fatalf("unexpected response: %d %q", rec.Code, rec.Body.String())
	}
}

func TestFolderDownloadCancelled(t *testing.T) {
	root := t.TempDir()
	downloadFixture(t, root, "folder/file.txt", []byte("data"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	serveDownload(rec, downloadRequest("/folder").WithContext(ctx), root)
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("Content-Disposition") != "" {
		t.Fatalf("unexpected cancellation response: %d %v", rec.Code, rec.Header())
	}
}

func TestDownloadRequiresSessionAndGet(t *testing.T) {
	rec := httptest.NewRecorder()
	downloadHandler(rec, downloadRequest("/folder"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous download returned %d", rec.Code)
	}
	const token = "folder-download-test-session"
	sessions[token] = 123
	defer delete(sessions, token)
	req := httptest.NewRequest(http.MethodPost, "/api/download?path=/folder", nil)
	req.AddCookie(&http.Cookie{Name: "session_id", Value: token})
	rec = httptest.NewRecorder()
	downloadHandler(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("non-GET request returned %d", rec.Code)
	}
}

func TestConfiguredRootMayBeSymlink(t *testing.T) {
	realRoot := t.TempDir()
	downloadFixture(t, realRoot, "folder/file.txt", []byte("data"))
	link := filepath.Join(t.TempDir(), "configured-root")
	if err := os.Symlink(realRoot, link); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	serveDownload(rec, downloadRequest("/folder"), link)
	if rec.Code != http.StatusOK {
		t.Fatalf("configured root symlink returned %d", rec.Code)
	}
	if _, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len())); err != nil {
		t.Fatal(err)
	}
}

type failingDownloadWriter struct {
	header http.Header
}

func (w *failingDownloadWriter) Header() http.Header { return w.header }
func (w *failingDownloadWriter) WriteHeader(int)    {}
func (w *failingDownloadWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestFolderDownloadAbortsOnResponseWriteFailure(t *testing.T) {
	root := t.TempDir()
	downloadFixture(t, root, "folder/file.txt", []byte("data"))
	defer func() {
		if got := recover(); got != http.ErrAbortHandler {
			t.Fatalf("expected stream abort, got %v", got)
		}
	}()
	serveDownload(&failingDownloadWriter{header: make(http.Header)}, downloadRequest("/folder"), root)
}
