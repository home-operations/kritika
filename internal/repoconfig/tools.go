package repoconfig

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Tools are the tools a repository adds for its reviews, by name, each at
// the version to run, a release's tag. A name leads with the tool's source:
// AquaPrefix<package> for a package of the aqua registry, and
// PackslipPrefix<project> for a project on GitHub whose release carries a
// packslip. The runner installs each on first use.
type Tools map[string]string

const (
	// AquaPrefix starts the name of a tool from the aqua registry.
	AquaPrefix = "aqua:"
	// PackslipPrefix starts the name of a tool that the packslip of its
	// GitHub release describes (https://packslip.dev).
	PackslipPrefix = "packslip:"
)

// UnmarshalYAML decodes each tool's version, a string.
func (t *Tools) UnmarshalYAML(node *yaml.Node) error {
	var raw map[string]yaml.Node
	if err := node.Decode(&raw); err != nil {
		return err
	}
	*t = make(Tools, len(raw))
	for name, v := range raw {
		if v.Kind == yaml.AliasNode && v.Alias != nil {
			v = *v.Alias
		}
		if v.Kind != yaml.ScalarNode {
			return fmt.Errorf("tools: %s: the version is a release's tag, not a table or a list", name)
		}
		version := v.Value
		if v.Tag == "!!null" {
			version = ""
		}
		(*t)[name] = version
	}
	return nil
}

// toolPackage is what an aqua registry package's name can be: its
// repository's owner and name, with a path below them for one of several
// tools that a repository releases.
var toolPackage = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~-]*(/[A-Za-z0-9~][A-Za-z0-9._~-]*)+$`)

// toolProject is what a packslip project's name can be: github.com, a
// repository's owner and name, and a path below them for one of several
// tools that a repository releases. A segment of the path is any but "."
// and "..", as the packslip specification has it.
var toolProject = regexp.MustCompile(`^github\.com/[A-Za-z0-9][A-Za-z0-9-]*(/(\.?[A-Za-z0-9_~-][A-Za-z0-9._~-]*|\.\.[A-Za-z0-9._~-]+))+$`)

// toolVersion is what a version must look like to name one release: a
// tag, with a digit in it. A name without one, latest or stable, is what
// a download URL that takes the version reads as whatever is newest.
var toolVersion = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+/@-]*$`)

// checkTool is why version, the version of the tool declared as name, cannot
// be run, or nil when it can.
func checkTool(name, version string) error {
	pkg, aqua := strings.CutPrefix(name, AquaPrefix)
	project, packslip := strings.CutPrefix(name, PackslipPrefix)
	switch {
	case !aqua && !packslip:
		return fmt.Errorf("tools: %s: a tool is an aqua registry package, named %s<owner>/<repo>, or a project whose release carries "+
			"a packslip, named %sgithub.com/<owner>/<repo>", name, AquaPrefix, PackslipPrefix)
	case aqua && (!toolPackage.MatchString(pkg) || strings.Contains(pkg, "..")):
		return fmt.Errorf("tools: %s: %q is not an aqua registry package's name", name, pkg)
	case packslip && !toolProject.MatchString(project):
		return fmt.Errorf("tools: %s: %q is not a project on GitHub, github.com/<owner>/<repo>", name, project)
	case version == "":
		return fmt.Errorf("tools: %s: a version is required", name)
	case !toolVersion.MatchString(version) || strings.Contains(version, "..") || strings.Contains(version, "//") ||
		!strings.ContainsAny(version, "0123456789"):
		return fmt.Errorf("tools: %s: version %q is not pinned; give the tag of the release to run", name, version)
	}
	return nil
}

// check is why one of the tools cannot be run, or nil when all can.
func (t Tools) check() error {
	for _, name := range slices.Sorted(maps.Keys(t)) {
		if err := checkTool(name, t[name]); err != nil {
			return err
		}
	}
	return nil
}
