package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ravinald/drover/internal/backlog"
	"github.com/ravinald/drover/internal/ledger"
	"github.com/ravinald/drover/internal/prompts"
	"github.com/spf13/cobra"
)

var (
	invariantFile   string
	invariantRemove int
	invariantReason string
)

var invariantCmd = &cobra.Command{
	Use:   "invariant <id> (-f <file> | --remove <n> --reason <why>)",
	Short: "Record an invariant this code must hold, for every pass after this one.",
	Long: `An item body carries three things and only this one accumulates.

The numbered requirements are the contract and are frozen once written: ` + "`request-changes`" + `
refuses a write that would change their count, because a reviewer who can edit
them while auditing against them is auditing a target they moved. The ` + "`" + prompts.ChangesHeading + "`" + `
section is replaced every pass, because the next run reads it as current
instructions and cannot tell a closed finding from an open one.

So a property the third round discovered had nowhere to live. It went back to
the branch as a finding, the fix closed the case that exposed it, and the fourth
round's request-changes replaced the text that named it. The next run meets the same
guarantee as a fresh surprise and trades one violation of it for another, which
is the shape of a review loop that converges without terminating.

invariant writes under ` + "`" + prompts.GuaranteeHeading + "`" + `, appending rather than replacing, and
it touches nothing else in the file. Both prompts render the section above the
findings: the implementing agent reads what must stay true before it reads what
broke, and the reviewer gets a checklist that grows as the layer's shape is
learned.

Write a property, not a defect. "Replacing the object preserves the mode an
operator set" is a guarantee; "the fix dropped the mode to 0644" is the finding
that taught it, and that one belongs in request-changes.

--remove takes one out, by its place among the section's top-level bullets
counted from 1, and is the operator's: a session drover launched cannot remove
what a review wrote. It keeps the removed text and the reason beside the saved
reports and records the write, so the body needs no ` + "`touch`" + ` afterwards. Use it
for an invariant about the run's report or process rather than the product,
which lets every later pass send the branch back over paperwork.`,
	Example: `  drover invariant B1 -f invariants.md
  printf -- '- A failed write leaves no partial object.\n' | drover invariant B1 -f -

  drover run B1 --dry-run | grep -A20 'Invariants'   # what the next run will read
  drover invariant B1 --remove 3 --reason "governs the report, not the product"

Safety: local writes. Appends to one section of the item body, refuses to change
the numbered requirements, appends a body digest row to the ledger, and reaches
no tracker. --remove also writes the removed text to one file beside the saved
reports.`,
	Args: cobra.ExactArgs(1),
	RunE: func(_ *cobra.Command, args []string) error {
		s, err := open()
		if err != nil {
			return err
		}
		it, err := s.item(args[0])
		if err != nil {
			return err
		}
		if invariantRemove != 0 || invariantReason != "" {
			return s.removeInvariant(it)
		}
		if invariantFile == "" {
			return Refusal{fmt.Errorf("invariant needs the property: -f <file>, or -f - for stdin")}
		}
		text, err := readEvidence(invariantFile, os.Stdin)
		if err != nil {
			return err
		}
		if strings.TrimSpace(text) == "" {
			return Refusal{fmt.Errorf("%s is empty: a guarantee nobody wrote down is one the next pass rediscovers", invariantFile)}
		}

		raw, err := os.ReadFile(it.Path)
		if err != nil {
			return err
		}
		head, body, err := splitFrontmatter(string(raw))
		if err != nil {
			return fmt.Errorf("%s: %w", it.Path, err)
		}

		// Demoted for request-changes' reason: a top-level "N." anywhere in the body is
		// parsed as a requirement, so a numbered list of guarantees would enter
		// the contract the review audits against.
		section, demoted, sunk := demoteEvidence(strings.TrimSpace(text))
		next := appendSection(body, section)

		before := len(it.Requirements())
		after := len(backlog.Item{Body: next}.Requirements())
		if before != after {
			return Refusal{fmt.Errorf(
				"refusing to write: the body has %d numbered requirements and this would leave %d. "+
					"The requirements are the contract; a guarantee goes below the heading as prose or bullets", before, after)}
		}

		written := []byte(head + next + "\n")
		if err := os.WriteFile(it.Path, written, 0o600); err != nil {
			return fmt.Errorf("write %s: %w", it.Path, err)
		}
		if err := s.wroteBody(it.ID.Bare(), ledger.CmdInvariant, written); err != nil {
			return err
		}
		fmt.Printf("recorded against %s -> %s (%d requirement(s) unchanged)\n",
			it.ID.Bare(), rel(s.cfg.Root, it.Path), after)
		reportDemotions(demoted, sunk)
		fmt.Printf("Every pass after this one reads it: drover run %s --dry-run\n", it.ID.Bare())
		return nil
	},
}

// appendSection adds body under the guarantee heading, keeping whatever is
// already there. The mirror of spliceSection, which replaces.
//
// A new section lands above the review heading rather than at the end of the
// file, so the properties that must hold are read before the findings that
// broke them. Absent that heading it goes last, which is where a body with no
// sections at all wants it.
func appendSection(text, body string) string {
	heading, before := prompts.GuaranteeHeading, prompts.ChangesHeading
	lines := strings.Split(text, "\n")
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == heading {
			start = i
			break
		}
	}
	if start < 0 {
		section := heading + "\n\n" + body
		for i, l := range lines {
			if strings.TrimSpace(l) == before {
				out := append([]string{}, lines[:i]...)
				out = append(out, strings.Split(section, "\n")...)
				out = append(out, "")
				out = append(out, lines[i:]...)
				return strings.TrimRight(strings.Join(out, "\n"), "\n")
			}
		}
		return strings.TrimRight(text, "\n") + "\n\n" + section
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "## ") {
			end = i
			break
		}
	}
	kept := strings.TrimRight(strings.Join(lines[start:end], "\n"), "\n")
	out := append([]string{}, lines[:start]...)
	out = append(out, strings.Split(kept+gap(kept, body)+body, "\n")...)
	if end < len(lines) {
		out = append(out, "")
		out = append(out, lines[end:]...)
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n")
}

// gap is the separator between what a section already holds and what is being
// added: one newline when both sides are bullets, so a section built up over
// four passes stays one list rather than four.
func gap(kept, body string) string {
	if bullet(lastLine(kept)) && bullet(firstLine(body)) {
		return "\n"
	}
	return "\n\n"
}

func bullet(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ")
}

func firstLine(text string) string { return strings.SplitN(text, "\n", 2)[0] }

func lastLine(text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	return lines[len(lines)-1]
}

// removeInvariant is --remove: one top-level bullet out of the guarantee
// section, the operator's step.
func (s *session) removeInvariant(it backlog.Item) error {
	if err := operatorStep("invariant --remove",
		"an invariant is what every later pass audits against, so taking one away is the operator's decision"); err != nil {
		return err
	}
	switch {
	case invariantFile != "":
		return Refusal{fmt.Errorf("-f and --remove are two commands: record a property or remove one, not both")}
	case invariantRemove < 1:
		return Refusal{fmt.Errorf("--remove needs the invariant's place in the section, counted from 1")}
	case strings.TrimSpace(invariantReason) == "":
		return Refusal{fmt.Errorf("--remove needs --reason: the next reader of %s sees a property gone and nothing else", it.ID.Bare())}
	}
	raw, err := os.ReadFile(it.Path)
	if err != nil {
		return err
	}
	head, body, err := splitFrontmatter(string(raw))
	if err != nil {
		return fmt.Errorf("%s: %w", it.Path, err)
	}
	items := guaranteeItems(body)
	if invariantRemove > len(items) {
		return Refusal{fmt.Errorf("%s has %d invariant(s) under %s, so there is no %d:\n%s",
			it.ID.Bare(), len(items), prompts.GuaranteeHeading, invariantRemove, numberedItems(body, items))}
	}
	gone := items[invariantRemove-1]
	removed := strings.TrimSpace(strings.Join(strings.Split(body, "\n")[gone.start:gone.end], "\n"))
	next := cutItem(body, gone)
	before := len(it.Requirements())
	if after := len(backlog.Item{Body: next}.Requirements()); before != after {
		return Refusal{fmt.Errorf("refusing to write: the body has %d numbered requirements and this would leave %d", before, after)}
	}
	kept, err := s.keepRemovedInvariant(it, removed, invariantReason)
	if err != nil {
		return err
	}
	written := []byte(head + next + "\n")
	if err := os.WriteFile(it.Path, written, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", it.Path, err)
	}
	keptRel := rel(s.cfg.Root, kept)
	row := ledger.BodyRow(it.ID.Bare(), bodySum(written), s.author(ledger.CmdInvariantRemove))
	row.Note = invariantReason + " (kept: " + keptRel + ")"
	if err := s.record(row); err != nil {
		return err
	}
	fmt.Printf("removed invariant %d from %s:\n%s\n", invariantRemove, it.ID.Bare(), removed)
	fmt.Printf("kept: %s\n", keptRel)
	return nil
}

// bulletSpan is one top-level bullet of the guarantee section, as body line indexes
// [start, end).
type bulletSpan struct{ start, end int }

// guaranteeItems is each top-level bullet under the guarantee heading, with the
// indented lines that continue it. Prose in the section is no bullet's and
// cannot be removed by number, so an unindented line ends the item before it.
func guaranteeItems(body string) []bulletSpan {
	lines := strings.Split(body, "\n")
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == prompts.GuaranteeHeading {
			start = i
			break
		}
	}
	if start < 0 {
		return nil
	}
	var items []bulletSpan
	open := -1
	closeAt := func(end int) {
		if open < 0 {
			return
		}
		for end > open+1 && strings.TrimSpace(lines[end-1]) == "" {
			end--
		}
		items = append(items, bulletSpan{open, end})
		open = -1
	}
	i := start + 1
	for ; i < len(lines) && !strings.HasPrefix(lines[i], "## "); i++ {
		l := lines[i]
		switch {
		case strings.HasPrefix(l, "- "), strings.HasPrefix(l, "* "):
			closeAt(i)
			open = i
		case strings.TrimSpace(l) == "", strings.HasPrefix(l, " "), strings.HasPrefix(l, "\t"):
		default:
			closeAt(i)
		}
	}
	closeAt(i)
	return items
}

// cutItem removes one item, and the heading with it when the section holds
// nothing else, so an emptied section does not render as a promise of
// properties with none beneath it.
func cutItem(body string, it bulletSpan) string {
	lines := strings.Split(body, "\n")
	out := append(append([]string{}, lines[:it.start]...), lines[it.end:]...)
	for i, l := range out {
		if strings.TrimSpace(l) != prompts.GuaranteeHeading {
			continue
		}
		end := i + 1
		for end < len(out) && !strings.HasPrefix(out[end], "## ") {
			if strings.TrimSpace(out[end]) != "" {
				return strings.TrimRight(strings.Join(out, "\n"), "\n")
			}
			end++
		}
		out = append(out[:i], out[end:]...)
		break
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n")
}

// numberedItems renders the section's bullets as --remove numbers them.
func numberedItems(body string, items []bulletSpan) string {
	lines := strings.Split(body, "\n")
	var b strings.Builder
	for n, it := range items {
		line := strings.TrimSpace(lines[it.start])
		fmt.Fprintf(&b, "  %d. %s\n", n+1, strings.TrimSpace(line[2:]))
	}
	return b.String()
}

// keepRemovedInvariant writes a removed invariant and its reason beside the
// saved reports, numbered past any already there.
func (s *session) keepRemovedInvariant(it backlog.Item, text, reason string) (string, error) {
	dir := s.cfg.Abs(s.cfg.Paths.Reports)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	n := 1
	path := ""
	for {
		path = filepath.Join(dir, fmt.Sprintf("%s-%s.invariant-removed-%d.md", it.ID.Stem(), it.Slug, n))
		if !fileExists(path) {
			break
		}
		n++
	}
	doc := fmt.Sprintf("# %s invariant removed %d · %s\n\nReason: %s\n\n%s\n", it.ID.Bare(), n, ledger.Today(), reason, text)
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func init() {
	invariantCmd.Flags().StringVarP(&invariantFile, "file", "f", "",
		"the guarantee to record, or - for stdin")
	invariantCmd.Flags().IntVar(&invariantRemove, "remove", 0,
		"remove the invariant at this place in the section, counted from 1 (operator only)")
	invariantCmd.Flags().StringVar(&invariantReason, "reason", "",
		"why --remove takes it out (required with --remove)")
	root.AddCommand(invariantCmd)
}
