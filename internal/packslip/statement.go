package packslip

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	spec "github.com/jdx/packslip/go"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	sigstore "github.com/sigstore/sigstore-go/pkg/verify"

	"github.com/home-operations/kritika/internal/install"
)

// ErrSignature is a packslip that does not verify as signed by a workflow of
// the project's repository.
var ErrSignature = errors.New("the packslip does not verify")

// errOther is a verified statement that is not the project's packslip: a
// packslip of another tool of the repository, or a statement of another type.
var errOther = errors.New("not the project's packslip")

const (
	githubHost = "github.com"
	// githubIssuer is the OIDC issuer of GitHub Actions' workflow
	// identities, which sign the packslip of a project on GitHub.
	githubIssuer = "https://token.actions.githubusercontent.com"
	// keyless is the scheme of a packslip signed with a workflow's identity.
	keyless = "sigstore-oidc"
)

// project is a GitHub project's name, taken apart.
type project struct {
	owner, repo string
	// subpath names one of several tools that the repository releases.
	subpath string
}

// parseProject reads name as a project on GitHub. The specification has no
// way to find a release of a project on GitLab, and a project named after
// another host needs a signer that the name does not give.
func parseProject(name string) (project, error) {
	parts := strings.SplitN(name, "/", 4)
	if len(parts) < 3 || parts[0] != githubHost || slices.Contains(parts, "") {
		return project{}, fmt.Errorf("%w: only a project on GitHub is offered, named %s/<owner>/<repo>", ErrUnsupported, githubHost)
	}
	p := project{owner: parts[1], repo: parts[2]}
	if len(parts) == 4 {
		p.subpath = parts[3]
	}
	return p, nil
}

// repository is p's repository as a project's name starts.
func (p project) repository() string { return githubHost + "/" + p.owner + "/" + p.repo }

func (p project) String() string {
	if p.subpath == "" {
		return p.repository()
	}
	return p.repository() + "/" + p.subpath
}

// is reports whether name names p. GitHub resolves an owner and a repository
// in any letter case, so those compare so, and a subpath exactly.
func (p project) is(name string) bool {
	other, err := parseProject(name)
	return err == nil && strings.EqualFold(other.repository(), p.repository()) && other.subpath == p.subpath
}

// verify reads data, a Sigstore bundle, as p's packslip. It makes sure that a
// GitHub Actions workflow run of p's repository signed the statement, which
// the transparency log holds, that the statement is well formed, that it
// names its signer as the certificate does, and that it is of p. The
// repository's name is all that p's signer is held to: the runner remembers
// no release it accepted before. A statement that verifies but is not p's
// packslip is errOther.
func verify(data []byte, p project) (*spec.Statement, error) {
	b := &bundle.Bundle{}
	if err := b.UnmarshalJSON(data); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSignature, err)
	}
	v, err := install.SigstoreVerifier()
	if err != nil {
		return nil, err
	}
	workflow, err := sigstore.NewShortCertificateIdentity(githubIssuer, "", "", `^https://github\.com/`)
	if err != nil {
		return nil, err
	}
	// The statement is what the bundle signs. The download is held to the
	// digest that the statement gives for it once it is fetched.
	result, err := v.Verify(b, sigstore.NewPolicy(sigstore.WithoutArtifactUnsafe(), sigstore.WithCertificateIdentity(workflow)))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSignature, err)
	}
	cert := result.Signature.Certificate
	// The certificate names the repository whose run asked for it, whichever
	// workflow signed: one of another repository's that the run reuses, too.
	// A certificate that names no repository is held to its workflow's.
	repository := "https://" + p.repository()
	signedFrom := cert.SourceRepositoryURI
	if signedFrom == "" {
		signedFrom, _, _ = strings.Cut(cert.SubjectAlternativeName, "/.github/")
	}
	if !strings.EqualFold(signedFrom, repository) {
		return nil, fmt.Errorf("%w: it is signed from %s, not %s", ErrSignature, signedFrom, repository)
	}
	envelope := b.GetDsseEnvelope()
	if result.Statement == nil || envelope == nil {
		return nil, errOther
	}
	st := &spec.Statement{}
	if err := json.Unmarshal(envelope.GetPayload(), st); err != nil || st.PredicateType != spec.ReleasePredicateType {
		return nil, errOther
	}
	if err := st.Validate(); err != nil {
		return nil, err
	}
	if id := st.Predicate.Identity; id.Scheme != keyless || id.KeyID != cert.SubjectAlternativeName || id.Issuer != cert.Issuer {
		return nil, fmt.Errorf("%w: it names %s as its signer, not %s", ErrSignature, id.KeyID, cert.SubjectAlternativeName)
	}
	if !p.is(st.Predicate.Project) {
		return nil, errOther
	}
	return st, nil
}

// semver is what a version is: semver 2.0.0, as semver.org has it.
var semver = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)` +
	`(?:-((?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?` +
	`(?:\+([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`)

// tagVersion is the version that tag, a release's, names for p, and whether
// it names one: the version itself, after a v or not, and after a prefix or
// not. A prefix is p's subpath, the last segment of it, or the repository's
// name, in any letter case, each followed by one of "/-_@". The first of
// those, in that order and then none, that leaves a version is the one.
func tagVersion(p project, tag string) (string, bool) {
	prefixes := []string{p.repo}
	if p.subpath != "" {
		prefixes = []string{p.subpath, p.subpath[strings.LastIndex(p.subpath, "/")+1:], p.repo}
	}
	var rests []string
	for i, prefix := range prefixes {
		if len(tag) <= len(prefix) || !strings.ContainsRune("/-_@", rune(tag[len(prefix)])) {
			continue
		}
		if head := tag[:len(prefix)]; head == prefix || i == len(prefixes)-1 && strings.EqualFold(head, prefix) {
			rests = append(rests, tag[len(prefix)+1:])
		}
	}
	for _, rest := range append(rests, tag) {
		if v, ok := normalizeVersion(strings.TrimPrefix(rest, "v")); ok && semver.MatchString(v) {
			return v, true
		}
	}
	return "", false
}

// normalizeVersion is the semver spelling of a version that a tag writes
// loosely: a patch of 0 for one that has none, and no leading zeros.
func normalizeVersion(text string) (string, bool) {
	core, tail := text, ""
	if i := strings.IndexAny(text, "-+"); i >= 0 {
		core, tail = text[:i], text[i:]
	}
	numbers := strings.Split(core, ".")
	if len(numbers) < 2 || len(numbers) > 3 {
		return "", false
	}
	for i, n := range numbers {
		if n == "" || strings.Trim(n, "0123456789") != "" {
			return "", false
		}
		if numbers[i] = strings.TrimLeft(n, "0"); numbers[i] == "" {
			numbers[i] = "0"
		}
	}
	if len(numbers) == 2 {
		numbers = append(numbers, "0")
	}
	return strings.Join(numbers, ".") + tail, true
}

// host is a platform as a packslip names one.
type host struct {
	os, arch, libc string
}

// hostOf is p as a packslip names it.
func hostOf(p Platform) host {
	h := host{os: p.OS, arch: spec.ArchFromGo(p.Arch, "")}
	switch p.LibC {
	case "glibc":
		h.libc = "gnu"
	case "musl":
		h.libc = "musl"
	}
	return h
}

var (
	errNoMatch   = errors.New("its packslip has no download that the runner unpacks")
	errAmbiguous = errors.New("its packslip has several downloads and nothing to tell them by")
)

// selectArtifact is the one of artifacts to install on h, in one of formats,
// the consumer's, the one it takes first leading. An artifact fits when what
// it names of the OS, the architecture and the C library is h's, when it is
// of variant, "" for a build that has none, and when it is in one of formats.
// Of those that fit, the one that names the most of the three is taken, then
// the one whose format leads. Two that still tie are refused.
func selectArtifact(artifacts []spec.Artifact, h host, variant string, formats []string) (*spec.Artifact, error) {
	fits := func(named, of string) bool { return named == "" || named == of && of != "" }
	specificity := func(a *spec.Artifact) int {
		n := 0
		for _, named := range []string{a.OS, a.Arch, a.Libc} {
			if named != "" {
				n++
			}
		}
		return n
	}
	rank := func(a, b *spec.Artifact) int {
		return cmp.Or(cmp.Compare(specificity(b), specificity(a)), cmp.Compare(slices.Index(formats, a.Format), slices.Index(formats, b.Format)))
	}
	var fit []*spec.Artifact
	for i := range artifacts {
		a := &artifacts[i]
		if fits(a.OS, h.os) && fits(a.Arch, h.arch) && fits(a.Libc, h.libc) && a.Variant == variant && slices.Contains(formats, a.Format) {
			fit = append(fit, a)
		}
	}
	slices.SortStableFunc(fit, rank)
	switch {
	case len(fit) == 0:
		return nil, errNoMatch
	case len(fit) > 1 && rank(fit[0], fit[1]) == 0:
		return nil, errAmbiguous
	}
	return fit[0], nil
}
