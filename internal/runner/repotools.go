package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/home-operations/kritika/internal/aqua"
	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/install"
	"github.com/home-operations/kritika/internal/packslip"
	"github.com/home-operations/kritika/internal/repoconfig"
	"github.com/home-operations/kritika/internal/runspec"
	"github.com/home-operations/kritika/internal/tuning"
)

// fetchRegistry fetches the aqua registry the run's gateway keeps,
// resolvePackslip resolves a project's release by its packslip, and githubAPI
// is where the GitHub REST API is. Variables for the tests.
var (
	fetchRegistry = func(ctx context.Context, gatewayURL, gatewayToken string) (*aqua.Registry, error) {
		return aqua.FetchRegistry(ctx, http.DefaultClient, strings.TrimSuffix(gatewayURL, "/")+runspec.AquaRegistryPath,
			http.Header{"Authorization": {tuning.BearerPrefix + gatewayToken}})
	}
	resolvePackslip = func(ctx context.Context, s *packslip.Source, project, tag string, host packslip.Platform) (*packslip.Package, error) {
		return s.Resolve(ctx, project, tag, host)
	}
	githubAPI = tuning.GitHubAPIURL
)

// repoTool is one of the repository's tools, resolved for the runner's
// platform by the source that its name leads with.
type repoTool struct {
	// name is the tool as .kritika.yaml declares it, version the release
	// it is resolved at and asset its download's file name.
	name, version, asset string
	// checksum is what the download must match, and install installs the
	// tool into dir once the download, fetched with downloads, matches it.
	checksum func(ctx context.Context) (install.Sum, error)
	install  func(ctx context.Context, downloads *http.Client, sum install.Sum, dir string) (map[string]string, error)
	// dir is where it installs, and commands where its commands are once
	// it has.
	dir      string
	commands map[string]string
}

// repoTools are the repository's tools and the commands they offer, each
// tool installed on the first call that needs it. Everything an install
// writes lives under the run's HOME, which the runner keeps read-only
// between its own installs. So a command cannot replace an installed
// binary. An installed command is linked from bin, which leads the
// commands' PATH, so one tool can run another's command.
type repoTools struct {
	home, bin string
	installer *aqua.Installer
	// cache reaches the gateway's plain HTTP proxy, which a checked
	// download goes through first, nil when the gateway keeps none: one
	// transport each download's digest is named over, so their connections
	// are reused rather than left open. direct fetches around it, the
	// checksums always.
	cache     http.RoundTripper
	direct    *http.Client
	byCommand map[string]*repoTool
	logger    *slog.Logger
	// locked says home is read-only, as it is once the run tool is built.
	// writable says that unlocked has it writable for the while. broken is
	// why it failed to become read-only again, after which no command runs.
	locked, writable bool
	broken           error
}

// download is one way to fetch a tool's download, and what the log says
// of a retry that takes it.
type download struct {
	client *http.Client
	note   string
}

// newRepoTools resolves tools, the repository's, to install under home: an
// aqua registry package in the registry that the run's gateway at gatewayURL
// keeps, read with the run's gatewayToken, and a project by the packslip
// that its release carries. A registry that cannot be read leaves its
// packages not offered, and the projects resolve all the same. env is the
// commands' environment, through whose
// proxy, the gateway, a tool's download reaches its host. cacheLocked says
// the gateway keeps a checked download, which a tool's then goes through
// first. credentialed names the commands that run with one of the run's
// credentials, which a repository's tool cannot offer. token is the run's
// GitHub token, for the GitHub API's account of a release, "" off GitHub.
// notes say what was not offered and why, for the review's summary.
func newRepoTools(
	ctx context.Context, tools repoconfig.Tools, gatewayURL, gatewayToken, home string, env []string, cacheLocked bool,
	credentialed []string, token string, logger *slog.Logger,
) (r *repoTools, notes []string, err error) {
	r = &repoTools{
		home: home, bin: filepath.Join(home, "tools", "bin"), byCommand: map[string]*repoTool{}, logger: logger,
		direct: proxiedClient(envValue(env, httpsProxyEnv)),
	}
	if plain := envValue(env, "HTTP_PROXY"); cacheLocked && plain != "" {
		r.cache = proxiedClient(plain).Transport
	}
	r.installer = &aqua.Installer{Client: r.direct, APIURL: githubAPI, Token: token, Logger: logger}
	names := slices.Sorted(maps.Keys(tools))
	var registry *aqua.Registry
	var registryErr error
	if slices.ContainsFunc(names, func(name string) bool { return strings.HasPrefix(name, repoconfig.AquaPrefix) }) {
		registry, registryErr = within(ctx, func(ctx context.Context) (*aqua.Registry, error) {
			return fetchRegistry(ctx, gatewayURL, gatewayToken)
		})
	}
	slips := r.packslips(ctx, tools, names)
	for i, name := range names {
		t := &repoTool{name: name, version: tools[name], dir: filepath.Join(home, "tools", strconv.Itoa(i))}
		var files []install.File
		switch {
		case strings.HasPrefix(name, repoconfig.PackslipPrefix):
			files, err = r.packslip(t, slips[i])
		case registryErr != nil:
			err = registryErr
		default:
			files, err = r.aqua(t, registry)
		}
		switch {
		case errors.Is(err, aqua.ErrNotFound):
			notes = append(notes, fmt.Sprintf("tools: %s not offered: it is not in the aqua registry", name))
			continue
		case err != nil:
			notes = append(notes, fmt.Sprintf("tools: %s not offered: %v", name, err))
			continue
		}
		for _, f := range files {
			switch other := r.byCommand[f.Name]; {
			case other != nil:
				notes = append(notes, fmt.Sprintf("tools: %s does not offer %s: %s offers it already", name, f.Name, other.name))
			case slices.Contains(credentialed, f.Name):
				notes = append(notes, fmt.Sprintf("tools: %s does not offer %s: it carries one of the run's credentials, "+
					"so only the image provides it", name, f.Name))
			default:
				r.byCommand[f.Name] = t
			}
		}
	}
	if len(r.byCommand) == 0 {
		return nil, notes, nil
	}
	if err := os.MkdirAll(r.bin, 0o755); err != nil {
		return nil, notes, fmt.Errorf("runner: tools: %w", err)
	}
	return r, notes, nil
}

// aqua resolves t in registry, and returns its commands.
func (r *repoTools) aqua(t *repoTool, registry *aqua.Registry) ([]install.File, error) {
	platform := aqua.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH, LibC: libc()}
	pkg, err := registry.Resolve(strings.TrimPrefix(t.name, repoconfig.AquaPrefix), t.version, platform)
	if err != nil {
		return nil, err
	}
	t.asset = pkg.Asset
	t.checksum = func(ctx context.Context) (install.Sum, error) { return r.installer.Checksum(ctx, pkg) }
	t.install = func(ctx context.Context, downloads *http.Client, sum install.Sum, dir string) (map[string]string, error) {
		in := *r.installer
		in.Downloads = downloads
		return in.Install(ctx, pkg, sum, dir)
	}
	return pkg.Files, nil
}

// slip is a project's release as its packslip resolves it, or why it does
// not.
type slip struct {
	pkg *packslip.Package
	err error
}

// How projects' releases are looked up: packslipLookups at once, each with
// one part in packslipWaves of Runner.InstallTimeout from when it starts.
const (
	packslipLookups = 8
	packslipWaves   = 8
)

// packslips resolves each tool of names that a packslip describes, the
// release of its project that its version tags, and returns them as names
// has them. That takes the GitHub API's account of the release and the
// packslip itself: a tool's commands are in no registry, only in what its
// release signs.
//
// All the lookups share one Runner.InstallTimeout, so releases that stall
// hold the review's start up once, not once each. They run packslipLookups
// at a time, which bounds what a long list of tools asks of the gateway and
// keeps in memory at once. Each has its own, shorter time from when it
// starts. So lookups that stall give their places up while those that wait
// behind them still have time.
func (r *repoTools) packslips(ctx context.Context, tools repoconfig.Tools, names []string) []slip {
	timeout := tuning.Get().Runner.InstallTimeout
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	source := &packslip.Source{Client: r.direct, APIURL: r.installer.APIURL, Token: r.installer.Token}
	platform := packslip.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH, LibC: libc()}
	slips := make([]slip, len(names))
	var g errgroup.Group
	g.SetLimit(packslipLookups)
	for i, name := range names {
		project, ok := strings.CutPrefix(name, repoconfig.PackslipPrefix)
		if !ok {
			continue
		}
		g.Go(func() error {
			ctx, cancel := context.WithTimeout(ctx, timeout/packslipWaves)
			defer cancel()
			slips[i].pkg, slips[i].err = resolvePackslip(ctx, source, project, tools[name], platform)
			return nil
		})
	}
	// A lookup's failure is its own tool's, kept in its slip.
	_ = g.Wait()
	return slips
}

// packslip is t as s, its project's release, resolved, and returns its
// commands.
func (r *repoTools) packslip(t *repoTool, s slip) ([]install.File, error) {
	pkg, err := s.pkg, s.err
	if err != nil {
		return nil, err
	}
	if pkg.Requires != "" {
		r.logger.Warn("tool offered without a check of what its packslip requires of the host", "tool", t.name, "version", t.version,
			"requires", pkg.Requires)
	}
	t.asset = pkg.Asset
	t.checksum = func(context.Context) (install.Sum, error) { return pkg.Sum, nil }
	t.install = func(ctx context.Context, downloads *http.Client, _ install.Sum, dir string) (map[string]string, error) {
		return pkg.Install(ctx, downloads, dir)
	}
	return pkg.Files, nil
}

// libc is the C library of the runner's image as aqua names it: musl
// where its loader is, else glibc.
func libc() string {
	if m, _ := filepath.Glob("/lib/ld-musl-*.so.1"); len(m) > 0 {
		return "musl"
	}
	return "glibc"
}

// envValue is the value of name in env, under either spelling.
func envValue(env []string, name string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, name) && v != "" {
			return v
		}
	}
	return ""
}

// proxiedClient is a client whose requests go through proxy, when set.
func proxiedClient(proxy string) *http.Client {
	t := &http.Transport{ForceAttemptHTTP2: true}
	if u, err := url.Parse(proxy); err == nil && proxy != "" {
		t.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: t}
}

// cachedClient is a client for a download with sum that goes through the
// gateway's cache over proxy, the transport to it. For a URL that plainHTTP
// rewrites, the download goes as the plain HTTP request that the gateway
// upgrades. That request names sum as the digest that the cache keeps the
// download by. For any other URL, it goes as is.
func cachedClient(proxy http.RoundTripper, sum install.Sum) *http.Client {
	return &http.Client{Transport: digestNaming{proxy, sum.Algorithm + ":" + sum.Hex}}
}

// digestNaming sends each request that plainHTTP rewrites as that plain HTTP
// request, and names digest.
type digestNaming struct {
	base   http.RoundTripper
	digest string
}

func (rt digestNaming) RoundTrip(req *http.Request) (*http.Response, error) {
	if u := plainHTTP(req.URL); u != req.URL {
		req = req.Clone(req.Context())
		req.URL, req.Host = u, u.Host
		req.Header.Set(runspec.DigestHeader, rt.digest)
	}
	return rt.base.RoundTrip(req)
}

// keptOutHosts are hosts whose downloads the gateway's cache does not
// keep: the GitHub API, which a request with the run's token reaches.
var keptOutHosts = []string{configfile.GitHubAPIHost}

// plainHTTP is u as the plain HTTP request the gateway upgrades, so it can
// keep what it fetches: an https:// URL on the default port, with no
// credentials or query, to a host not kept out. Any other URL is u.
func plainHTTP(u *url.URL) *url.URL {
	host := strings.ToLower(u.Hostname())
	if u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Port() != "" && u.Port() != tuning.HTTPSPort ||
		host == "" || strings.Contains(host, ":") || strings.HasSuffix(host, ".") || slices.Contains(keptOutHosts, host) {
		return u
	}
	plain := *u
	plain.Scheme, plain.Host = "http", u.Hostname()
	return &plain
}

// offered are the commands the tools provide. The map's values are
// empty: the binaries are resolved per call.
func (r *repoTools) offered() map[string]string {
	out := make(map[string]string, len(r.byCommand))
	for c := range r.byCommand {
		out[c] = ""
	}
	return out
}

// pending reports whether an offered tool is still to install.
func (r *repoTools) pending() bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(r.byCommand)), func(t *repoTool) bool { return t.commands == nil })
}

// withPath is env with bin leading its PATH.
func (r *repoTools) withPath(env []string) []string {
	out := slices.Clone(env)
	for i, kv := range out {
		if path, ok := strings.CutPrefix(kv, "PATH="); ok {
			out[i] = "PATH=" + r.bin + string(os.PathListSeparator) + path
		}
	}
	return out
}

// resolveWith resolves a command that one of the tools offers as its link
// in bin. It installs the tool first when it is not yet installed. It
// resolves any other command as the binary that onPath names for it. Each
// runs with env. It resolves none once home was not made read-only again.
// Its error is for the agent.
func (r *repoTools) resolveWith(onPath map[string]string, env []string) func(context.Context, string) (string, []string, error) {
	return func(ctx context.Context, command string) (string, []string, error) {
		if r.broken != nil {
			return "", nil, fmt.Errorf("commands are not run: %w", r.broken)
		}
		t := r.byCommand[command]
		if t == nil {
			return onPath[command], env, nil
		}
		if t.commands == nil {
			if err := r.unlocked(ctx, func() error { return r.install(ctx, t) }); err != nil {
				return "", nil, err
			}
		}
		return filepath.Join(r.bin, command), env, nil
	}
}

// install installs t and links the commands it offers from bin. The runner
// makes sure that the download matches a checksum that came apart from it,
// around the cache: the one an aqua registry package's release publishes, or
// the one a packslip signs. The download first comes through the gateway's cache,
// while the gateway keeps checked downloads. If that fails, it comes around
// the cache, in case the gateway's own fetch is what the origin refuses. The
// lookup and each attempt have Runner.InstallTimeout of their own, so one that
// stalls leaves the next its time.
//
// Whatever an earlier call left of t's directory goes first. A tool whose
// commands did not all link is removed again, links and all, so the next call
// installs it anew. A tool that is installed is linked even if ctx ended
// meanwhile.
func (r *repoTools) install(ctx context.Context, t *repoTool) error {
	started := time.Now()
	if err := os.RemoveAll(t.dir); err != nil {
		return fmt.Errorf("%s could not be installed: %w", t.name, err)
	}
	sum, err := within(ctx, t.checksum)
	var downloads []download
	if r.cache != nil {
		downloads = append(downloads, download{cachedClient(r.cache, sum), ""})
	}
	downloads = append(downloads, download{r.direct, "installing it without the cache"})
	var commands map[string]string
	attempt := 0
	for ; err == nil; attempt++ {
		commands, err = within(ctx, func(ctx context.Context) (map[string]string, error) {
			return t.install(ctx, downloads[attempt].client, sum, t.dir)
		})
		if err == nil || attempt == len(downloads)-1 || !errors.Is(err, install.ErrDownload) || ctx.Err() != nil {
			break
		}
		r.logger.Warn("tool not installed from the gateway's cache, "+downloads[attempt+1].note,
			"tool", t.name, "version", t.version, "error", err)
		err = nil
	}
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, context.DeadlineExceeded):
		r.logger.Warn("tool not installed", "tool", t.name, "version", t.version, "error", err)
		return fmt.Errorf("%s could not be installed: stopped after %s", t.name, tuning.Get().Runner.InstallTimeout)
	default:
		r.logger.Warn("tool not installed", "tool", t.name, "version", t.version, "error", err)
		return fmt.Errorf("%s could not be installed: %w", t.name, err)
	}
	if err := r.link(t, commands); err != nil {
		r.logger.Warn("tool not installed: its commands could not be linked", "tool", t.name, "version", t.version, "error", err)
		return fmt.Errorf("%s could not be installed: %w", t.name, err)
	}
	t.commands = commands
	r.logger.Info("tool installed", "tool", t.name, "version", t.version, "asset", t.asset,
		"gateway_cache", r.cache != nil && attempt == 0, "elapsed", time.Since(started).Round(time.Millisecond))
	return nil
}

// within runs f with Runner.InstallTimeout of its own, and f ends with ctx.
func within[T any](ctx context.Context, f func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, tuning.Get().Runner.InstallTimeout)
	defer cancel()
	return f(ctx)
}

// link links from bin each command t offers, at commands. If one fails, it
// removes what it linked and t's directory.
func (r *repoTools) link(t *repoTool, commands map[string]string) error {
	var linked []string
	for name, tool := range r.byCommand {
		if tool != t {
			continue
		}
		link := filepath.Join(r.bin, name)
		if err := os.Symlink(commands[name], link); err != nil {
			for _, l := range linked {
				_ = os.Remove(l)
			}
			return errors.Join(err, os.RemoveAll(t.dir))
		}
		linked = append(linked, link)
	}
	return nil
}

// unlocked runs f, an install, with home writable. Once the run tool is
// built, home is read-only between the runner's own installs. A home that
// cannot be made read-only again is broken: f's error carries that too,
// so the command it was for does not run, and no command runs after.
func (r *repoTools) unlocked(ctx context.Context, f func() error) (err error) {
	if !r.locked || r.writable {
		return f()
	}
	if err := lockTree(ctx, r.home, false); err != nil {
		r.broken = fmt.Errorf("runner: home not made writable for an install: %w", err)
		_ = lockTree(ctx, r.home, true)
		return r.broken
	}
	r.writable = true
	defer func() {
		r.writable = false
		if lerr := lockTree(context.WithoutCancel(ctx), r.home, true); lerr != nil {
			r.broken = fmt.Errorf("runner: home not made read-only after an install: %w", lerr)
			r.logger.Warn("commands no longer run: home not made read-only after an install", "error", lerr)
			err = errors.Join(err, r.broken)
		}
	}()
	return f()
}

// lockTree takes the owner's write permission from everything under dir,
// dir included, or gives it back, until ctx ends. Symlinks are left
// alone: their targets are reached on their own.
func lockTree(ctx context.Context, dir string, lock bool) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode().Perm()
		if lock {
			mode &^= 0o222
		} else {
			mode |= 0o200
		}
		return os.Chmod(path, mode)
	})
}
