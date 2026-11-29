package packslip

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	spec "github.com/jdx/packslip/go"

	"github.com/home-operations/kritika/internal/install"
)

// flate is the project whose release v0.8.1 the fixture is the packslip of.
const (
	flate       = "github.com/home-operations/flate"
	flateTag    = "v0.8.1"
	flateBundle = "flate-v0.8.1.sigstore.json"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// conformance reads into cases the cases of one of the specification's
// conformance vectors (github.com/jdx/packslip, tests/conformance).
func conformance(t *testing.T, name string, cases any) {
	t.Helper()
	var file struct {
		Cases json.RawMessage `json:"cases"`
	}
	if err := json.Unmarshal(fixture(t, filepath.Join("conformance", name)), &file); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(file.Cases, cases); err != nil {
		t.Fatal(err)
	}
}

func TestTagVersionConformance(t *testing.T) {
	var cases []struct {
		Name, Tag, Project string
		Expect             *string
	}
	conformance(t, "tag-versions.json", &cases)
	if len(cases) == 0 {
		t.Fatal("no cases")
	}
	for _, tt := range cases {
		t.Run(tt.Name, func(t *testing.T) {
			p, err := parseProject(tt.Project)
			if err != nil {
				t.Fatal(err)
			}
			got, ok := tagVersion(p, tt.Tag)
			if want := tt.Expect; ok != (want != nil) || ok && got != *want {
				t.Errorf("tagVersion(%s, %s) = %q, %v; want %v", tt.Project, tt.Tag, got, ok, want)
			}
		})
	}
}

func TestSelectArtifactConformance(t *testing.T) {
	var cases []struct {
		Name string
		Host struct {
			OS, Arch, Libc string
		}
		Variant   string
		Formats   []string
		Artifacts []spec.Artifact
		Expect    struct {
			Artifact, Error string
		}
	}
	conformance(t, "artifact-selection.json", &cases)
	if len(cases) == 0 {
		t.Fatal("no cases")
	}
	refusals := map[string]error{"no-match": errNoMatch, "ambiguous": errAmbiguous}
	for _, tt := range cases {
		t.Run(tt.Name, func(t *testing.T) {
			a, err := selectArtifact(tt.Artifacts, host{os: tt.Host.OS, arch: tt.Host.Arch, libc: tt.Host.Libc}, tt.Variant, tt.Formats)
			if want := refusals[tt.Expect.Error]; want != nil || err != nil {
				if !errors.Is(err, want) || want == nil {
					t.Errorf("selectArtifact error = %v, want %v", err, want)
				}
				return
			}
			if a.Name != tt.Expect.Artifact {
				t.Errorf("selectArtifact = %s, want %s", a.Name, tt.Expect.Artifact)
			}
		})
	}
}

func TestFormatsUnpack(t *testing.T) {
	for _, f := range formats {
		if !install.Unpackable(f) {
			t.Errorf("format %s is offered, and the runner does not unpack it", f)
		}
	}
}

// tampered is the bundle b with its statement's version changed, which its
// signature is then not of.
func tampered(t *testing.T, b []byte) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	envelope := m["dsseEnvelope"].(map[string]any)
	var payload []byte
	if err := json.Unmarshal([]byte(`"`+envelope["payload"].(string)+`"`), &payload); err != nil {
		t.Fatal(err)
	}
	envelope["payload"] = []byte(strings.Replace(string(payload), `"version":"0.8.1"`, `"version":"0.8.2"`, 1))
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestVerify(t *testing.T) {
	bundle := fixture(t, flateBundle)
	for _, tt := range []struct {
		name    string
		project string
		data    []byte
		want    error
	}{
		{"the project's packslip", flate, bundle, nil},
		{"the repository in another letter case", "github.com/Home-Operations/Flate", bundle, nil},
		{"another repository", "github.com/home-operations/kritika", bundle, ErrSignature},
		{"another tool of the repository", flate + "/cli", bundle, errOther},
		{"a statement changed after it was signed", flate, tampered(t, bundle), ErrSignature},
		{"no bundle", flate, []byte(`{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json"}`), ErrSignature},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, err := parseProject(tt.project)
			if err != nil {
				t.Fatal(err)
			}
			st, err := verify(tt.data, p)
			if !errors.Is(err, tt.want) || (err == nil) != (tt.want == nil) {
				t.Fatalf("verify error = %v, want %v", err, tt.want)
			}
			if err == nil && st.Predicate.Version != "0.8.1" {
				t.Errorf("version = %s", st.Predicate.Version)
			}
		})
	}
}

// redirectTo sends every request to the test server at the URL it is, by
// the request's path alone.
type redirectTo string

func (r redirectTo) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = "http", strings.TrimPrefix(string(r), "http://")
	return http.DefaultTransport.RoundTrip(req)
}

// forge serves files by path, where a release and the GitHub API have them,
// and counts the requests for each.
func forge(t *testing.T, files map[string][]byte) (*Source, map[string]int) {
	t.Helper()
	requests := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests[r.URL.Path]++
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return &Source{Client: &http.Client{Transport: redirectTo(srv.URL)}, APIURL: srv.URL}, requests
}

func assets(names ...string) []byte {
	list := make([]map[string]string, 0, len(names))
	for _, n := range names {
		list = append(list, map[string]string{"name": n})
	}
	b, _ := json.Marshal(map[string]any{"assets": list})
	return b
}

func TestResolve(t *testing.T) {
	const downloads = "/home-operations/flate/releases/download/"
	bundle := fixture(t, flateBundle)
	src, requests := forge(t, map[string][]byte{
		"/repos/home-operations/flate/releases/tags/v0.8.1":           assets("flate_0.8.1_linux_amd64.tar.gz", "packslip.cli.sigstore.json", "packslip.sigstore.json"),
		downloads + "v0.8.1/packslip.sigstore.json":                   bundle,
		downloads + "v0.8.1/packslip.cli.sigstore.json":               []byte("not read"),
		"/repos/home-operations/flate/releases/tags/v0.8.0":           assets("packslip.sigstore.json"),
		downloads + "v0.8.0/packslip.sigstore.json":                   bundle,
		"/repos/home-operations/flate/releases/tags/v0.7.0":           assets("flate_0.7.0_linux_amd64.tar.gz"),
		"/repos/home-operations/flate/releases/tags/0.8.1":            assets("packslip.gone.sigstore.json", "packslip.moved.sigstore.json"),
		downloads + "0.8.1/packslip.moved.sigstore.json":              bundle,
		"/repos/home-operations/flate/releases/tags/v0.6.0":           assets("packslip.gone.sigstore.json"),
		"/repos/acme/flate/releases/tags/v0.8.1":                      assets("packslip.sigstore.json"),
		"/acme/flate/releases/download/v0.8.1/packslip.sigstore.json": bundle,
	})
	linux := Platform{OS: "linux", Arch: "amd64", LibC: "glibc"}

	t.Run("the platform's download", func(t *testing.T) {
		for platform, asset := range map[Platform]string{
			linux: "flate_0.8.1_linux_amd64.tar.gz",
			{OS: "linux", Arch: "arm64", LibC: "musl"}: "flate_0.8.1_linux_arm64.tar.gz",
			{OS: "darwin", Arch: "arm64"}:              "flate_0.8.1_darwin_arm64.tar.gz",
		} {
			pkg, err := src.Resolve(t.Context(), flate, flateTag, platform)
			if err != nil {
				t.Fatal(err)
			}
			want := install.Package{
				Asset: asset, URL: "https://github.com" + downloads + "v0.8.1/" + asset, Format: "tar.gz",
				Files: []install.File{{Name: "flate", Src: "flate"}},
			}
			if !reflect.DeepEqual(pkg.Package, want) || pkg.Version != "0.8.1" || pkg.Sum.Algorithm != install.SHA256 || len(pkg.Sum.Hex) != 64 {
				t.Errorf("%v: resolved %+v, version %s, sum %v", platform, pkg.Package, pkg.Version, pkg.Sum)
			}
		}
		const digest = "734e330e3c6c3ac3ac787b621047fc48897e90a1d6f8a0a14d7cb2941988b49e"
		if pkg, err := src.Resolve(t.Context(), flate, flateTag, linux); err != nil || pkg.Size != 28701243 || pkg.Sum.Hex != digest {
			t.Errorf("the download the packslip signs = %+v, %v", pkg, err)
		}
		if n := requests[downloads+"v0.8.1/packslip.cli.sigstore.json"]; n != 0 {
			t.Errorf("another tool's packslip was read %d times, though the project's own is named first", n)
		}
	})

	// A packslip that cannot be fetched does not hide the project's own
	// under another name.
	t.Run("past a packslip that is gone", func(t *testing.T) {
		src, _ := forge(t, map[string][]byte{
			"/repos/home-operations/flate/releases/tags/v0.8.1": assets("packslip.gone.sigstore.json", "packslip.moved.sigstore.json"),
			downloads + "v0.8.1/packslip.moved.sigstore.json":   bundle,
		})
		if pkg, err := src.Resolve(t.Context(), flate, flateTag, linux); err != nil || pkg.Version != "0.8.1" {
			t.Errorf("a release whose first packslip is gone resolved %+v, %v", pkg, err)
		}
	})

	for _, tt := range []struct {
		name, project, tag string
		platform           Platform
		want               error
		says               string
	}{
		{"a tag of another version", flate, "v0.8.0", linux, nil, "signs version 0.8.1, not the 0.8.0"},
		{"another tag of the same version", flate, "0.8.1", linux, nil, "signs tag v0.8.1, not 0.8.1"},
		{"a release without a packslip", flate, "v0.7.0", linux, ErrUnsupported, "has no packslip"},
		{"a release whose packslip cannot be fetched", flate, "v0.6.0", linux, install.ErrNotFound, "packslip.gone.sigstore.json"},
		{"no release", flate, "v9.9.9", linux, nil, "has no release tagged v9.9.9"},
		{"a tag that names no version", flate, "nightly-1", linux, ErrUnsupported, "names no version"},
		{"a platform it has no download for", flate, flateTag, Platform{OS: "freebsd", Arch: "amd64"}, ErrUnsupported, "freebsd/amd64"},
		{"another repository's packslip", "github.com/acme/flate", flateTag, linux, ErrSignature, "not https://github.com/acme/flate"},
		{"a project off GitHub", "gitlab.com/acme/flate", flateTag, linux, ErrUnsupported, "only a project on GitHub"},
		{"a project with no repository", "github.com/acme", flateTag, linux, ErrUnsupported, "only a project on GitHub"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := src.Resolve(t.Context(), tt.project, tt.tag, tt.platform)
			if err == nil || !strings.Contains(err.Error(), tt.says) || tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("Resolve error = %v, want %v saying %q", err, tt.want, tt.says)
			}
		})
	}
}

func TestDownload(t *testing.T) {
	p := project{owner: "acme", repo: "tool"}
	for _, tt := range []struct {
		name     string
		artifact spec.Artifact
		want     install.Package
		says     string
	}{
		{
			name:     "a release's asset",
			artifact: spec.Artifact{Name: "tool.tar.gz", Format: "tar.gz", Bin: []spec.Bin{spec.NewBin("tool-1/bin/tool")}},
			want: install.Package{
				Asset: "tool.tar.gz", URL: "https://github.com/acme/tool/releases/download/v1/tool.tar.gz", Format: "tar.gz",
				Files: []install.File{{Name: "tool", Src: "tool-1/bin/tool"}},
			},
		},
		{
			name: "a URL, a command under another name and a zip made on Windows",
			artifact: spec.Artifact{
				Name: "tool.zip", Format: "zip", URL: "https://dl.example.com/tool.zip",
				Bin: []spec.Bin{spec.NamedBin(`tool-1\bin\tool-x64`, "tool"), spec.NamedBin("tool-1/bin/tool-x64", "t")},
			},
			want: install.Package{
				Asset: "tool.zip", URL: "https://dl.example.com/tool.zip", Format: "zip",
				Files: []install.File{{Name: "tool", Src: "tool-1/bin/tool-x64"}, {Name: "t", Src: "tool-1/bin/tool-x64"}},
			},
		},
		{
			name:     "the executable itself",
			artifact: spec.Artifact{Name: "tool-linux", Format: "raw", Bin: []spec.Bin{spec.NamedBin("tool-linux", "tool")}},
			want: install.Package{
				Asset: "tool-linux", URL: "https://github.com/acme/tool/releases/download/v1/tool-linux", Format: "raw",
				Files: []install.File{{Name: "tool", Src: "tool-linux"}},
			},
		},
		{
			name:     "a compressed executable whose name lacks the format's suffix",
			artifact: spec.Artifact{Name: "tool-1.2.3", Format: "gz", Bin: []spec.Bin{spec.NamedBin("tool-1.2.3", "tool")}},
			want: install.Package{
				Asset: "tool-1.2.3.gz", URL: "https://github.com/acme/tool/releases/download/v1/tool-1.2.3", Format: "gz",
				Files: []install.File{{Name: "tool", Src: "tool-1.2.3"}},
			},
		},
		{name: "no command", artifact: spec.Artifact{Name: "tool.tar.gz", Format: "tar.gz"}, says: "names no command"},
		{
			name:     "a command out of the download",
			artifact: spec.Artifact{Name: "tool.tar.gz", Format: "tar.gz", Bin: []spec.Bin{spec.NamedBin("../tool", "tool")}},
			says:     "not a path within",
		},
		{
			name:     "a command that is no file name",
			artifact: spec.Artifact{Name: "tool.tar.gz", Format: "tar.gz", Bin: []spec.Bin{spec.NamedBin("tool", "-rf")}},
			says:     "not a command name",
		},
		{
			name:     "a URL that is not https",
			artifact: spec.Artifact{Name: "tool.tar.gz", Format: "tar.gz", URL: "http://dl.example.com/tool.tar.gz", Bin: []spec.Bin{spec.NewBin("tool")}},
			says:     "not an https:// URL",
		},
		{
			name:     "a download that is no file name",
			artifact: spec.Artifact{Name: "dist/tool.tar.gz", Format: "tar.gz", Bin: []spec.Bin{spec.NewBin("tool")}},
			says:     "not a file name",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := download(p, "v1", &tt.artifact)
			if tt.says != "" {
				if err == nil || !strings.Contains(err.Error(), tt.says) {
					t.Errorf("download error = %v, want it to say %q", err, tt.says)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("download = %+v, %v\nwant %+v", got, err, tt.want)
			}
		})
	}
}

func TestInstall(t *testing.T) {
	body := []byte("#!/bin/sh\n")
	digest := sha256.Sum256(body)
	src, _ := forge(t, map[string][]byte{"/acme/tool/releases/download/v1/tool-linux": body})
	pkg := func(size int64) *Package {
		return &Package{
			Project: "github.com/acme/tool",
			Asset:   "tool-linux", URL: "https://github.com/acme/tool/releases/download/v1/tool-linux", Format: install.FormatRaw, Size: size,
			Files: []install.File{{Name: "tool", Src: "tool-linux"}},
			Sum:   install.Sum{Algorithm: install.SHA256, Hex: hex.EncodeToString(digest[:])},
		}
	}
	dir := filepath.Join(t.TempDir(), "tool")
	commands, err := pkg(int64(len(body))).Install(t.Context(), src.Client, dir)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(commands["tool"]); err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Errorf("tool = %v, %v, want it executable", info, err)
	}
	// A size that the packslip signs is held to, 0 too: a statement that
	// leaves the size out signs none that a download can match.
	for _, size := range []int64{int64(len(body)) + 1, 0} {
		other := filepath.Join(t.TempDir(), "tool")
		_, err = pkg(size).Install(t.Context(), src.Client, other)
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("packslip: github.com/acme/tool: the download is %d bytes, and its packslip signs %d", len(body), size)) {
			t.Errorf("Install of a download signed as %d bytes = %v, want it refused", size, err)
		}
		if _, err := os.Stat(other); err == nil {
			t.Errorf("a download signed as %d bytes was installed", size)
		}
	}
}

func TestRequires(t *testing.T) {
	libs := []string{"libssl.so.3"}
	got := requires(&spec.Requires{GlibcMin: "2.31", Libs: &libs, Bin: []spec.RequiredBin{{Name: "git", Min: "2.40"}, {Name: "ssh"}}})
	if want := "glibc 2.31, libssl.so.3, git 2.40, ssh"; got != want || requires(nil) != "" {
		t.Errorf("requires = %q, want %q", got, want)
	}
}
