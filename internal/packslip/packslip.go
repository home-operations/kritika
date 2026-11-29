// Package packslip installs a tool from the packslip that its GitHub release
// carries (https://packslip.dev/release/v1): a statement, signed by a
// workflow of the tool's repository, of the release's files, the platform
// each is for, the commands in it and the digest its download must match.
// It reads a packslip as the specification's consumer rules have a consumer
// with nothing remembered of an earlier install read one. It runs nothing of
// packslip's or the tool's.
package packslip

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	spec "github.com/jdx/packslip/go"

	"github.com/home-operations/kritika/internal/install"
	"github.com/home-operations/kritika/internal/tuning"
)

// ErrUnsupported is a release the runner does not install: one with no
// packslip of the project, or whose packslip has no download that the runner
// can unpack and lay out for its platform.
var ErrUnsupported = errors.New("not installable")

// Source resolves the releases of GitHub projects.
type Source struct {
	// Client fetches the GitHub REST API's account of a release at APIURL,
	// with Token as its credential when set, and the release's packslips.
	Client *http.Client
	APIURL string
	Token  string
}

// Platform is what a release is resolved for: GOOS and GOARCH, and the C
// library on Linux, "glibc" or "musl", "" when it is not known.
type Platform struct {
	OS, Arch, LibC string
}

// Package is a project's release resolved for one platform: what to
// download, the checksum that its packslip signs for the download, and the
// commands it holds.
type Package struct {
	// Project is the project's name, Tag the release's tag and Version the
	// version that the packslip signs for it.
	Project, Tag, Version string
	install.Package
	// Sum and Size are the digest and the length in bytes that the packslip
	// signs for the download.
	Sum  install.Sum
	Size int64
	// Requires is what the packslip says the host must provide for the
	// commands to start, which the runner does not check. It is "" when the
	// packslip names nothing.
	Requires string
}

// formats are the formats of a download that the runner unpacks, the one it
// takes first of several leading.
var formats = []string{"tar.xz", "tar.zst", "tar.gz", "tgz", "tar.bz2", "tar", "zip", "xz", "zst", "gz", "bz2", install.FormatRaw}

// commandName is what a command's name can be: a file name, as PATH finds it.
var commandName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

// Resolve resolves the release of the project name that is tagged tag for
// host. name is github.com/<owner>/<repo>, with a path below them for one of
// several tools that a repository releases.
func (s *Source) Resolve(ctx context.Context, name, tag string, host Platform) (*Package, error) {
	fail := func(err error) (*Package, error) { return nil, fmt.Errorf("packslip: %s@%s: %w", name, tag, err) }
	p, err := parseProject(name)
	if err != nil {
		return fail(err)
	}
	version, ok := tagVersion(p, tag)
	if !ok {
		return fail(fmt.Errorf("%w: the tag names no version", ErrUnsupported))
	}
	assets, err := install.ReleaseAssets(ctx, s.Client, s.APIURL, s.Token, p.owner, p.repo, tag)
	if errors.Is(err, install.ErrNotFound) {
		return fail(fmt.Errorf("%s/%s has no release tagged %s", p.owner, p.repo, tag))
	}
	if err != nil {
		return fail(fmt.Errorf("release %s: %w", tag, err))
	}
	st, err := s.statement(ctx, p, tag, assets)
	if err != nil {
		return fail(err)
	}
	if st.Predicate.Version != version {
		return fail(fmt.Errorf("its packslip signs version %s, not the %s that the tag names", st.Predicate.Version, version))
	}
	// Two tags can name one version. A packslip that names the tag it was
	// built from is of that tag's release, not of another's it was copied to.
	if source := st.Predicate.Source; source != nil && source.Tag != "" && source.Tag != tag {
		return fail(fmt.Errorf("its packslip signs tag %s, not %s", source.Tag, tag))
	}
	a, err := selectArtifact(st.Predicate.Artifacts, hostOf(host), "", formats)
	if err != nil {
		return fail(fmt.Errorf("%w: %w for %s/%s", ErrUnsupported, err, host.OS, host.Arch))
	}
	pkg := &Package{Project: name, Tag: tag, Version: version, Size: a.Size, Requires: requires(a.Requires)}
	if pkg.Package, err = download(p, tag, a); err != nil {
		return fail(fmt.Errorf("%w: %w", ErrUnsupported, err))
	}
	i := slices.IndexFunc(st.Subject, func(s spec.Subject) bool { return s.Name == a.Name })
	pkg.Sum = install.Sum{Algorithm: install.SHA256, Hex: st.Subject[i].Digest.SHA256}
	return pkg, nil
}

// Install downloads p with client, makes sure that the download matches the
// size and the digest that the packslip signs for it, and unpacks it into
// dir, which must not exist. It returns where p's commands are, by name.
func (p *Package) Install(ctx context.Context, client *http.Client, dir string) (map[string]string, error) {
	commands, err := install.Install(ctx, client, p.Package, p.Sum, dir, func(_ []byte, file string) error {
		info, err := os.Stat(file)
		if err != nil {
			return err
		}
		if info.Size() != p.Size {
			return fmt.Errorf("the download is %d bytes, and its packslip signs %d", info.Size(), p.Size)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("packslip: %s: %w", p.Project, err)
	}
	return commands, nil
}

// statement is the verified packslip of p among assets, those of p's release
// tagged tag. A repository that releases several tools carries a packslip
// of each, and the signed statement says which is whose: not the file's
// name, which only says which to read first.
func (s *Source) statement(ctx context.Context, p project, tag string, assets []install.ReleaseAsset) (*spec.Statement, error) {
	var names []string
	for _, a := range assets {
		if strings.HasPrefix(a.Name, "packslip") && strings.HasSuffix(a.Name, ".sigstore.json") {
			names = append(names, a.Name)
		}
	}
	slices.Sort(names)
	if own := spec.BundleName(p.String(), p.repository()); slices.Contains(names, own) {
		names = slices.Insert(slices.DeleteFunc(names, func(n string) bool { return n == own }), 0, own)
	}
	var errs []error
	for _, name := range names {
		data, err := install.Get(ctx, s.Client, install.ReleaseURL(p.owner, p.repo, tag, name), nil, int64(tuning.Get().Aqua.MaxSignatureBytes))
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		st, err := verify(data, p)
		if err == nil {
			return st, nil
		}
		if !errors.Is(err, errOther) {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return nil, fmt.Errorf("%w: release %s has no packslip of the project", ErrUnsupported, tag)
}

// download is the download of a, an artifact of p's release tagged tag: at
// the URL that the packslip signs for it, else the release's asset of its
// name.
func download(p project, tag string, a *spec.Artifact) (install.Package, error) {
	pkg := install.Package{Asset: a.Name, URL: a.URL, Format: a.Format}
	if a.Name != path.Base(a.Name) || a.Name == "." || a.Name == ".." {
		return pkg, fmt.Errorf("its download %q is not a file name", a.Name)
	}
	if pkg.URL == "" {
		pkg.URL = install.ReleaseURL(p.owner, p.repo, tag, a.Name)
	} else if u, err := neturl.Parse(pkg.URL); err != nil || u.Scheme != "https" || u.Host == "" {
		return pkg, fmt.Errorf("its download's URL %s is not an https:// URL", pkg.URL)
	}
	for _, b := range a.Bin {
		// A zip made on Windows can name its entries with backslashes, which
		// the specification has a consumer read as slashes.
		src := path.Clean(strings.ReplaceAll(b.Path, `\`, "/"))
		switch {
		case !commandName.MatchString(b.Name):
			return pkg, fmt.Errorf("%q is not a command name", b.Name)
		case path.IsAbs(src) || src == ".." || strings.HasPrefix(src, "../"):
			return pkg, fmt.Errorf("command %s: %q is not a path within the download", b.Name, b.Path)
		}
		pkg.Files = append(pkg.Files, install.File{Name: b.Name, Src: src})
	}
	if len(pkg.Files) == 0 {
		return pkg, errors.New("its packslip names no command")
	}
	switch a.Format {
	case "xz", "zst", "gz", "bz2":
		// A compressed file alone unpacks under its name less its
		// extension, and the packslip names the command by the name less
		// the format's suffix, which a name can lack.
		pkg.Asset = pkg.Files[0].Src + "." + a.Format
	}
	return pkg, nil
}

// requires describes r, an artifact's host requirements, for the log.
func requires(r *spec.Requires) string {
	if r == nil {
		return ""
	}
	var parts []string
	if r.OSMin != "" {
		parts = append(parts, "OS "+r.OSMin)
	}
	if r.GlibcMin != "" {
		parts = append(parts, "glibc "+r.GlibcMin)
	}
	if r.Libs != nil {
		parts = append(parts, *r.Libs...)
	}
	for _, b := range r.Bin {
		parts = append(parts, strings.TrimSpace(b.Name+" "+b.Min))
	}
	return strings.Join(parts, ", ")
}
