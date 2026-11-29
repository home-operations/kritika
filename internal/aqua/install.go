package aqua

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/aquaproj/aqua/v2/pkg/checksum"

	"github.com/home-operations/kritika/internal/install"
	"github.com/home-operations/kritika/internal/tuning"
)

// ErrNoChecksum is a download nothing apart from it gives a checksum for:
// neither its GitHub release nor a checksum file the registry names.
var ErrNoChecksum = errors.New("no checksum is published for the download")

// Installer installs resolved packages.
type Installer struct {
	// Client fetches what the checks of a download use. That is the GitHub
	// REST API's account of a release and its attestations at APIURL, with
	// Token as its credential when set. It is also a checksum file and a
	// signature.
	Client *http.Client
	APIURL string
	Token  string
	// Downloads fetches the download itself. nil takes Client.
	Downloads *http.Client
	// Logger, when set, logs the signature checks that ran and the signatures
	// passed over.
	Logger *slog.Logger
}

func (in *Installer) logger() *slog.Logger {
	if in.Logger == nil {
		return discard
	}
	return in.Logger
}

// Install downloads p. Before it unpacks anything of p, it makes sure that
// the download matches sum, its Checksum, and the signatures that the
// registry declares of it. It unpacks p into dir, which must not exist, and
// dir is the package or nothing. It returns where the package's commands
// are, by name.
func (in *Installer) Install(ctx context.Context, p *Package, sum install.Sum, dir string) (map[string]string, error) {
	client := in.Downloads
	if client == nil {
		client = in.Client
	}
	pkg := install.Package{Asset: p.Asset, URL: p.URL, Format: p.Format, Files: p.Files}
	commands, err := install.Install(ctx, client, pkg, sum, dir, func(digest []byte, file string) error {
		f := subject{name: p.Asset, sha256: digest, open: func() (io.ReadCloser, error) { return os.Open(file) }}
		return in.verify(ctx, p, p.assetSignatures(), f)
	})
	if err != nil {
		return nil, fmt.Errorf("aqua: %s: %w", p.Name, err)
	}
	return commands, nil
}

// Checksum is what p's download must match: the digest that GitHub keeps of a
// release's asset, else the one in the checksum file that the registry names.
// Looking the release up also makes sure that the version is one of its tags,
// which the registry cannot tell: it resolves any version. A release that
// GitHub says it does not have, or one without the asset, fails though a
// checksum file is named. One that keeps no digest, or that the Installer
// failed to ask GitHub about, leaves the file to stand in. A checksum file
// that the registry declares a signature of is read in place of the digest,
// as aqua reads it. Checksum makes sure that its signature is valid.
func (in *Installer) Checksum(ctx context.Context, p *Package) (install.Sum, error) {
	var released install.Sum
	var releaseErr error
	if p.Type == TypeGitHubRelease {
		sum, err := in.releaseDigest(ctx, p)
		if _, missing := errors.AsType[unreleased](err); missing || err != nil && p.ChecksumURL == "" {
			return install.Sum{}, fmt.Errorf("aqua: %s: %w", p.Name, err)
		}
		released, releaseErr = sum, err
	}
	if s := p.checksumSignatures(); p.ChecksumURL != "" && s.declared() {
		return in.checksumFile(ctx, p, s, nil)
	}
	switch {
	case released.Hex != "":
		return released, nil
	case p.ChecksumURL == "":
		return install.Sum{}, fmt.Errorf("aqua: %s: %w", p.Name, ErrNoChecksum)
	}
	return in.checksumFile(ctx, p, signatures{}, releaseErr)
}

// checksumFile is the checksum of p's download that its checksum file holds,
// once s, the signatures declared of the file, pass. releaseErr is why the
// release gave none, joined to the file's own failure.
func (in *Installer) checksumFile(ctx context.Context, p *Package, s signatures, releaseErr error) (install.Sum, error) {
	content, err := install.Get(ctx, in.Client, p.ChecksumURL, nil, int64(tuning.Get().Aqua.MaxChecksumFileBytes))
	if err != nil {
		return install.Sum{}, fmt.Errorf("aqua: %s: checksum file: %w", p.Name, errors.Join(err, releaseErr))
	}
	digest := sha256.Sum256(content)
	f := subject{name: path.Base(p.ChecksumURL), sha256: digest[:], open: func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(content)), nil
	}}
	if err := in.verify(ctx, p, s, f); err != nil {
		return install.Sum{}, fmt.Errorf("aqua: %s: %w", p.Name, err)
	}
	hexSum, err := checksum.GetChecksum(discard, p.Asset, string(content), p.checksum)
	if err != nil {
		return install.Sum{}, fmt.Errorf("aqua: %s: checksum file %s: %w", p.Name, p.ChecksumURL, err)
	}
	return install.Sum{Algorithm: p.ChecksumAlgorithm, Hex: strings.ToLower(hexSum)}, nil
}

// releaseDigest is the digest GitHub keeps of p's asset, with no Hex when
// the release predates GitHub keeping them.
func (in *Installer) releaseDigest(ctx context.Context, p *Package) (install.Sum, error) {
	assets, err := install.ReleaseAssets(ctx, in.Client, in.APIURL, in.Token, p.Owner, p.Repo, p.Version)
	if errors.Is(err, install.ErrNotFound) {
		return install.Sum{}, unreleased(fmt.Sprintf("%s/%s has no release tagged %s", p.Owner, p.Repo, p.Version))
	}
	if err != nil {
		return install.Sum{}, fmt.Errorf("release %s: %w", p.Version, err)
	}
	for _, a := range assets {
		if a.Name != p.Asset {
			continue
		}
		if algorithm, value, ok := strings.Cut(a.Digest, ":"); ok && algorithm == install.SHA256 && value != "" {
			return install.Sum{Algorithm: algorithm, Hex: strings.ToLower(value)}, nil
		}
		return install.Sum{}, nil
	}
	return install.Sum{}, unreleased(fmt.Sprintf("release %s of %s/%s has no asset %s", p.Version, p.Owner, p.Repo, p.Asset))
}

// unreleased is a version GitHub has no release of, or a release without
// the asset: GitHub's word on it, which no checksum file overrules.
type unreleased string

func (e unreleased) Error() string { return string(e) }
