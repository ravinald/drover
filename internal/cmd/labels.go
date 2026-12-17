package cmd

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ravinald/drover/internal/config"
	"github.com/ravinald/drover/internal/gh"
	"github.com/ravinald/drover/internal/sev"
	"github.com/spf13/cobra"
)

var (
	labelsCreate  bool
	labelsMap     bool
	labelsRelabel bool
	labelsJSON    bool
)

// LabelRole is one label drover writes on issues and what this project maps it
// to: the unit of labels --json.
type LabelRole struct {
	// Role is table.key: state.ready, kind.bug, severity.high.
	Role string `json:"role"`
	// Label is the name written, empty when the project writes none.
	Label string `json:"label"`
	// Mapped is whether the project chose the name rather than the default.
	Mapped bool `json:"mapped"`
	// Exists is whether the repository defines the label; absent when Label is
	// empty or the repository was not read.
	Exists *bool `json:"exists,omitempty"`
	// Created says drover makes the label on first use. A mapped label and a
	// kind label never are: the first is the project's, and an issue opened
	// without its kind is refused rather than labeled with an invented one.
	Created bool `json:"created_on_use"`
}

// missing reports a label the repository lacks that nothing will create.
func (r LabelRole) missing() bool {
	return r.Label != "" && r.Exists != nil && !*r.Exists && !r.Created
}

var labelsCmd = &cobra.Command{
	Use:   "labels [--create | --map [<role>=<label>...] | --relabel] [--json]",
	Short: "Report, create or map the labels drover writes on issues.",
	Long: `drover writes three kinds of label on issues: the item's state, its kind and
its severity. [github] state_labels, kind_labels and severity_labels rename
each one to the repository's own label, or to "" to write none, so a
repository with its own vocabulary keeps it.

Without a flag, labels lists every role, the label it writes, whether the
project mapped it, and whether the repository defines it. It exits 2 when a
label nothing will create is missing: a mapped label, which drover never
creates because the repository's labels are its maintainers' call, or a kind
label, without which drover refuses to open an issue. A default state or
severity label is created the first time drover writes it.

--create creates every missing label, for a repository you manage.

--map prints the [github] lines that rename labels, for you to paste under
[github] in .drover.toml; drover never rewrites that file. Name each change
as role=label (state.in-progress="status: in progress", or the bare role when
it is unambiguous, and an empty label to write none). On a terminal with no
role named, it walks every role, offering the repository's labels whose names
are closest, and you pick one, type a name, enter - for none, or press Enter to
keep what is there.

--relabel moves issues off drover's own drover:<state> labels onto the labels
the mapping names, removing those that map to none, and deletes each drover:
label the repository no longer uses. Under synced the defaults are status:
labels, so a project that synced before this existed runs it once.`,
	Example: `  drover labels                                 # what each role writes, and what is missing
  drover labels --create                        # make the missing labels
  drover labels --map                           # on a terminal: choose from the repository's labels
  drover labels --map in-progress="status: in progress" merged=
  drover labels --relabel                       # move issues off drover:<state> labels

  drover labels --json                          # one object per role:
  [{"role":"state.in-progress","label":"status: in progress","mapped":true,"exists":false,"created_on_use":false}]`,
	Args: cobra.ArbitraryArgs,
	RunE: func(_ *cobra.Command, args []string) error {
		if len(args) > 0 && !labelsMap {
			return Refusal{fmt.Errorf("role=label arguments go with --map")}
		}
		if n := countTrue(labelsCreate, labelsMap, labelsRelabel); n > 1 {
			return Refusal{fmt.Errorf("--create, --map and --relabel are separate steps: run one at a time")}
		}
		s, err := open()
		if err != nil {
			return err
		}
		if s.cfg.RegisterBackend() != config.BackendGitHub {
			return Refusal{fmt.Errorf("%s declares %s, so drover writes no issue labels", s.cfg.Project, s.cfg.RegisterDeclaration())}
		}
		switch {
		case labelsMap:
			return s.labelsMap(args, os.Stdin, os.Stdout)
		case labelsRelabel:
			return s.labelsRelabel()
		}
		defined, err := gh.LabelNames(s.labels())
		if err != nil {
			return err
		}
		roles := s.labelRoles(defined)
		if labelsCreate {
			return s.labelsCreate(roles)
		}
		if labelsJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(roles); err != nil {
				return err
			}
		} else {
			printLabelRoles(os.Stdout, roles)
		}
		var missing []string
		for _, r := range roles {
			if r.missing() {
				missing = append(missing, r.Label)
			}
		}
		if len(missing) > 0 {
			return Findings{fmt.Errorf("the repository lacks %s, which drover will not create on its own: drover labels --create makes them, or --map points each role at a label the repository has",
				strings.Join(quoteAll(missing), ", "))}
		}
		return nil
	},
}

func init() {
	labelsCmd.Flags().BoolVar(&labelsCreate, "create", false, "create every label the mapping names that the repository lacks")
	labelsCmd.Flags().BoolVar(&labelsMap, "map", false, "print the [github] lines that rename labels; prompts on a terminal when no role=label is given")
	labelsCmd.Flags().BoolVar(&labelsRelabel, "relabel", false, "move issues off drover:<state> labels onto the mapped ones")
	labelsCmd.Flags().BoolVar(&labelsJSON, "json", false, "emit the report as JSON")
	root.AddCommand(labelsCmd)
}

// labelRoles is every label drover writes, in the order the report lists them:
// states in workflow order, then kinds, then ranks. defined is the repository's
// labels; nil leaves Exists unset.
func (s *session) labelRoles(defined []string) []LabelRole {
	var out []LabelRole
	exists := func(name string) *bool {
		if defined == nil || name == "" {
			return nil
		}
		ok := slices.ContainsFunc(defined, func(l string) bool { return strings.EqualFold(l, name) })
		return &ok
	}
	for _, role := range config.StateRoles() {
		name, mapped := s.cfg.StateLabel(role)
		out = append(out, LabelRole{Role: "state." + role, Label: name, Mapped: mapped, Exists: exists(name), Created: !mapped})
	}
	kinds := make([]string, 0, len(s.cfg.IDs.Namespaces))
	for _, k := range s.cfg.IDs.Namespaces {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		name, mapped := s.cfg.KindLabel(k)
		out = append(out, LabelRole{Role: "kind." + k, Label: name, Mapped: mapped, Exists: exists(name)})
	}
	for _, r := range []sev.Rank{sev.Critical, sev.High, sev.Medium, sev.Low} {
		word := strings.ToLower(r.Word())
		name, mapped := s.cfg.SeverityLabel(word)
		out = append(out, LabelRole{Role: "severity." + word, Label: name, Mapped: mapped, Exists: exists(name), Created: !mapped})
	}
	return out
}

func printLabelRoles(w io.Writer, roles []LabelRole) {
	width := 0
	for _, r := range roles {
		width = max(width, len(r.Role))
	}
	for _, r := range roles {
		label := r.Label
		if label == "" {
			label = "(none)"
		}
		source := "default"
		if r.Mapped {
			source = "mapped"
		}
		have := ""
		switch {
		case r.Exists == nil:
		case *r.Exists:
			have = "in the repository"
		case r.Created:
			have = "missing; created on first use"
		default:
			have = "MISSING"
		}
		fmt.Fprintf(w, "  %-*s  %-28s %-8s %s\n", width, r.Role, label, source, have)
	}
}

// labelsCreate makes every label the repository lacks. A default carries the
// color and description drover gives it on first use; a mapped label, which
// drover never makes on its own, gets a plain gray one, since the operator
// asked for it by running this.
func (s *session) labelsCreate(roles []LabelRole) error {
	made := 0
	for _, r := range roles {
		if r.Label == "" || r.Exists == nil || *r.Exists {
			continue
		}
		lb := s.labelToCreate(r)
		if err := gh.CreateLabel(s.labels(), lb); err != nil {
			return err
		}
		made++
		fmt.Printf("  ✓ created %s (%s)\n", lb.Name, r.Role)
	}
	if made == 0 {
		fmt.Println("nothing to create: the repository defines every label the mapping names")
	}
	return nil
}

func (s *session) labelToCreate(r LabelRole) gh.Label {
	table, key, _ := strings.Cut(r.Role, ".")
	switch table {
	case "state":
		for state, role := range stateRoles {
			if role == key {
				if lb, ok := s.stateLabel(state); ok && lb.Color != "" {
					return lb
				}
			}
		}
	case "severity":
		if lb, ok := s.severityLabel(sev.Of(key).Letter()); ok && lb.Color != "" {
			return lb
		}
	}
	return gh.Label{Name: r.Label, Color: "EDEDED", Description: strings.ReplaceAll(key, "-", " ")}
}

// labelsMap prints the [github] lines that rename labels: the project's
// current mapping with each change applied. Changes come from role=label
// arguments, or, with none on a terminal, from walking every role.
func (s *session) labelsMap(args []string, in io.Reader, out io.Writer) error {
	tables := map[string]map[string]string{
		"state":    copyMap(s.cfg.GitHub.StateLabels),
		"kind":     copyMap(s.cfg.GitHub.KindLabels),
		"severity": copyMap(s.cfg.GitHub.SeverityLabels),
	}
	roles := s.labelRoles(nil)
	switch {
	case len(args) > 0:
		for _, arg := range args {
			role, label, ok := strings.Cut(arg, "=")
			if !ok {
				return Refusal{fmt.Errorf("%q is not role=label: write state.in-progress=\"status: in progress\", or merged= for none", arg)}
			}
			full, err := resolveRole(roles, role)
			if err != nil {
				return err
			}
			table, key, _ := strings.Cut(full, ".")
			tables[table][key] = strings.TrimSpace(label)
		}
	case !interactive():
		return Refusal{fmt.Errorf("--map with no role=label prompts, and stdin is not a terminal: name each change, as in drover labels --map in-progress=\"status: in progress\"")}
	default:
		defined, err := gh.LabelNames(s.labels())
		if err != nil {
			return err
		}
		if err := walkRoles(roles, defined, tables, in, out); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "\nPaste under [github] in .drover.toml, replacing any of these keys already there:\n\n")
	for _, t := range []struct{ key, table string }{{"state_labels", "state"}, {"kind_labels", "kind"}, {"severity_labels", "severity"}} {
		if len(tables[t.table]) > 0 {
			fmt.Fprintf(out, "%s = %s\n", t.key, inlineTable(tables[t.table]))
		}
	}
	return nil
}

// resolveRole reads a role as typed: table.key, or a bare key no other table
// shares.
func resolveRole(roles []LabelRole, typed string) (string, error) {
	var hits []string
	for _, r := range roles {
		_, key, _ := strings.Cut(r.Role, ".")
		if r.Role == typed || key == typed {
			hits = append(hits, r.Role)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		names := make([]string, len(roles))
		for i, r := range roles {
			names[i] = r.Role
		}
		return "", Refusal{fmt.Errorf("%q is not a role drover labels (known: %s)", typed, strings.Join(names, ", "))}
	}
	return "", Refusal{fmt.Errorf("%q names more than one role (%s): write it as table.key", typed, strings.Join(hits, ", "))}
}

// walkRoles asks about each role in turn, offering the repository's labels
// whose names are closest to it.
func walkRoles(roles []LabelRole, defined []string, tables map[string]map[string]string, in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	for _, r := range roles {
		table, key, _ := strings.Cut(r.Role, ".")
		current := r.Label
		if current == "" {
			current = "(none)"
		}
		offer := closestLabels(key, defined, 5)
		fmt.Fprintf(out, "\n%s  now %s\n", r.Role, current)
		for i, l := range offer {
			fmt.Fprintf(out, "  %d) %s\n", i+1, l)
		}
		if _, err := fmt.Fprint(out, "  pick a number, type a label, - for none, Enter to keep: "); err != nil {
			return err
		}
		if !sc.Scan() {
			return sc.Err()
		}
		answer := strings.TrimSpace(sc.Text())
		switch answer {
		case "":
		case "-":
			tables[table][key] = ""
		default:
			if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(offer) {
				tables[table][key] = offer[n-1]
			} else {
				tables[table][key] = answer
			}
		}
	}
	return nil
}

// closestLabels ranks the repository's labels by how many of the role's words
// they share, with a few words other trackers use for the same state, and
// returns up to n that share any.
func closestLabels(role string, defined []string, n int) []string {
	words := strings.FieldsFunc(strings.ToLower(role), func(r rune) bool { return r == '-' || r == '_' })
	words = append(words, labelSynonyms[role]...)
	type scored struct {
		name  string
		score int
	}
	var hits []scored
	for _, l := range defined {
		low := strings.ToLower(l)
		score := 0
		for _, w := range words {
			if strings.Contains(low, w) {
				score++
			}
		}
		if score > 0 {
			hits = append(hits, scored{l, score})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].name < hits[j].name
	})
	var outNames []string
	for i := 0; i < len(hits) && i < n; i++ {
		outNames = append(outNames, hits[i].name)
	}
	return outNames
}

var labelSynonyms = map[string][]string{
	"draft":       {"triage", "needs", "new"},
	"ready":       {"todo", "accepted", "approved"},
	"in-progress": {"wip", "doing", "working"},
	"implemented": {"review", "pr"},
	"merged":      {"done", "fixed", "resolved"},
	"deferred":    {"wontfix", "later", "backlog"},
	"enhancement": {"improvement"},
	"feature":     {"enhancement", "request"},
	"critical":    {"p0", "urgent", "blocker"},
	"high":        {"p1", "priority"},
	"medium":      {"p2", "priority"},
	"low":         {"p3", "priority"},
}

func copyMap(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// inlineTable renders a map as a TOML inline table, keys sorted and every key
// quoted, since a role such as in-progress is not a bare key everywhere.
func inlineTable(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = strconv.Quote(k) + " = " + strconv.Quote(m[k])
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// labelsRelabel moves every issue carrying one of drover's own state labels
// onto the label the mapping names for that state, or onto none, then deletes
// each drover: label no issue carries any more. Under the mirror's defaults the
// two names are the same and nothing moves.
func (s *session) labelsRelabel() error {
	var legacy []string
	target := map[string]string{}
	for _, role := range config.StateRoles() {
		old := config.LegacyStatePrefix + role
		name, _ := s.cfg.StateLabel(role)
		if strings.EqualFold(name, old) {
			continue
		}
		legacy = append(legacy, old)
		target[old] = name
	}
	if len(legacy) == 0 {
		fmt.Println("nothing to relabel: the mapping writes drover's own state labels")
		return nil
	}
	index := gh.LoadMirror(s.labels(), legacy...)
	if !index.OK {
		return index.Reason()
	}
	moved := 0
	for _, is := range index.Issues {
		var add []gh.Label
		var remove []string
		for _, l := range is.Labels {
			to, ok := target[l]
			if !ok {
				continue
			}
			remove = append(remove, l)
			if to != "" && !slices.ContainsFunc(is.Labels, func(have string) bool { return strings.EqualFold(have, to) }) {
				add = append(add, s.relabelTarget(l, to))
			}
		}
		if len(remove) == 0 {
			continue
		}
		if err := gh.EditIssue(s.labels(), is.Number, add, remove, nil); err != nil {
			return err
		}
		moved++
		names := make([]string, len(add))
		for i, lb := range add {
			names[i] = lb.Name
		}
		now := strings.Join(names, ", ")
		if now == "" {
			now = "no state label"
		}
		fmt.Printf("  ✓ %s: %s, was %s\n", s.issueRefTo(os.Stdout, is.Number), now, strings.Join(remove, ", "))
	}
	fmt.Printf("%d %s relabeled\n", moved, plural(moved, "issue", "issues"))
	if index.Truncated(s.cfg.GitHub.PageLimit) {
		fmt.Printf("  ! the read hit the %d-issue page limit, so issues past it keep their labels and no label was deleted; run it again\n", s.cfg.GitHub.PageLimit)
		return nil
	}
	defined, err := gh.LabelNames(s.labels())
	if err != nil {
		return err
	}
	for _, old := range legacy {
		if !slices.Contains(defined, old) {
			continue
		}
		if err := gh.DeleteLabel(s.labels(), old); err != nil {
			return err
		}
		fmt.Printf("  ✓ deleted %s: no issue carries it\n", old)
	}
	return nil
}

// relabelTarget is the label a moved issue gets for one old drover: label.
func (s *session) relabelTarget(old, to string) gh.Label {
	role := strings.TrimPrefix(old, config.LegacyStatePrefix)
	for state, r := range stateRoles {
		if r == role {
			if lb, ok := s.stateLabel(state); ok {
				return lb
			}
		}
	}
	return gh.Label{Name: to}
}

func countTrue(flags ...bool) int {
	n := 0
	for _, f := range flags {
		if f {
			n++
		}
	}
	return n
}
