package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ravinald/drover/internal/backlog"
	"github.com/ravinald/drover/internal/config"
	"github.com/ravinald/drover/internal/gh"
	"github.com/ravinald/drover/internal/gitcmd"
	"github.com/ravinald/drover/internal/lease"
	"github.com/ravinald/drover/internal/ledger"
	"github.com/ravinald/drover/internal/sev"
	"github.com/spf13/cobra"
)

var (
	migrateTo    string
	migrateAdopt string
	migrateApply bool
)

// cmdMigrate is the Cmd of the body rows migrate writes. It changes no
// requirement, so a pass recorded before it still stands.
const cmdMigrate = "migrate"

var migrateCmd = &cobra.Command{
	Use:   "migrate --to <mode> [--adopt all|<id>,...] [--apply]",
	Short: "Move a project between tracker modes: local, hybrid, synced.",
	Long: `A project's tracker mode is [github] mode: local keeps work in the backlog
alone, hybrid keeps drover's ids beside the tracker's, and synced numbers each
new item by its issue, GH<n> for #<n>. Moving between them is an ordinary event,
and this is the command for it.

It never writes .drover.toml. No TOML round-trip keeps a config's hand-written
comments, the same reason drover config has no --write, so migrate prints the
lines to paste, and --apply refuses until the loaded config already names the
target mode. The paste is the decision; migrate does the data.

Without --apply it reads and reports: the config lines, the labels the
repository lacks, and what adoption would do to each item. With it:

  to synced    creates each namespace kind and severity label the repository
               lacks, then adopts each item --adopt names. Adopting renames an
               unmerged item that already names an issue to GH<n>, writes its
               kind key, appends a rename row to the ledger so every earlier
               row follows the item, rewrites each deps line naming the old id,
               and labels the issue without writing its body.
  from synced  renames nothing: GH ids stay valid in every mode. New items take
               namespace ids again, and drover stops keeping the issues'
               labels in step unless [backlog] mirror = "github".
  to hybrid    nothing beyond the config.

Adoption refuses an item, naming why, when it has merged (its history keeps its
id), when its branch exists or a pull request was opened for it (rename it and
the branch name it renders no longer matches), and when it names no issue. An
item without an issue keeps its id; new work goes through new --issue-body.

Nothing runs while a drover lease is held in this checkout: a drive renders
branch names from the ids migrate would change.`,
	Example: `  drover migrate --to synced                    # the paste and the plan, nothing written
  drover migrate --to synced --adopt all --apply
  drover migrate --to synced --adopt B231,B232 --apply
  drover migrate --to hybrid --apply            # leaving synced: no renames`,
	Args: cobra.NoArgs,
	RunE: func(_ *cobra.Command, _ []string) error {
		if !slices.Contains(config.Modes(), migrateTo) {
			return Refusal{fmt.Errorf("--to is %q (known: %s)", migrateTo, strings.Join(config.Modes(), ", "))}
		}
		s, err := open()
		if err != nil {
			return err
		}
		if migrateAdopt != "" && migrateTo != config.ModeSynced {
			return Refusal{fmt.Errorf("--adopt renames items into GH ids, which only --to synced does")}
		}
		paste := s.migratePaste(migrateTo)
		if len(paste) > 0 {
			fmt.Printf("paste into .drover.toml (migrate never writes it):\n\n")
			for _, l := range paste {
				fmt.Printf("  %s\n", l)
			}
			fmt.Println()
		}
		plan, err := s.migratePlan(migrateTo, migrateAdopt)
		if err != nil {
			return err
		}
		plan.print(s)
		if !migrateApply {
			fmt.Printf("\nnothing written; --apply does the above once the config names mode %q\n", migrateTo)
			return nil
		}
		if s.cfg.TrackerMode() != migrateTo {
			return Refusal{fmt.Errorf("the config resolves to mode %q, not %q: paste the lines above, then run --apply again", s.cfg.TrackerMode(), migrateTo)}
		}
		if err := s.migrateFree(); err != nil {
			return err
		}
		return s.applyMigration(plan)
	},
}

// migratePaste is the config lines target needs and the config lacks.
func (s *session) migratePaste(target string) []string {
	var out []string
	if s.cfg.TrackerMode() != target {
		// Named rather than printed as a table header: most projects already
		// have a [github] table, and a second header is a TOML error.
		out = append(out, fmt.Sprintf("mode = %q   # under [github]", target))
	}
	if target != config.ModeSynced {
		return out
	}
	if s.cfg.Backlog.Mirror == config.MirrorGitHub {
		out = append(out, `# and remove from [backlog]: mirror = "github"`)
	}
	var missing []string
	for _, key := range []string{backlog.KeyIssue, backlog.KeyKind} {
		if !s.cfg.Known(key) {
			missing = append(missing, fmt.Sprintf("%q", key))
		}
	}
	if len(missing) > 0 {
		out = append(out, "# and add to [frontmatter] optional: "+strings.Join(missing, ", "))
	}
	if s.cfg.RegisterBackend() != config.BackendGitHub {
		out = append(out, "# and remove "+s.cfg.RegisterDeclaration()+": synced needs the tracker")
	}
	return out
}

// adoption is one item's fate under --adopt.
type adoption struct {
	it     backlog.Item
	to     backlog.ID
	kind   string
	refuse string
}

// migration is what --apply would do, computed without writing.
type migration struct {
	target string
	// labels are the repository labels synced needs and the repository lacks.
	labels    []gh.Label
	labelNote string
	adopt     []adoption
	// keep are unmerged items under a namespace id that keep it.
	keep []string
	gh   int
}

func (s *session) migratePlan(target, adopt string) (migration, error) {
	m := migration{target: target}
	for _, it := range s.backlog.Items {
		if it.ID.Prefix == config.TrackerPrefix {
			m.gh++
		}
	}
	if target != config.ModeSynced {
		return m, nil
	}
	if s.cfg.RegisterBackend() == config.BackendGitHub && gh.Available() {
		defined, err := gh.LabelNames(s.labels())
		if err != nil {
			m.labelNote = err.Error()
		} else {
			m.labels = s.missingLabels(defined)
		}
	}
	var want []string
	all := adopt == "all"
	if adopt != "" && !all {
		for _, id := range strings.Split(adopt, ",") {
			if id = strings.TrimSpace(id); id != "" {
				want = append(want, id)
			}
		}
	}
	for _, id := range want {
		if _, err := s.item(id); err != nil {
			return m, Refusal{fmt.Errorf("--adopt names %s: %w", id, err)}
		}
	}
	for _, it := range s.backlog.Items {
		id := it.ID.Bare()
		if it.ID.Prefix == config.TrackerPrefix || s.done(id) {
			continue
		}
		named := all || slices.Contains(want, id)
		if !named {
			s.keepNote(&m, it)
			continue
		}
		a := s.adoptable(it)
		if all && a.refuse != "" && issueOf(it) == 0 {
			s.keepNote(&m, it)
			continue
		}
		m.adopt = append(m.adopt, a)
	}
	// A merged item named by hand is refused by name, not passed over in
	// silence: the operator asked for it.
	for _, id := range want {
		if s.done(id) {
			it, _ := s.item(id)
			m.adopt = append(m.adopt, adoption{it: it, refuse: "it has merged, and its history keeps its id"})
		}
	}
	return m, nil
}

func (s *session) keepNote(m *migration, it backlog.Item) {
	m.keep = append(m.keep, it.ID.Bare())
}

// adoptable decides one item, refusing for the first reason that holds.
func (s *session) adoptable(it backlog.Item) adoption {
	id := it.ID.Bare()
	a := adoption{it: it, kind: s.kindOf(it)}
	n := issueOf(it)
	switch {
	case n == 0:
		a.refuse = "it names no issue"
		return a
	case a.kind == "":
		a.refuse = "it has no kind to record"
		return a
	}
	if pr, _ := s.ledger.PR(id); pr != 0 {
		a.refuse = fmt.Sprintf("pull request #%d was opened for it", pr)
		return a
	}
	if b := s.ledger.Branch(id); b != "" {
		a.refuse = fmt.Sprintf("its branch %s is recorded", b)
		return a
	}
	if branch, err := s.branchFor(it); err == nil && branch != "" && s.cfg.Git.On() {
		if gitcmd.Command(s.cfg.Root, "show-ref", "--quiet", "--verify", "refs/heads/"+branch).Run() == nil {
			a.refuse = fmt.Sprintf("its branch %s exists", branch)
			return a
		}
	}
	a.to = backlog.ID{Prefix: config.TrackerPrefix, Num: n}
	if path, ok := s.bodyPath(a.to); ok {
		a.refuse = fmt.Sprintf("%s is already written at %s", a.to.Bare(), rel(s.cfg.Root, path))
		return a
	}
	if path, ok := s.shelf.Path(a.to); ok {
		a.refuse = fmt.Sprintf("%s is shelved at %s", a.to.Bare(), rel(s.cfg.Root, path))
	}
	return a
}

// missingLabels are the kind and severity labels synced applies that the
// repository does not define.
func (s *session) missingLabels(defined []string) []gh.Label {
	has := func(name string) bool {
		return slices.ContainsFunc(defined, func(l string) bool { return strings.EqualFold(l, name) })
	}
	var out []gh.Label
	for _, prefix := range s.cfg.NamespacePrefixes() {
		kind := s.cfg.IDs.Namespaces[prefix]
		if !has(kind) {
			out = append(out, gh.Label{Name: kind, Color: "1D76DB", Description: "drover kind " + kind + "; GH items of this kind carry it"})
		}
	}
	for _, r := range sev.Ranks() {
		if lb, ok := s.severityLabel(r.Letter()); ok && !has(lb.Name) {
			out = append(out, lb)
		}
	}
	return out
}

func (m migration) print(s *session) {
	fmt.Printf("mode: %s now, %s after\n", s.cfg.TrackerMode(), m.target)
	if m.target != config.ModeSynced {
		if m.gh > 0 {
			fmt.Printf("  %d GH item(s) keep their ids; new items take namespace ids again\n", m.gh)
			if s.cfg.BacklogMirror() != config.MirrorGitHub {
				fmt.Printf("  drover stops keeping their issues' drover:* labels and open state in step\n")
			}
		}
		return
	}
	switch {
	case m.labelNote != "":
		fmt.Printf("  labels: not read (%s)\n", m.labelNote)
	case len(m.labels) == 0:
		fmt.Printf("  labels: the repository defines every kind and severity label\n")
	default:
		names := make([]string, len(m.labels))
		for i, lb := range m.labels {
			names[i] = lb.Name
		}
		fmt.Printf("  labels to create: %s\n", strings.Join(names, ", "))
	}
	for _, a := range m.adopt {
		if a.refuse != "" {
			fmt.Printf("  %-6s keeps its id: %s\n", a.it.ID.Bare(), a.refuse)
			continue
		}
		fmt.Printf("  %-6s -> %s  (kind %s, issue #%d labeled)\n", a.it.ID.Bare(), a.to.Bare(), a.kind, a.to.Num)
	}
	if len(m.keep) > 0 {
		fmt.Printf("  unchanged: %s\n", strings.Join(m.keep, " "))
	}
}

// migrateFree refuses while anything holds this checkout's lease. Unlike
// leaseFree it refuses a drive too: a drive renders branch names from ids, and
// a rename under it would strand the branch it is about to push.
func (s *session) migrateFree() error {
	path, err := s.leasePath()
	if err != nil {
		return err
	}
	l, busy, err := lease.Read(path)
	if err != nil {
		return err
	}
	if busy {
		return leaseRefusal(lease.Held{Lease: l, Payload: l.PID != 0})
	}
	return nil
}

func (s *session) applyMigration(m migration) error {
	for _, lb := range m.labels {
		if err := gh.CreateLabel(s.labels(), lb); err != nil {
			return err
		}
		fmt.Printf("  ✓ label %s created\n", lb.Name)
	}
	for _, a := range m.adopt {
		if a.refuse != "" {
			continue
		}
		// An earlier adoption may have rewritten this item's deps line or
		// moved an item it names, so each one starts from the tree as it is.
		if err := s.reload(); err != nil {
			return err
		}
		it, err := s.item(a.it.ID.Bare())
		if err != nil {
			return err
		}
		a.it = it
		if err := s.adopt(a); err != nil {
			return fmt.Errorf("%s: %w", a.it.ID.Bare(), err)
		}
	}
	return nil
}

// adopt renames one item to its issue's number. The issue is read before
// anything moves, so a tracker nobody can reach leaves the item as it was. The
// file moves before the rename row is written, and moves back if the row will
// not write: either order leaves a window, and this one never leaves a ledger
// pointing at a file that is not there.
func (s *session) adopt(a adoption) error {
	old := a.it.ID.Bare()
	issue, err := gh.View(s.labels(), a.to.Num)
	if err != nil {
		return err
	}
	lines, err := bodyLines(a.it.Path)
	if err != nil {
		return err
	}
	if lines, err = setFrontmatter(lines, backlog.KeyKind, a.kind, s.cfg.DeclaredKeys()); err != nil {
		return err
	}
	slug := strings.TrimPrefix(filepath.Base(a.it.Path), a.it.ID.Stem())
	newPath := filepath.Join(filepath.Dir(a.it.Path), a.to.Stem()+slug)
	if err := os.Rename(a.it.Path, newPath); err != nil {
		return err
	}
	if err := s.record(ledger.Row{ID: old, RenamedTo: a.to.Bare()}); err != nil {
		if back := os.Rename(newPath, a.it.Path); back != nil {
			return fmt.Errorf("the rename row would not write (%w), and %s would not move back: %v", err, rel(s.cfg.Root, newPath), back)
		}
		return fmt.Errorf("the rename row would not write, so the body is back at %s: %w", rel(s.cfg.Root, a.it.Path), err)
	}
	moved := a.it
	moved.ID, moved.Path = a.to, newPath
	if err := s.writeBody(moved, cmdMigrate, lines); err != nil {
		return err
	}
	fmt.Printf("  ✓ %s -> %s  %s\n", old, a.to.Bare(), rel(s.cfg.Root, newPath))
	for _, dep := range s.backlog.Items {
		deps := dep.Deps()
		i := slices.Index(deps, old)
		if i < 0 {
			continue
		}
		deps[i] = a.to.Bare()
		dl, err := bodyLines(dep.Path)
		if err != nil {
			return err
		}
		if dl, err = setFrontmatter(dl, backlog.KeyDeps, strings.Join(deps, " "), s.cfg.DeclaredKeys()); err != nil {
			return err
		}
		if err := s.writeBody(dep, cmdMigrate, dl); err != nil {
			return err
		}
		fmt.Printf("    %s now waits on %s\n", dep.ID.Bare(), a.to.Bare())
	}
	// Read back so the ledger folds the item's rows under its new id.
	if err := s.reload(); err == nil {
		if it, err := s.item(a.to.Bare()); err == nil {
			moved = it
		}
	}
	state, _ := s.workState(moved, s.cfg.LogDir())
	s.adoptIssue(issue, a.kind, a.it.Get(s.cfg.Severity.Key), state)
	return nil
}

func init() {
	migrateCmd.Flags().StringVar(&migrateTo, "to", "", "the mode to move to: local, hybrid or synced (required)")
	migrateCmd.Flags().StringVar(&migrateAdopt, "adopt", "", "under --to synced: all, or a comma-separated list of ids to rename to their issue's GH id")
	migrateCmd.Flags().BoolVar(&migrateApply, "apply", false, "write; without it migrate only reports")
	_ = migrateCmd.MarkFlagRequired("to")
	root.AddCommand(migrateCmd)
}
