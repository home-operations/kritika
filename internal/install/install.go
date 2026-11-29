// Package install is what installing a tool takes, whichever source names
// the tool: it downloads a release's file, makes sure that the download
// matches a checksum given apart from it, and unpacks it. It also holds
// Sigstore's trusted root, which a signature of a download is verified
// against. It runs nothing of the tool's.
package install

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/home-operations/kritika/internal/tuning"
)

var (
	// ErrDownload is a download that failed to fetch, or, with ErrChecksum,
	// did not match its checksum. That is what another way to fetch it can
	// get right.
	ErrDownload = errors.New("the download failed")
	// ErrChecksum is a download that does not match its checksum.
	ErrChecksum = errors.New("the download does not match its checksum")
	// ErrNotFound is a 404 from Get.
	ErrNotFound = errors.New("not found")
)

// The algorithms of a checksum that Install makes sure a download matches.
const (
	SHA256 = "sha256"
	SHA512 = "sha512"
)

// Sum is a checksum: its algorithm and value, in hex.
type Sum struct {
	Algorithm, Hex string
}

// Package is a download to install and the commands it holds.
type Package struct {
	// Asset is the download's file name, and URL where it is.
	Asset, URL string
	// Size is the download's length in bytes, 0 when its source gives none.
	Size int64
	// Format is how the download is packed: FormatRaw for the executable
	// itself, else one of the archive or compression formats Unpack reads.
	Format string
	// Files are the commands, each with its path in the unpacked download.
	Files []File
}

// File is one of a package's commands.
type File struct {
	// Name is the command.
	Name string
	// Src is its path in the unpacked download, slash-separated.
	Src string
}

// Install downloads p with client. Before it unpacks anything of p, it makes
// sure that the download matches sum and p's Size, and that check, when set,
// passes the download at file, whose SHA-256 is digest. It unpacks p into
// dir, which must not exist. The download and the unpacking are kept beside
// dir until the package is whole, so dir is the package or nothing. It
// returns where the package's commands are, by name.
func Install(
	ctx context.Context, client *http.Client, p Package, sum Sum, dir string, check func(digest []byte, file string) error,
) (map[string]string, error) {
	download, err := os.CreateTemp(filepath.Dir(dir), ".download-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(download.Name()) }()
	digest, err := fetch(ctx, client, p, sum, download)
	if cerr := download.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDownload, err)
	}
	if check != nil {
		if err := check(digest, download.Name()); err != nil {
			return nil, err
		}
	}
	staging, err := os.MkdirTemp(filepath.Dir(dir), ".unpack-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if err := Unpack(ctx, download.Name(), p.Format, p.Asset, staging); err != nil {
		return nil, fmt.Errorf("unpack %s: %w", p.Asset, err)
	}
	for _, f := range p.Files {
		if err := command(staging, f.Src); err != nil {
			return nil, fmt.Errorf("command %s: %w", f.Name, err)
		}
	}
	if err := os.Chmod(staging, 0o755); err != nil {
		return nil, err
	}
	if err := os.Rename(staging, dir); err != nil {
		return nil, err
	}
	commands := make(map[string]string, len(p.Files))
	for _, f := range p.Files {
		commands[f.Name] = filepath.Join(dir, filepath.FromSlash(f.Src))
	}
	return commands, nil
}

// ReleaseAsset is one of a GitHub release's assets.
type ReleaseAsset struct {
	Name string `json:"name"`
	// Digest is the digest GitHub keeps of the asset, as algorithm:hex. It is
	// "" for a release that predates GitHub keeping them.
	Digest string `json:"digest"`
}

// ReleaseAssets are the assets of the release of owner's repo tagged tag,
// as the GitHub REST API at apiURL lists them, with token as its credential
// when set. Its error is ErrNotFound for a release GitHub does not have.
func ReleaseAssets(ctx context.Context, client *http.Client, apiURL, token, owner, repo, tag string) ([]ReleaseAsset, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", strings.TrimSuffix(apiURL, "/"),
		neturl.PathEscape(owner), neturl.PathEscape(repo), neturl.PathEscape(tag))
	header := http.Header{"Accept": {tuning.GitHubAccept}}
	header.Set(tuning.GitHubAPIVersionHeader, tuning.GitHubAPIVersion)
	if token != "" {
		header.Set("Authorization", tuning.BearerPrefix+token)
	}
	body, err := Get(ctx, client, url, header, int64(tuning.Get().Aqua.MaxReleaseBytes))
	if err != nil {
		return nil, err
	}
	var release struct {
		Assets []ReleaseAsset `json:"assets"`
	}
	if err := json.Unmarshal(body, &release); err != nil {
		return nil, err
	}
	return release.Assets, nil
}

// ReleaseURL is where a GitHub release's asset downloads from, as aqua
// builds it: the tag as it reads, slashes included.
func ReleaseURL(owner, repo, tag, asset string) string {
	return fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/%s", owner, repo, tag, asset)
}

// Get is url's body, at most limit bytes of it, fetched with client.
func Get(ctx context.Context, client *http.Client, url string, header http.Header, limit int64) ([]byte, error) {
	resp, err := request(ctx, client, url, header)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%s: over %d bytes", url, limit)
	}
	return body, nil
}

// request GETs url with client and header. It fails on any status but 200.
func request(ctx context.Context, client *http.Client, url string, header http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	maps.Copy(req.Header, header)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%s: %w", url, ErrNotFound)
		}
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return resp, nil
}

// fetch writes p's download to w, at most tuning's Aqua.MaxDownloadBytes of
// it. It makes sure that the body matches sum and p's Size, and returns its
// SHA-256, which a signature is of.
func fetch(ctx context.Context, client *http.Client, p Package, sum Sum, w io.Writer) ([]byte, error) {
	h, err := hasher(sum.Algorithm)
	if err != nil {
		return nil, err
	}
	resp, err := request(ctx, client, p.URL, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	digest := sha256.New()
	limit := int64(tuning.Get().Aqua.MaxDownloadBytes)
	n, err := io.Copy(io.MultiWriter(w, h, digest), io.LimitReader(resp.Body, limit+1))
	switch {
	case err != nil:
		return nil, fmt.Errorf("%s: %w", p.URL, err)
	case n > limit:
		return nil, fmt.Errorf("%s: over %d bytes", p.URL, limit)
	case p.Size != 0 && n != p.Size:
		return nil, fmt.Errorf("%s: %w: %d bytes, want %d", p.URL, ErrChecksum, n, p.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum.Hex {
		return nil, fmt.Errorf("%s: %w: %s %s, want %s", p.URL, ErrChecksum, sum.Algorithm, got, sum.Hex)
	}
	return digest.Sum(nil), nil
}

func hasher(algorithm string) (hash.Hash, error) {
	switch algorithm {
	case SHA256:
		return sha256.New(), nil
	case SHA512:
		return sha512.New(), nil
	}
	return nil, fmt.Errorf("checksum algorithm %q is not one the runner checks", algorithm)
}

// command makes the command at src in root, the unpacked download,
// executable. The command is a regular file there, or a link that resolves to
// one within root. The link resolves the same way once root moves, since it
// leads nowhere out of root.
func command(root, src string) error {
	resolved, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(src)))
	if err != nil {
		return fmt.Errorf("%s is not in the download", src)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(realRoot, resolved); err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("%s leads out of the download", src)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a file", src)
	}
	return os.Chmod(resolved, info.Mode().Perm()|0o555)
}
