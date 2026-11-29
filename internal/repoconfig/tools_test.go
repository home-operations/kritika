package repoconfig

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/home-operations/kritika/internal/configfile"
)

func TestParseTools_Invalid(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, yaml, want string }{
		{"no version", "tools:\n  aqua:cli/cli:\n", "a version is required"},
		{"a table", "tools:\n  aqua:cli/cli: { version: v2.83.0 }\n", "not a table or a list"},
		{"an alias of a table", "tools:\n  aqua:acme/one: &t { version: v2.83.0 }\n  aqua:acme/two: *t\n", "not a table or a list"},
		{"a short name", "tools:\n  helm: 4.3.1\n", "a tool is an aqua registry package"},
		{"another source", "tools:\n  \"github:home-operations/flate\": v0.6.5\n", "a tool is an aqua registry package"},
		{"no repository", "tools:\n  aqua:flate: v0.6.5\n", "not an aqua registry package's name"},
		{"a path up", "tools:\n  aqua:acme/../tool: v1.0.0\n", "not an aqua registry package's name"},
		{"a version suffix", "tools:\n  \"aqua:cli/cli@v2.83.0\": v2.83.0\n", "not an aqua registry package's name"},
		{"a packslip project off GitHub", "tools:\n  packslip:gitlab.com/acme/tool: v1.0.0\n", "not a project on GitHub"},
		{"a packslip project with no host", "tools:\n  packslip:acme/tool: v1.0.0\n", "not a project on GitHub"},
		{"a packslip project with no repository", "tools:\n  packslip:github.com/acme: v1.0.0\n", "not a project on GitHub"},
		{"a packslip project with a path up", "tools:\n  packslip:github.com/acme/tool/../other: v1.0.0\n", "not a project on GitHub"},
		{"a packslip project with a path of itself", "tools:\n  packslip:github.com/acme/tool/.: v1.0.0\n", "not a project on GitHub"},
		{"a packslip project with no version", "tools:\n  packslip:github.com/acme/tool:\n", "a version is required"},
		{"latest", "tools:\n  aqua:cli/cli: latest\n", "not pinned"},
		{"latest of a packslip project", "tools:\n  packslip:github.com/acme/tool: latest\n", "not pinned"},
		{"a word", "tools:\n  aqua:cli/cli: nightly\n", "not pinned"},
		{"a template", "tools:\n  aqua:cli/cli: \"{{.Version}}\"\n", "not pinned"},
		{"a space", "tools:\n  aqua:cli/cli: \"v2 83\"\n", "not pinned"},
		{"a path up in the version", "tools:\n  aqua:cli/cli: v2/../1\n", "not pinned"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse([]byte(c.yaml))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Parse(%q) = %v, want an error with %q", c.yaml, err, c.want)
			}
		})
	}
}

func TestParseTools_Valid(t *testing.T) {
	t.Parallel()
	doc := `tools:
  aqua:home-operations/flate: v0.6.5
  aqua:BurntSushi/ripgrep: 15.1.0
  aqua:kubernetes-sigs/kustomize: kustomize/v5.8.3
  aqua:jqlang/jq: jq-1.8.1
  aqua:apple/pkl-go/pkl-gen-go: v0.12.1
  packslip:github.com/home-operations/flate: v0.8.1
  packslip:github.com/oxc-project/oxc/oxlint: oxlint_v1.0.0
  packslip:github.com/bazelbuild/buildtools/buildifier: buildifier@v6.4.0
  packslip:github.com/acme/.github: v1.0.0
  packslip:github.com/acme/tool/_cli: _cli@v1.2.3
  packslip:github.com/acme/tool/..cli: v1.0.0
`
	f, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	want := Tools{
		"aqua:home-operations/flate":                           "v0.6.5",
		"aqua:BurntSushi/ripgrep":                              "15.1.0",
		"aqua:kubernetes-sigs/kustomize":                       "kustomize/v5.8.3",
		"aqua:jqlang/jq":                                       "jq-1.8.1",
		"aqua:apple/pkl-go/pkl-gen-go":                         "v0.12.1",
		"packslip:github.com/home-operations/flate":            "v0.8.1",
		"packslip:github.com/oxc-project/oxc/oxlint":           "oxlint_v1.0.0",
		"packslip:github.com/bazelbuild/buildtools/buildifier": "buildifier@v6.4.0",
		"packslip:github.com/acme/.github":                     "v1.0.0",
		"packslip:github.com/acme/tool/_cli":                   "_cli@v1.2.3",
		"packslip:github.com/acme/tool/..cli":                  "v1.0.0",
	}
	if !reflect.DeepEqual(f.Tools, want) {
		t.Fatalf("tools = %#v", f.Tools)
	}
}

// TestParseToolsAlias: tools that share a tag through a YAML anchor each
// take the tag.
func TestParseToolsAlias(t *testing.T) {
	t.Parallel()
	f, err := Parse([]byte("tools:\n  aqua:acme/one: &version v1.0.0\n  aqua:acme/two: *version\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (Tools{"aqua:acme/one": "v1.0.0", "aqua:acme/two": "v1.0.0"}); !reflect.DeepEqual(f.Tools, want) {
		t.Fatalf("tools = %#v, want %#v", f.Tools, want)
	}
}

func TestMergeTools(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, doc string
		want      Tools
	}{
		{"none", "ignore: [a]\n", nil},
		{"declared", "tools: { aqua:cli/cli: v2.83.0 }\n", Tools{"aqua:cli/cli": "v2.83.0"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m, err := Merge([]byte(tt.doc), configfile.Settings{})
			if err != nil || !reflect.DeepEqual(m.Tools, tt.want) {
				t.Fatalf("Merge = %v, %v; want %v", m.Tools, err, tt.want)
			}
		})
	}
}

// TestToolNamesMatchSchema: the published JSON Schema takes the tool names
// that the file's own check takes, and no other.
func TestToolNamesMatchSchema(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../docs/public/kritika.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties struct {
			Tools struct {
				PropertyNames struct {
					Pattern string `json:"pattern"`
				} `json:"propertyNames"`
			} `json:"tools"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	pattern, err := regexp.Compile(schema.Properties.Tools.PropertyNames.Pattern)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"aqua:cli/cli", "aqua:apple/pkl-go/pkl-gen-go", "aqua:flate", "aqua:acme/../tool", "aqua:cli/cli@v2", "helm", "github:acme/tool",
		"packslip:github.com/acme/tool", "packslip:github.com/acme/tool/crates/cli", "packslip:github.com/acme/.github",
		"packslip:github.com/acme/tool/.", "packslip:github.com/acme/tool/..", "packslip:github.com/acme/tool/../other",
		"packslip:github.com/acme/tool/..cli", "packslip:github.com/acme/tool/...", "packslip:github.com/acme/tool/_cli",
		"packslip:github.com/acme/./tool", "packslip:github.com/acme", "packslip:github.com/acme/", "packslip:gitlab.com/acme/tool",
		"packslip:acme/tool", "packslip:github.com/acme/tool@v1", "packslip:https://github.com/acme/tool",
	} {
		if schema, file := pattern.MatchString(name), checkTool(name, "v1.0.0") == nil; schema != file {
			t.Errorf("%s: the schema takes it: %v; the file's check takes it: %v", name, schema, file)
		}
	}
}

// TestToolVersionTakesPackslipTags: every tag that the packslip
// specification's vectors read a version from is a version the file takes.
func TestToolVersionTakesPackslipTags(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../packslip/testdata/conformance/tag-versions.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Cases []struct {
			Tag, Project string
			Expect       *string
		}
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, c := range vectors.Cases {
		if c.Expect == nil {
			continue
		}
		if err := checkTool(PackslipPrefix+c.Project, c.Tag); err != nil {
			t.Errorf("tag %s of %s names version %s, and the file refuses it: %v", c.Tag, c.Project, *c.Expect, err)
		}
	}
}
