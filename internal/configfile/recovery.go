package configfile

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
)

var (
	recoveryToken = regexp.MustCompile(`^kritika_recovery_[A-Za-z0-9_-]{43,128}$`)
	recoveryName  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
)

// IsReviewRecoveryToken distinguishes the dedicated credential from personal tokens.
func IsReviewRecoveryToken(value string) bool { return recoveryToken.MatchString(value) }

// ReviewRecovery grants a single machine credential access to review recovery
// for one Forgejo author and base branch in explicitly listed repositories.
type ReviewRecovery struct {
	Token        SecretRef `yaml:"token"`
	Repositories []string  `yaml:"repositories"`
	Author       string    `yaml:"author"`
	BaseRef      string    `yaml:"baseRef"`
	ListenAddr   string    `yaml:"listenAddr"`
	TLSCertFile  string    `yaml:"tlsCertFile"`
	TLSKeyFile   string    `yaml:"tlsKeyFile"`

	token Secret
}

func (r *ReviewRecovery) resolve(s *secrets) error {
	if _, port, err := net.SplitHostPort(r.ListenAddr); err != nil {
		return errors.New("configfile: auth.reviewRecovery.listenAddr must be a host:port address")
	} else if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return errors.New("configfile: auth.reviewRecovery.listenAddr must use a numeric TCP port")
	}
	if strings.TrimSpace(r.TLSCertFile) == "" || strings.TrimSpace(r.TLSKeyFile) == "" {
		return errors.New("configfile: auth.reviewRecovery requires tlsCertFile and tlsKeyFile")
	}
	if !recoveryName.MatchString(r.Author) || r.Author == "." || r.Author == ".." {
		return errors.New("configfile: auth.reviewRecovery.author must be an exact Forgejo login")
	}
	if err := plumbing.ValidateBranchName(r.BaseRef); err != nil {
		return errors.New("configfile: auth.reviewRecovery.baseRef must name an exact base branch")
	}
	if len(r.Repositories) == 0 {
		return errors.New("configfile: auth.reviewRecovery.repositories must list exact Forgejo repositories")
	}
	for _, repo := range r.Repositories {
		owner, name, ok := strings.Cut(repo, "/")
		if !ok || !recoveryName.MatchString(owner) || !recoveryName.MatchString(name) ||
			owner == "." || owner == ".." || name == "." || name == ".." {
			return errors.New("configfile: auth.reviewRecovery.repositories must use exact owner/name entries")
		}
	}
	token, err := s.read(r.Token)
	if err != nil {
		return fmt.Errorf("configfile: auth.reviewRecovery.token: %w", err)
	}
	if !recoveryToken.MatchString(token.Value()) {
		return errors.New("configfile: auth.reviewRecovery.token needs a kritika_recovery_ prefix and 43–128 URL-safe characters")
	}
	r.token = token
	return nil
}

// Authenticates accepts the dedicated bearer alone. No dashboard identity
// or personal API token can authenticate a recovery call.
func (r *ReviewRecovery) Authenticates(header string) bool {
	if r == nil || r.token.Value() == "" {
		return false
	}
	scheme, token, _ := strings.Cut(header, " ")
	return strings.EqualFold(scheme, "Bearer") && subtle.ConstantTimeCompare([]byte(token), []byte(r.token.Value())) == 1
}

// AllowsRepository reports whether recovery is configured for the exact
// Forgejo repository. Forgejo logins and repository names ignore case.
func (r *ReviewRecovery) AllowsRepository(forge Forge, repo string) bool {
	return r != nil && forge == ForgeForgejo &&
		slices.ContainsFunc(r.Repositories, func(allowed string) bool { return strings.EqualFold(allowed, repo) })
}
