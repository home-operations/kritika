package install

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"

	"github.com/home-operations/kritika/internal/tuning"
)

// entry is one entry of an archive a test builds.
type entry struct {
	name, body, link string
	typ              byte
	mode             int64
}

func file(name, body string) entry {
	return entry{name: name, body: body, typ: tar.TypeReg, mode: 0o755}
}

func tarball(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Linkname: e.link, Size: int64(len(e.body))}
		if e.typ != tar.TypeReg && e.typ != tar.TypeCont {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func gzipped(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUnpackFormats(t *testing.T) {
	tarBody := tarball(t, file("bin/tool", "tool"))
	var xzBody, zstBody bytes.Buffer
	xw, err := xz.NewWriter(&xzBody)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := xw.Write(tarBody); err != nil {
		t.Fatal(err)
	}
	if err := xw.Close(); err != nil {
		t.Fatal(err)
	}
	zw, err := zstd.NewWriter(&zstBody)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(tarBody); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for format, body := range map[string][]byte{"tar": tarBody, "tgz": gzipped(t, tarBody), "tar.xz": xzBody.Bytes(), "tar.zst": zstBody.Bytes()} {
		t.Run(format, func(t *testing.T) {
			dir := t.TempDir()
			download := filepath.Join(dir, "download")
			if err := os.WriteFile(download, body, 0o644); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(dir, "root")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := Unpack(t.Context(), download, format, "tool."+format, root); err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(filepath.Join(root, "bin", "tool")); err != nil || string(b) != "tool" {
				t.Errorf("bin/tool = %q, %v", b, err)
			}
		})
	}
}

// TestUnpackZipBackslashes: a zip whose entries separate their directories
// with backslashes, as Windows' own tools write them, unpacks into those
// directories.
func TestUnpackZipBackslashes(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if _, err := zw.Create(`tool-1\`); err != nil {
		t.Fatal(err)
	}
	w, err := zw.Create(`tool-1\bin\tool`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("tool")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	download := filepath.Join(dir, "download")
	if err := os.WriteFile(download, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Unpack(t.Context(), download, "zip", "tool.zip", root); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "tool-1", "bin", "tool")); err != nil || string(b) != "tool" {
		t.Errorf("tool-1/bin/tool = %q, %v", b, err)
	}
	if err := os.WriteFile(download, func() []byte {
		var out bytes.Buffer
		zw := zip.NewWriter(&out)
		_, _ = zw.Create(`..\evil`)
		_ = zw.Close()
		return out.Bytes()
	}(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Unpack(t.Context(), download, "zip", "tool.zip", root); err == nil || !strings.Contains(err.Error(), "not a path within") {
		t.Errorf("Unpack of an entry that backslashes lead out of the download = %v, want it refused", err)
	}
}

func TestUnpackRefused(t *testing.T) {
	tests := []struct {
		name    string
		entries []entry
		says    string
	}{
		{"a path out of the download", []entry{file("../evil", "x")}, "not a path within"},
		{"an absolute path", []entry{file("/etc/evil", "x")}, "not a path within"},
		{"a link out of the download", []entry{{name: "out", typ: tar.TypeSymlink, link: "../../evil"}}, "leads out"},
		{"an absolute link", []entry{{name: "out", typ: tar.TypeSymlink, link: "/etc"}}, "leads out"},
		{
			"a write through a link",
			[]entry{{name: "sub/", typ: tar.TypeDir, mode: 0o755}, {name: "via", typ: tar.TypeSymlink, link: "sub"}, file("via/evil", "x")},
			"as a file and a directory",
		},
		{"a hard link to nothing written", []entry{{name: "hard", typ: tar.TypeLink, link: "missing"}}, "not a file earlier"},
		{"a file over a directory", []entry{{name: "d/", typ: tar.TypeDir, mode: 0o755}, file("d", "x")}, "as a directory and a file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			download := filepath.Join(dir, "download")
			if err := os.WriteFile(download, tarball(t, tt.entries...), 0o644); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(dir, "root")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			err := Unpack(t.Context(), download, "tar", "x.tar", root)
			if err == nil || !strings.Contains(err.Error(), tt.says) {
				t.Errorf("Unpack error = %v, want it to say %q", err, tt.says)
			}
			if _, err := os.Lstat(filepath.Join(dir, "evil")); err == nil {
				t.Error("an entry was written out of the download")
			}
		})
	}
}

// TestCommandOutOfDownload refuses a command whose path resolves out of
// the download through links each of which, read alone, stays within it.
func TestCommandOutOfDownload(t *testing.T) {
	dir := t.TempDir()
	download := filepath.Join(dir, "download")
	entries := []entry{{name: "here", typ: tar.TypeSymlink, link: "."}, {name: "cmd", typ: tar.TypeSymlink, link: "here/../secret"}}
	if err := os.WriteFile(download, tarball(t, entries...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secret"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Unpack(t.Context(), download, "tar", "x.tar", root); err != nil {
		t.Fatal(err)
	}
	if err := command(root, "cmd"); err == nil || !strings.Contains(err.Error(), "leads out") {
		t.Errorf("command error = %v, want it to lead out of the download", err)
	}
}

// TestUnpackBounded: what an archive decompresses to is bounded, the
// bodies of the entries it leaves out included.
func TestUnpackBounded(t *testing.T) {
	limit, most := int64(tuning.Get().Aqua.MaxUnpackedBytes), tuning.Get().Aqua.MaxEntries
	body := strings.Repeat("x", 4<<10)
	root := entry{name: "./", typ: tar.TypeDir, mode: 0o755}
	for _, tt := range []struct {
		name    string
		bytes   int64
		entries int
		archive []entry
		says    string
	}{
		{"a file", 1 << 10, most, []entry{file("big", body)}, "over 1024 bytes"},
		{"an entry left out", 1 << 10, most, []entry{{name: "contiguous", body: body, typ: tar.TypeCont, mode: 0o644}}, "over 1024 bytes"},
		{"the root, again", limit, 3, []entry{root, root, root, root}, "over 3 entries"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tuning.Override(t, func(v *tuning.Values) {
				v.Aqua.MaxUnpackedBytes, v.Aqua.MaxEntries = tuning.ByteSize(tt.bytes), tt.entries
			})
			dir := t.TempDir()
			download := filepath.Join(dir, "download")
			if err := os.WriteFile(download, gzipped(t, tarball(t, tt.archive...)), 0o644); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(dir, "root")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := Unpack(t.Context(), download, "tar.gz", "x.tar.gz", root); err == nil || !strings.Contains(err.Error(), tt.says) {
				t.Errorf("Unpack error = %v, want %q", err, tt.says)
			}
		})
	}
}

func TestUnpackCanceled(t *testing.T) {
	dir := t.TempDir()
	download := filepath.Join(dir, "download")
	if err := os.WriteFile(download, tarball(t, file("tool", "tool")), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Unpack(ctx, download, "tar", "x.tar", dir); !errors.Is(err, context.Canceled) {
		t.Errorf("Unpack error = %v, want it canceled", err)
	}
}

// TestGetLimit: a body at the limit is read, and one a byte over it refused.
func TestGetLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("abcd")) }))
	defer srv.Close()
	if body, err := Get(t.Context(), srv.Client(), srv.URL, nil, 4); err != nil || string(body) != "abcd" {
		t.Fatalf("Get at the limit = %q, %v", body, err)
	}
	if _, err := Get(t.Context(), srv.Client(), srv.URL, nil, 3); err == nil || !strings.Contains(err.Error(), "over 3 bytes") {
		t.Fatalf("Get over the limit = %v, want it refused", err)
	}
}

// TestBoundedAtTheLimit: a reader whose end comes on a read of its own is
// read whole at exactly the limit, and refused a byte over it.
func TestBoundedAtTheLimit(t *testing.T) {
	for _, tt := range []struct {
		limit int64
		fails bool
	}{{4, false}, {3, true}} {
		got, err := io.ReadAll(&bounded{r: strings.NewReader("abcd"), limit: tt.limit, left: tt.limit})
		if (err != nil) != tt.fails || !tt.fails && string(got) != "abcd" {
			t.Fatalf("limit %d: read %q, %v; want a failure: %v", tt.limit, got, err, tt.fails)
		}
	}
}
