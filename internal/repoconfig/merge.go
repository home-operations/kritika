package repoconfig

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/model"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/tuning"
)

// Merged is the admin's configuration with the merge-base FileName applied.
type Merged struct {
	configfile.Settings
	// InRepoFilters are the file's own conditions, passed beside the
	// admin's, which ingest has already applied.
	InRepoFilters configfile.Filters
	// Dropped says which of the file's values fell outside the admin's
	// bounds. The admin's value applies for each.
	Dropped []string
	// Tools are the file's tools, nil when it declares none. They have no
	// admin counterpart: the image's commands are the admin's.
	Tools Tools
	// LinearTeams are the keys of the Linear teams whose linked issues the
	// review reads, in upper case. They have no admin counterpart: the
	// account's Linear key is the admin's bound.
	LinearTeams []string
}

// Merge applies doc over the admin's configuration op. doc is the merge-base
// FileName, or nil when the repository has none.
//
// The admin's enabled is not applied: it says only whether a repository
// runs, which a dashboard choice overrides and which is settled before the
// file is read (see configfile.File.Runs). The file can turn its own
// repository off.
//
// The file narrows what an admin allows: ignore, and include and exclude lists
// of its own, with no condition under an admin's name. The file appends its
// context files and rules to the admin's. It can only turn review.fixes on and
// can only lower review.approve's findings and risk. It adds risk floors to the
// admin's, which can only raise a rating. It replaces the models, their effort,
// the confidence threshold, how the review comments, whether it approves, and
// whether its summary draws a diagram. It adds approval and confidence
// conditions that must hold beside the admin's. It also adds reviewers of its
// own (see reviewers).
//
// A model must be one of a provider that op.Providers names. An effort must
// be one of model.Efforts or empty, which leaves it to the provider. A value
// that the file cannot take is dropped, and Dropped says so. A file that
// does not parse is ignored as a whole: op stands, and the error says why.
func Merge(doc []byte, op configfile.Settings) (Merged, error) {
	op.Ignore = slices.Clone(op.Ignore)
	op.Review.Context = slices.Clone(op.Review.Context)
	op.Review.Rules = slices.Clone(op.Review.Rules)
	op.Enabled = true
	m := Merged{Settings: op}
	if doc == nil {
		return m, nil
	}
	f, err := Parse(doc)
	if err != nil {
		return m, err
	}
	m.Tools = maps.Clone(f.Tools)
	m.LinearTeams = f.Linear.teams()
	if f.Enabled != nil && !*f.Enabled {
		m.Enabled = false
	}
	m.InRepoFilters.Include = m.own("include", f.Trigger.Include, op.Filters)
	m.InRepoFilters.Exclude = m.own("exclude", f.Trigger.Exclude, op.Filters)
	for _, g := range f.Ignore {
		if !slices.Contains(m.Ignore, g) {
			m.Ignore = append(m.Ignore, g)
		}
	}
	if v := f.Review.Fixes; v != nil && *v {
		m.Review.RequireSuggestedFix = true
	} else if v != nil && op.Review.RequireSuggestedFix {
		m.drop("review.fixes", "false", "true, since an admin requires a suggested fix")
	}
	if f.Comments.Summary != nil {
		m.Review.Templates.Summary = *f.Comments.Summary
	}
	if f.Comments.Finding != nil {
		m.Review.Templates.Inline = *f.Comments.Finding
	}
	if f.Comments.Inline != nil {
		m.Review.InlineComments = *f.Comments.Inline
	}
	m.approve(f.Review.Approve, op.Review)
	if f.Review.Apply != nil {
		m.Review.Apply = *f.Review.Apply
	}
	if f.Review.Diagram != nil {
		m.Review.Diagram = *f.Review.Diagram
	}
	for _, c := range f.Context {
		if !slices.ContainsFunc(m.Review.Context, func(o configfile.ContextFile) bool { return o.Path == c.Path }) {
			m.Review.Context = append(m.Review.Context, c)
		} else {
			m.Dropped = append(m.Dropped, fmt.Sprintf("%s: context %s was dropped: an admin context entry has that path", FileName, c.Path))
		}
	}
	for _, r := range f.Rules {
		if slices.ContainsFunc(op.Review.Rules, func(o configfile.Rule) bool { return o.ID == r.ID }) {
			m.Dropped = append(m.Dropped, fmt.Sprintf("%s: rules %s was dropped: an admin's rule has that id", FileName, r.ID))
			continue
		}
		m.Review.Rules = append(m.Review.Rules, r)
	}
	switch th := f.Confidence.Threshold; {
	case th == nil:
	case configfile.ValidConfidence(*th):
		m.Confidence.Threshold = *th
	default:
		m.drop("confidence.threshold", strconv.Itoa(*th), "0 to "+strconv.Itoa(configfile.MaxConfidence))
	}
	if g := f.Confidence.Gate; g != nil {
		m.Confidence.Gate, m.Confidence.GateWhen = g.On, g.When
	}
	m.Confidence.WhenInRepo = f.Confidence.When
	m.Confidence.Floors = withFloors(op.Confidence.Floors, f.Confidence.Floors)
	m.Skills = configfile.WithSkills(m.Skills, f.Skills)
	m.choose(&f, op.Providers)
	m.agents(f.Review.Agents, op)
	for _, e := range []struct {
		field string
		want  *model.Effort
		dst   *model.Effort
	}{{"review.effort", f.Review.Effort, &m.Models.Effort}, {"confidence.effort", f.Confidence.Effort, &m.Confidence.Effort}} {
		switch {
		case e.want == nil:
		case *e.want == "" || e.want.Valid():
			*e.dst = *e.want
		default:
			m.drop(e.field, strconv.Quote(string(*e.want)), model.EffortLevels)
		}
	}
	return m, nil
}

// approve applies the file's review.approve, where it writes one. A block
// turns approval on only through a value that it keeps: a stricter ceiling
// that was mistyped must not approve more.
func (m *Merged) approve(a *configfile.Approve, admin configfile.Review) {
	if a == nil {
		return
	}
	block := len(a.When) > 0 || a.Findings != "" || a.Risk != "" || a.Applied != nil
	if kept := m.approveCeilings(*a, admin); !block || kept || len(a.When) > 0 {
		m.Review.Approve = a.On
	}
	m.Review.ApproveWhenInRepo = a.When
}

// approveCeilings takes the findings and the risk of the file's approve
// block where each is no higher than the admin's, and its applied where it
// turns the admin's off or keeps it, so the file cannot approve what the
// admin's setting withholds approval for. An admin's findings other than none
// is p2. kept says that it took one of them.
func (m *Merged) approveCeilings(a configfile.Approve, admin configfile.Review) (kept bool) {
	switch f := a.Findings; {
	case f == "":
	case f == review.SeverityNone || f == review.SeverityP2 && admin.ApproveFindings != review.SeverityNone:
		m.Review.ApproveFindings, kept = f, true
	case admin.ApproveFindings == review.SeverityNone:
		m.drop("review.approve.findings", strconv.Quote(string(f)), "none")
	default:
		m.drop("review.approve.findings", strconv.Quote(string(f)), "p2 or none")
	}
	switch risk := a.Risk; {
	case risk == "":
	case risk.Within(admin.ApproveRisk):
		m.Review.ApproveRisk, kept = risk, true
	default:
		m.drop("review.approve.risk", strconv.Quote(string(risk)), string(admin.ApproveRisk)+" or lower")
	}
	switch {
	case a.Applied == nil:
	case !*a.Applied || admin.ApproveApplied:
		m.Review.ApproveApplied, kept = *a.Applied, true
	default:
		m.drop("review.approve.applied", "true", "false, since the admin's is")
	}
	return kept
}

// withFloors is the admin's risk floors with the file's added: each level
// lists the admin's globs, then the file's. The highest level that a path
// matches holds (see configfile.RiskFloors.Floor), so the file can raise a
// path's floor and never lower or remove one. The admin's floors are not
// changed.
func withFloors(admin, file configfile.RiskFloors) configfile.RiskFloors {
	if len(file) == 0 {
		return admin
	}
	out := maps.Clone(admin)
	if out == nil {
		out = configfile.RiskFloors{}
	}
	for level, globs := range file {
		if len(globs) > 0 {
			out[level] = slices.Concat(admin[level], globs)
		}
	}
	return out
}

// agents adds the file's agents to the admin's. Its agents that replace the
// default pass are settled first. When written, even if all are off, they
// replace the admin's, as its review.model does, whole or not at all. One
// with a model of a provider not among op.Providers drops them all. So do
// more of them than leave the admin's specialists room under tuning's
// ConfigFile.MaxReviewers. Without one of them, another model will review
// than the file says, so all are dropped.
//
// Then a specialist of the file's own is added as written, with its models
// among op.Providers. This happens while there is room for it beside the
// agents that the review ends with.
//
// To the admin's specialist of its name, the file adds only rules and skill
// scopes. A rule must have an id that neither that agent's rules nor the
// admin's rules have. A skill scope must be of a skill that agent does not
// scope. The rest that the file writes of that agent is dropped with a note.
// A pull request must not be able to turn off, narrow, or retune a specialist
// that the admin set.
//
// An agent under a name that an admin's agent of the other kind has, or
// under the default pass's name, is dropped with a note.
func (m *Merged) agents(file []configfile.Reviewer, op configfile.Settings) {
	if len(file) == 0 {
		return
	}
	m.Reviewers = maps.Clone(m.Reviewers)
	if m.Reviewers == nil {
		m.Reviewers = map[string]configfile.Reviewer{}
	}
	maxReviewers := tuning.Get().ConfigFile.MaxReviewers
	keep := make([]bool, len(file))
	var routes []configfile.ModelRoute
	declared := false
	for i, r := range file {
		key := fmt.Sprintf("review.agents[%d] (%s)", i, r.Name)
		_, specialist := op.Reviewers[r.Name]
		replacing := slices.ContainsFunc(op.Models.Routes, func(o configfile.ModelRoute) bool { return o.Name == r.Name })
		switch {
		case r.Name == review.DefaultReviewer:
			m.Dropped = append(m.Dropped, fmt.Sprintf("%s: %s was dropped: the default pass is review.model's", FileName, key))
		case r.Specialist() && replacing, !r.Specialist() && specialist:
			m.Dropped = append(m.Dropped, fmt.Sprintf("%s: %s was dropped: an admin's agent of the other kind has that name", FileName, key))
		case r.Specialist():
			keep[i] = true
		default:
			declared = true
			if r.On() {
				routes = append(routes, r.Route())
			}
		}
	}
	if declared {
		why := routesDropped(routes, op.Providers)
		if n := len(m.Reviewers) + len(routes); why == "" && n > maxReviewers {
			why = fmt.Sprintf("with the admin's specialists, %d agents are over the %d a review runs", n, maxReviewers)
		}
		if why == "" {
			m.Models.Routes = routes
		} else {
			m.Dropped = append(m.Dropped, fmt.Sprintf("%s: review.agents that replace the default pass were dropped: %s", FileName, why))
		}
	}
	for i, r := range file {
		if !keep[i] {
			continue
		}
		key := fmt.Sprintf("review.agents[%d] (%s)", i, r.Name)
		admin, specialist := op.Reviewers[r.Name]
		switch {
		case specialist:
			m.Reviewers[r.Name] = m.addTo(key, admin, r, op.Review.Rules)
		case len(m.Reviewers)+len(m.Models.Routes) >= maxReviewers:
			m.Dropped = append(m.Dropped, fmt.Sprintf("%s: %s was dropped: %d agents are the most a review runs",
				FileName, key, maxReviewers))
		default:
			for _, c := range []struct {
				field string
				ref   *configfile.ModelRef
			}{{key + ".model", &r.Model}, {key + ".fallback", &r.Fallback}} {
				if f := *c.ref; f != "" && (f.Model() == "" || !slices.Contains(op.Providers, f.Provider())) {
					m.drop(c.field, strconv.Quote(string(f)), "a model of "+list(op.Providers))
					*c.ref = ""
				}
			}
			m.Reviewers[r.Name] = r
		}
	}
}

// addTo is the admin's reviewer with the file's rules and skill scopes
// for it added (see reviewers), key naming it in the notes.
func (m *Merged) addTo(key string, admin, r configfile.Reviewer, adminRules []configfile.Rule) configfile.Reviewer {
	rules, scopes := r.Rules, r.Skills.Scope
	// Its name and categories say which agent it adds to.
	r.Name, r.Categories, r.Rules, r.Skills.Scope = "", nil, nil, nil
	if !reflect.ValueOf(r).IsZero() {
		m.Dropped = append(m.Dropped, fmt.Sprintf("%s: %s was dropped but for its rules and skills: it is an admin's agent", FileName, key))
	}
	admin.Rules = slices.Clone(admin.Rules)
	for _, rule := range rules {
		taken := func(o configfile.Rule) bool { return o.ID == rule.ID }
		if slices.ContainsFunc(admin.Rules, taken) || slices.ContainsFunc(adminRules, taken) {
			m.Dropped = append(m.Dropped, fmt.Sprintf("%s: %s.rules %s was dropped: an admin's rule has that id", FileName, key, rule.ID))
			continue
		}
		admin.Rules = append(admin.Rules, rule)
	}
	for _, skill := range slices.Sorted(maps.Keys(scopes)) {
		if _, set := admin.Skills.Scope[skill]; set {
			m.Dropped = append(m.Dropped, fmt.Sprintf("%s: %s.skills.scope.%s was dropped: the admin scopes that skill", FileName, key, skill))
			continue
		}
		admin.Skills.Scope = maps.Clone(admin.Skills.Scope)
		if admin.Skills.Scope == nil {
			admin.Skills.Scope = map[string]configfile.SkillScope{}
		}
		admin.Skills.Scope[skill] = scopes[skill]
	}
	return admin
}

// choose applies the models f chooses: a model of one of providers. Its
// review.model replaces the admin's default pass, and the agents that the
// admin has replace it with, as the file's own can (see agents).
func (m *Merged) choose(f *File, providers []string) {
	if ref := f.Review.Model.Default; ref != "" {
		if ref.Model() != "" && slices.Contains(providers, ref.Provider()) {
			m.Models.Review, m.Models.Routes = ref, nil
		} else {
			m.drop("review.model", strconv.Quote(string(ref)), "a model of "+list(providers))
		}
	}
	for _, c := range []struct {
		field string
		want  configfile.ModelRef
		dst   *configfile.ModelRef
	}{
		{"review.fallback", f.Review.Fallback, &m.Models.Fallback},
		{"confidence.model", f.Confidence.Model, &m.Confidence.Model},
		{"confidence.fallback", f.Confidence.Fallback, &m.Confidence.Fallback},
	} {
		if c.want == "" {
			continue
		}
		if c.want.Model() != "" && slices.Contains(providers, c.want.Provider()) {
			*c.dst = c.want
		} else {
			m.drop(c.field, strconv.Quote(string(c.want)), "a model of "+list(providers))
		}
	}
}

// routesDropped says why the file's agents that replace the default pass
// cannot apply, or "" when they can: a model or a fallback of a provider not
// among providers.
func routesDropped(routes []configfile.ModelRoute, providers []string) string {
	allowed := func(ref configfile.ModelRef) bool {
		return ref.Model() != "" && slices.Contains(providers, ref.Provider())
	}
	for _, r := range routes {
		if !allowed(r.Model) {
			return fmt.Sprintf("%s's model %q is not a model of %s", r.Name, r.Model, list(providers))
		}
		if r.Fallback != nil && *r.Fallback != "" && !allowed(*r.Fallback) {
			return fmt.Sprintf("%s's fallback %q is not a model of %s", r.Name, *r.Fallback, list(providers))
		}
	}
	return ""
}

// own is the file's conditions of one list that it can keep: all but those
// under a name that one of the admin's conditions has. Those are dropped
// with a note, so a pull request cannot pass off its own condition as the
// admin's.
func (m *Merged) own(list string, conditions []configfile.Filter, admin configfile.Filters) []configfile.Filter {
	var out []configfile.Filter
	for _, c := range conditions {
		if c.Name != "" && admin.Named(c.Name) {
			m.Dropped = append(m.Dropped, fmt.Sprintf("%s: trigger.%s %s was dropped: an admin's condition has that name", FileName, list, c.Name))
			continue
		}
		out = append(out, c)
	}
	return out
}

// drop notes a value that the file cannot take.
func (m *Merged) drop(field, value, allowed string) {
	m.Dropped = append(m.Dropped, fmt.Sprintf("%s: %s %s was dropped; allowed: %s", FileName, field, value, allowed))
}

// list is a bound's values for a note.
func list[T ~string](values []T) string {
	if len(values) == 0 {
		return "none"
	}
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = string(v)
	}
	return strings.Join(parts, ", ")
}

// SkipReason says why the repository's own configuration skips a review.
// The reviews.skip_reason CHECK admits these values, and the runner's.
type SkipReason string

// Skip reasons.
const (
	SkipDisabled  SkipReason = "disabled"
	SkipFiltered  SkipReason = "filtered"
	SkipOnlyPaths SkipReason = "only_skipped_paths"
)

// Valid reports whether r is a skip reason.
func (r SkipReason) Valid() bool {
	return r == SkipDisabled || r == SkipFiltered || r == SkipOnlyPaths
}

// Description is the reason as the commit status states it.
func (r SkipReason) Description() string {
	switch r {
	case SkipDisabled:
		return "disabled in " + FileName
	case SkipFiltered:
		return "filtered"
	case SkipOnlyPaths:
		return "only ignored paths changed"
	}
	return string(r)
}

// Check returns why m skips a review of a pull request with the filter
// variables vars that changes changed, or "" when it does not. For a
// filtered review, it also returns the condition that decided: the exclusion
// that holds, or nil when no inclusion does. Its conditions that need the
// diff are the runner's to judge. A filter that fails to evaluate skips,
// because the file can only narrow. The error is returned for the log.
func (m *Merged) Check(vars map[string]any, changed []string) (reason SkipReason, by *configfile.Filter, err error) {
	if !m.Enabled {
		return SkipDisabled, nil, nil
	}
	if skip, by, err := m.InRepoFilters.Skips(vars, nil); skip {
		return SkipFiltered, by, err
	}
	if AllIgnored(m.Ignore, changed) {
		return SkipOnlyPaths, nil, nil
	}
	return "", nil, nil
}

// PullRequest is what a filter sees of a pull request, and what a review
// run's job document carries of it.
type PullRequest struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	Author    string    `json:"author"`
	State     string    `json:"state"`
	Merged    bool      `json:"merged,omitempty"`
	Draft     bool      `json:"draft,omitempty"`
	Fork      bool      `json:"fork,omitempty"`
	Bot       bool      `json:"bot,omitempty"`
	HeadRef   string    `json:"headRef"`
	HeadSHA   string    `json:"headSha"`
	BaseRef   string    `json:"baseRef"`
	URL       string    `json:"url,omitempty"`
	Body      string    `json:"body,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	// Labels is the stored labels JSON array.
	Labels json.RawMessage `json:"labels,omitempty"`
	// Event is the trigger of the review the filter judges: opened,
	// reopened, ready_for_review, synchronize, poll, labeled, unlabeled or
	// manual.
	Event string `json:"event,omitempty"`
}

// Manual reports whether the review was asked for by hand: a re-run from
// the dashboard or an @<bot> review comment.
func (p PullRequest) Manual() bool { return p.Event == "manual" }

// Vars is the filter's pr variable, with the keys webhook.PullRequest's
// FilterVars gives ingest.
func (p PullRequest) Vars() (map[string]any, error) {
	labels := []any{}
	if len(p.Labels) > 0 {
		if err := json.Unmarshal(p.Labels, &labels); err != nil {
			return nil, fmt.Errorf("repoconfig: decode pull request labels: %w", err)
		}
		if labels == nil {
			labels = []any{}
		}
	}
	return map[string]any{
		"event": p.Event, "number": p.Number, "title": p.Title, "author": p.Author, "state": p.State, "open": p.State == "open",
		"merged": p.Merged, "draft": p.Draft, "fork": p.Fork, "bot": p.Bot, "headRef": p.HeadRef, "headSha": p.HeadSHA,
		"baseRef": p.BaseRef, "url": p.URL, "body": p.Body, "createdAt": p.CreatedAt, "labels": labels,
	}, nil
}
