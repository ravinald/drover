package cmd

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/ravinald/drover/internal/config"
	"github.com/ravinald/drover/internal/gh"
	"github.com/ravinald/drover/internal/sev"
)

// issueDraft is an issue drover is about to open for a new item: public text
// somebody wrote for the tracker, kept apart from the item's own body, which
// may say far more than belongs in public.
type issueDraft struct {
	Kind, Title, Body string
	// Rank is the item's severity letter, empty when unranked.
	Rank string
}

// severityColors are the colors a severity label is created with when the
// repository lacks it. A repository that already defines one keeps its own.
var severityColors = map[sev.Rank]string{
	sev.Critical: "B60205",
	sev.High:     "D93F0B",
	sev.Medium:   "FBCA04",
	sev.Low:      "0E8A16",
}

// severityLabel is the tracker label carrying rank, false for an unranked item.
func (s *session) severityLabel(rank string) (gh.Label, bool) {
	r := sev.Of(rank)
	if r == sev.Unranked {
		return gh.Label{}, false
	}
	word := strings.ToLower(r.Word())
	name, chosen := s.cfg.SeverityLabel(word)
	if chosen {
		return gh.Label{Name: name}, true
	}
	return gh.Label{Name: name, Color: severityColors[r], Description: r.Word() + " severity"}, true
}

// isSeverityLabel reports whether l carries a rank: the prefix, or a name the
// project mapped a rank to.
func (s *session) isSeverityLabel(l string) bool {
	if p := s.cfg.GitHub.SeverityPrefix; p != "" && strings.HasPrefix(l, p) {
		return true
	}
	for _, name := range s.cfg.GitHub.SeverityLabels {
		if name != "" && strings.EqualFold(name, l) {
			return true
		}
	}
	return false
}

// kindsByLabel maps each label that marks a kind, lowercased, to the kind.
func (s *session) kindsByLabel() map[string]string {
	out := map[string]string{}
	for _, kind := range s.cfg.IDs.Namespaces {
		label, _ := s.cfg.KindLabel(kind)
		out[strings.ToLower(label)] = kind
	}
	return out
}

// issueLabels resolves what an issue for d carries: the selected template's
// labels, the kind label, and the severity label. Every name but drover's own
// must already exist in the repository, read live, because a label drover
// invents is one the project's own triage never asked for. The membership and
// state labels are drover's, and created on first use as the mirror creates
// them.
//
// A kind label the repository lacks is refused: under synced it is the only
// place the item's kind is visible on the tracker, and intake --list keys on it.
func (s *session) issueLabels(d issueDraft, tmpl gh.Template, defined []string, synced bool) ([]gh.Label, error) {
	has := func(name string) bool {
		return slices.ContainsFunc(defined, func(l string) bool { return strings.EqualFold(l, name) })
	}
	kindLabel, _ := s.cfg.KindLabel(d.Kind)
	if !has(kindLabel) {
		return nil, Refusal{fmt.Errorf("the repository defines no %q label, so the issue would not say what kind of work it is.\n"+
			"Create it with drover labels --create, or map the kind to a label the repository has with drover labels --map", kindLabel)}
	}
	var out []gh.Label
	seen := map[string]bool{}
	add := func(lb gh.Label) {
		if key := strings.ToLower(lb.Name); !seen[key] {
			seen[key] = true
			out = append(out, lb)
		}
	}
	add(gh.Label{Name: kindLabel})
	for _, name := range tmpl.Labels {
		if has(name) {
			add(gh.Label{Name: name})
		} else {
			fmt.Fprintf(errOut, "  note: %s names label %q, which the repository does not define; GitHub drops it from the form too\n", tmpl.Path, name)
		}
	}
	if lb, ok := s.severityLabel(d.Rank); ok {
		add(lb)
	}
	if lb, ok := s.stateLabel(stateScaffold); synced && ok {
		add(lb)
	}
	return out, nil
}

// checkDraft selects the template for d's kind and refuses a body that leaves
// a required field of a form unanswered. No template is not a refusal: the
// project has asked for no structure, and the output says so.
func (s *session) checkDraft(d issueDraft) (gh.Template, error) {
	ts, err := gh.Templates(s.cfg.Root)
	if err != nil {
		return gh.Template{}, Refusal{fmt.Errorf("read the issue templates: %w", err)}
	}
	kindLabel, _ := s.cfg.KindLabel(d.Kind)
	tmpl, ok := gh.SelectTemplate(ts, kindLabel)
	if !ok {
		if len(ts) > 0 {
			fmt.Fprintf(errOut, "  note: no template under %s carries the %q label; the issue opens with the body as written\n", gh.TemplateDir, kindLabel)
		}
		return gh.Template{}, nil
	}
	if missing := tmpl.Missing(d.Body); len(missing) > 0 {
		return tmpl, Refusal{fmt.Errorf("%s asks for these and the issue text does not answer them: %s.\n"+
			"Write each as a \"### <label>\" heading with the answer under it, as GitHub renders a submitted form",
			tmpl.Path, strings.Join(quoteAll(missing), ", "))}
	}
	return tmpl, nil
}

func quoteAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = fmt.Sprintf("%q", s)
	}
	return out
}

// openItemIssue opens the issue a new item is numbered by (synced) or names
// (hybrid), after the template check and the label read, and returns its number.
// Nothing is written locally here: the caller mints the item once the number
// exists, so a refusal anywhere before leaves no trace on either side.
func (s *session) openItemIssue(d issueDraft) (int, error) {
	if s.cfg.RegisterBackend() != config.BackendGitHub {
		return 0, Refusal{fmt.Errorf("%s declares %s, so there is no tracker to open an issue on", s.cfg.Project, s.cfg.RegisterDeclaration())}
	}
	if !gh.Available() {
		return 0, Refusal{fmt.Errorf("opening the issue needs gh on PATH and `gh auth login`, and nothing was written")}
	}
	if strings.TrimSpace(d.Body) == "" {
		return 0, Refusal{fmt.Errorf("the issue text is empty: it is what the tracker shows everyone, so write it first")}
	}
	tmpl, err := s.checkDraft(d)
	if err != nil {
		return 0, err
	}
	defined, err := gh.LabelNames(s.labels())
	if err != nil {
		return 0, Refusal{fmt.Errorf("%w, and nothing was written", err)}
	}
	labels, err := s.issueLabels(d, tmpl, defined, s.cfg.Synced())
	if err != nil {
		return 0, err
	}
	n, err := gh.CreateIssue(s.labels(), d.Title, d.Body, labels, 0)
	if err != nil {
		return 0, Refusal{fmt.Errorf("%w, and nothing was written", err)}
	}
	if n == 0 {
		return 0, Refusal{fmt.Errorf("the issue opened and gh printed no number, so no item was written: " +
			"find it on the tracker and run drover intake on its number")}
	}
	return n, nil
}

// adoptIssue makes an issue somebody else opened drover's to keep in step:
// the membership label and the label for state, replacing any other state label, and the kind and severity labels where the
// issue lacks them and the repository defines them. The body is the reporter's
// and is never written.
func (s *session) adoptIssue(issue gh.Issue, kind, rank, state string) {
	defined, err := gh.LabelNames(s.labels())
	if err != nil {
		mirrorWarn("issue %s was not labeled: %v", s.issueRefTo(os.Stderr, issue.Number), err)
		return
	}
	has := func(set []string, name string) bool {
		return slices.ContainsFunc(set, func(l string) bool { return strings.EqualFold(l, name) })
	}
	var add []gh.Label
	var remove []string
	for _, l := range issue.Labels {
		if s.isStateLabel(l) && !strings.EqualFold(l, s.stateLabelName(state)) {
			remove = append(remove, l)
		}
	}
	if lb, ok := s.stateLabel(state); ok && !has(issue.Labels, lb.Name) {
		add = append(add, lb)
	}
	if kindLabel, _ := s.cfg.KindLabel(kind); !has(issue.Labels, kindLabel) && has(defined, kindLabel) {
		add = append(add, gh.Label{Name: kindLabel})
	}
	if lb, ok := s.severityLabel(rank); ok && !slices.ContainsFunc(issue.Labels, s.isSeverityLabel) {
		add = append(add, lb)
	}
	if len(add) == 0 && len(remove) == 0 {
		return
	}
	if err := gh.EditIssue(s.labels(), issue.Number, add, remove, nil); err != nil {
		mirrorWarn("issue %s was not labeled: %v", s.issueRefTo(os.Stderr, issue.Number), err)
		return
	}
	names := make([]string, len(add))
	for i, lb := range add {
		names[i] = lb.Name
	}
	fmt.Fprintf(errOut, "  ✓ %s: %s\n", s.issueRefTo(os.Stderr, issue.Number), strings.Join(names, ", "))
}
