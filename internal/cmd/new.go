package cmd

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/ravinald/drover/internal/backlog"
	"github.com/ravinald/drover/internal/config"
	"github.com/ravinald/drover/internal/gh"
	"github.com/ravinald/drover/internal/ledger"
	"github.com/ravinald/drover/internal/sev"
	"github.com/spf13/cobra"
)

var (
	newSev       string
	newFoundIn   string
	newFile      string
	newIssueBody string
	newContinues string
)

var newCmd = &cobra.Command{
	Use:   "new <kind> <title> [-f <file>] [--issue-body <file> | --continues <id>]",
	Short: "Write a scaffolded item, opening its issue first when the project tracks one.",
	Long: `Allocates the next free id in the namespace matching <kind> and writes a
scaffold there: the frontmatter this project declares, the stop marker, and an
empty numbered list for a human to fill in.

It is ` + "`drover intake`" + ` without the issue. A project with no tracker had no way to
create an item at all before this, and a project with one still wants it: work
that starts as a decision rather than as a bug report has no issue to take in.

The scaffold is not runnable. ` + "`run`" + ` refuses it and so does ` + "`--dry-run`" + `, until a
human writes the requirements and runs ` + "`drover accept`" + `. That is the same boundary
intake's scaffolds sit behind, for the same reason: a numbered list nobody wrote
is a checklist nobody can falsify.

-f writes a description into the scaffold, below the stop marker and the
--found-in line and above the placeholder prose: the file and line, the command
that reproduces the defect with its actual output, and what is wrong. A review
finding filed without one leaves its description in the audit note of the item
under review, which nobody reads when writing the new item's requirements. The
marker stays, so the item is no more runnable than without it. An empty text is
refused, and so is one carrying the stop marker, which would survive accept
deleting the first.

--issue-body opens the item's tracker issue first, from a file holding the
text everyone on the tracker reads: public, so nothing private, and usually far
shorter than the item. drover reads the repository's labels and its
.github/ISSUE_TEMPLATE live, picks the template whose labels carry <kind>,
refuses text that leaves a required form field unanswered, and opens the issue
with the template's labels, the kind label, and the severity label. Then it
writes the item, naming the issue.

Under [github] mode = "synced" the flag is required, unless --continues names
the issue instead, and the item takes the issue's number: issue #340 is GH340.
Under hybrid it is optional and the item keeps a namespace id. A project with
no tracker refuses it. When the tracker refuses, nothing is written on either
side; when the issue opens and the body then cannot be written, the refusal
names the issue and the intake that recovers it.

--continues names a merged item whose issue still has work in it: the issue was
reopened, or the item recorded it partial. A merged item's requirements are
what its audit measured, so the work left is a new item rather than an amend,
and the old one keeps its history. The issue is the old item's issue key, else
the one issue its closes key names, else the one of several it recorded
partial; several with none recorded partial is refused, naming the drover
resolve that settles it. The new item names that issue, its body names the item
it continues, and its origin row records the link, which show prints on both.
Under synced it is numbered by the issue as well, with a successor number: the
first item on #450 is GH450 and the next GH450.1, and the issue gets its state
label, plus the kind and severity labels where it lacks them, without its body
being written. No issue is opened, so --issue-body is refused beside it, and so
is --found-in, which names where a different defect was found.`,
	Example: `  drover new bug "the resolver drops a trailing dot"
  drover new feature "publish a release binary" --sev H
  drover new bug "a retry skips cached entries" --found-in F12 -f -       # a gap in merged F12, described on stdin

  Then write the requirements and accept them:
    $EDITOR .drover/backlog/B14-the-resolver-drops-a-trailing-dot.md
    drover accept B14

  drover new bug "sign-in fails behind a proxy" --issue-body issue.md         # issue first, then GH<n>
  drover new feature "hosts with no fetch in the window" --continues GH450        # GH450.1, on #450

  --sev seeds the frontmatter rank. Omitted, a bug scaffolds M and everything
  else scaffolds unranked, which is what intake does with an issue the tracker
  never ranked.`,
	Args: cobra.ExactArgs(2),
	RunE: func(_ *cobra.Command, args []string) error {
		s, err := open()
		if err != nil {
			return err
		}
		// A scaffold whose marker nothing reads is an item that runs with two
		// empty numbered lines, which is the state the marker exists to prevent.
		if err := s.markerConfigured(); err != nil {
			return err
		}
		kind, title := args[0], args[1]
		if strings.TrimSpace(title) == "" {
			return Refusal{fmt.Errorf("the title is empty, and it is what names the file")}
		}
		// Refused rather than recorded, for the reason `follow-up` refuses one: a
		// rank the vocabulary does not know ranks last everywhere it is read, so
		// a typo files a critical item that sorts below every ranked one.
		if newSev != "" && sev.Of(newSev) == sev.Unranked {
			return Refusal{fmt.Errorf("unknown severity %q (known: %s)",
				newSev, strings.Join(sev.Letters(), ", "))}
		}

		byKind := map[string]string{}
		for prefix, k := range s.cfg.IDs.Namespaces {
			byKind[k] = prefix
		}
		prefix, ok := byKind[kind]
		if !ok {
			return Refusal{fmt.Errorf("unknown kind %q (declared: %s)",
				kind, strings.Join(sortedKeys(byKind), ", "))}
		}

		slug := slugify(title)
		if slug == "" {
			return Refusal{fmt.Errorf("the title yields no filename component: %q", title)}
		}
		rank := newSev
		if rank == "" {
			rank = seedSeverity(kind, "")
		} else {
			rank = sev.Of(rank).Letter()
		}
		var foundTitle string
		prior, err := s.continued()
		if err != nil {
			return err
		}
		if newFoundIn != "" {
			found, err := s.item(newFoundIn)
			if err != nil {
				return err
			}
			if err := s.refuseUnmerged("new --found-in", found.ID.Bare()); err != nil {
				return err
			}
			newFoundIn, foundTitle = found.ID.Bare(), found.Title()
		}
		description, err := s.newDescription()
		if err != nil {
			return err
		}
		issueText, err := s.newIssueText()
		if err != nil {
			return err
		}
		seed := map[string]string{s.cfg.Severity.Key: rank}
		mintNum := 0
		if prior != nil {
			if n := s.leftIssue(*prior); n != 0 {
				seed["issue"] = strconv.Itoa(n)
				if s.cfg.Synced() {
					prefix, mintNum = config.TrackerPrefix, n
				}
			}
		}
		if issueText != "" {
			n, err := s.openItemIssue(issueDraft{Kind: kind, Title: title, Body: issueText, Rank: rank})
			if err != nil {
				return err
			}
			fmt.Printf("opened issue %s\n", s.issueRefTo(os.Stdout, n))
			seed["issue"] = fmt.Sprintf("%d", n)
			if s.cfg.Synced() {
				prefix, mintNum = config.TrackerPrefix, n
			}
		}
		body := s.scaffoldBody(kind, title, seed)
		origin := ledger.Origin{Cmd: "new"}
		if n := seed["issue"]; n != "" {
			origin.Issue, _ = strconv.Atoi(n)
		}
		if newFoundIn != "" {
			body = withProvenance(body, newFoundIn, foundTitle)
			origin.FoundIn = newFoundIn
		}
		if prior != nil {
			body = aboveRole(body, fmt.Sprintf(continuesFormat, prior.ID.Bare(), prior.Title())+"\n\n")
			origin.Continues = prior.ID.Bare()
		}
		if description != "" {
			body = aboveRole(body, description+"\n\n")
		}
		id, path, err := s.mint(prefix, mintNum, slug, body, origin, nil)
		if err != nil {
			if n := seed["issue"]; n != "" && issueText != "" {
				return fmt.Errorf("issue #%s is open and its item was not written: %w.\n"+
					"drover intake %s writes the item from it", n, err, n)
			}
			return err
		}

		fmt.Printf("\nscaffolded %s -> %s  (%s)\n\n", id.Bare(), rel(s.cfg.Root, path), kind)
		if newFoundIn != "" {
			fmt.Printf("  found while working %s, which the body now names\n\n", newFoundIn)
		}
		if prior != nil {
			fmt.Printf("  continues %s, which the body now names; %s keeps its history\n\n", prior.ID.Bare(), prior.ID.Bare())
			if s.cfg.Synced() && mintNum != 0 {
				if issue, err := gh.View(s.labels(), mintNum); err != nil {
					mirrorWarn("issue %s was not labeled: %v", s.issueRefTo(os.Stderr, mintNum), err)
				} else {
					s.adoptIssue(issue, kind, rank, stateScaffold)
				}
			}
		}
		for _, dir := range s.topDirs(body) {
			fmt.Printf("  note: %s\n\n", dirNote(id.Bare(), dir))
		}
		fmt.Printf("NEXT — a human writes the numbered requirements:\n")
		fmt.Printf("  $EDITOR %s\n", rel(s.cfg.Root, path))
		fmt.Printf("  drover accept %s\n", id.Bare())
		fmt.Printf("  drover run %s --dry-run\n", id.Bare())
		return nil
	},
}

// continuesFormat is the line --continues writes above the role, so the run
// that picks the item up reads which merged work it builds on.
const continuesFormat = "Continues %s, %s, whose issue still has work in it."

// continued reads --continues: the merged item named, or nil without the flag.
// An unmerged item's remaining work belongs on its own branch. Under synced
// the successor's number is the issue's, so an item naming no issue has
// nothing to number it by.
func (s *session) continued() (*backlog.Item, error) {
	if newContinues == "" {
		return nil, nil
	}
	if newFoundIn != "" {
		return nil, Refusal{fmt.Errorf("--continues and --found-in name different things: the first an item whose issue has work left, the second where a separate defect was found. Pass one")}
	}
	if newIssueBody != "" {
		return nil, Refusal{fmt.Errorf("--continues carries %s's issue on, so no issue is opened: drop --issue-body", newContinues)}
	}
	prior, err := s.item(newContinues)
	if err != nil {
		return nil, err
	}
	id := prior.ID.Bare()
	if !s.done(id) {
		return nil, Refusal{fmt.Errorf("%s has not merged, so the work left on its issue is still its own: drover request-changes %s -f {file} sends it back to the branch", id, id)}
	}
	if len(issuesOf(prior)) > 1 && s.leftIssue(prior) == 0 {
		return nil, Refusal{fmt.Errorf("%s names several issues and records no single one partial, so which one carries on is not drover's to guess: drover resolve %s {issue} partial names it",
			id, id)}
	}
	if s.cfg.Synced() && s.leftIssue(prior) == 0 {
		return nil, Refusal{fmt.Errorf("%s names no issue, and under synced an item is numbered by one: drover new {kind} {title} --issue-body {file} opens it", id)}
	}
	return &prior, nil
}

// leftIssue is the issue a merged item left work on: its issue key, else the
// one issue its closes key names, else the one of several it recorded
// partial. 0 when none or more than one qualifies. An item written by hand
// names what it resolves in closes alone, so reading the issue key only
// would refuse every such item.
func (s *session) leftIssue(it backlog.Item) int {
	if n := issueOf(it); n != 0 {
		return n
	}
	all := issuesOf(it)
	if len(all) == 1 {
		return all[0]
	}
	left := 0
	for _, n := range all {
		if r, ok := s.ledger.Resolution(it.ID.Bare(), n); ok && r.Disposition == ledger.DispositionPartial {
			if left != 0 {
				return 0
			}
			left = n
		}
	}
	return left
}

// refuseUnmerged refuses to file a finding against an item that has not merged.
// An unmerged item's defects are unfinished work on its own branch: filed, they
// let the branch merge carrying them and land on whoever picks the filing up,
// rather than going back to the run that wrote them.
func (s *session) refuseUnmerged(command, id string) error {
	if s.done(id) {
		return nil
	}
	return Refusal{fmt.Errorf(
		"drover %s %s: %s has not merged, so a finding against it is not filed.\n"+
			"  A defect in its work goes back to its branch: drover request-changes %s -f {file}\n"+
			"  A defect in merged code is filed without naming it: drover new {kind} {title} -f {file}",
		command, id, id, id)}
}

// withProvenance names the item a finding came out of, in the body rather than in
// the frontmatter.
//
// Not deps: that means "must merge before this runs", and a defect found while
// reviewing an item is rarely blocked by it — reading provenance as a dependency
// would block work that could ship today. Not a new frontmatter key either,
// because [frontmatter] is a closed schema and a key drover reads that a project
// has not declared is a key no item may carry.
//
// The prose is the record because the prose is what the next run reads. The cap's
// own refusal tells a reviewer to file the finding and name the id in their
// report, and a report reaches the operator and nobody else; this reaches whoever
// opens the item.
func withProvenance(body, id, title string) string {
	return aboveRole(body, fmt.Sprintf(provenanceFormat, id, title)+"\n\n")
}

// provenanceFormat is the line withProvenance writes and foundIn reads back. One
// string for both, because draft finds the audit notes through it and a writer
// reworded alone would leave every scaffold after it with no notes to show.
const provenanceFormat = "Found while working %s, %s."

// foundIn is the id on a body's provenance line, or "" for a body with none.
// Only the first line below the frontmatter and the stop block is read, because
// that is where withProvenance writes it: a description quoting another
// finding's provenance line sits below, and must not be taken for this one's.
func foundIn(body, marker string) string {
	skip := map[string]bool{"": true}
	for _, line := range stopBlock(marker) {
		skip[strings.TrimSpace(line)] = true
	}
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				lines = lines[i+1:]
				break
			}
		}
	}
	parts := strings.Split(provenanceFormat, "%s")
	lead, sep, tail := parts[0], parts[1], parts[2]
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if skip[line] {
			continue
		}
		rest, ok := strings.CutPrefix(line, lead)
		if !ok || !strings.HasSuffix(rest, tail) {
			return ""
		}
		if id, _, ok := strings.Cut(rest, sep); ok && id != "" {
			return id
		}
		return ""
	}
	return ""
}

// aboveRole puts text directly above the scaffold's placeholder prose, which is
// below the stop marker, so whatever lands there is read before the role and
// cannot make the item runnable.
func aboveRole(body, text string) string {
	marker := "Act as a <role>."
	if i := strings.Index(body, marker); i >= 0 {
		return body[:i] + text + body[i:]
	}
	return body + "\n" + text
}

// newDescription reads -f, or returns "" when it was not given.
//
// An empty text is refused rather than treated as no flag: a reviewer who meant
// to describe the finding and piped nothing gets told so, instead of filing the
// bare scaffold the flag exists to replace. A text holding the stop marker is
// refused because accept deletes the first marker it finds, and the second one
// would leave an accepted item that run still refuses.
func (s *session) newDescription() (string, error) {
	if newFile == "" {
		return "", nil
	}
	text, err := readEvidence(newFile, os.Stdin)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		return "", Refusal{fmt.Errorf(
			"%s is empty, so there is no description to write. Omit -f to write a scaffold with no description", newFile)}
	}
	if marker := s.cfg.Intake.StopMarker; markerLine(text, marker) >= 0 {
		return "", Refusal{fmt.Errorf(
			"%s carries the stop marker %q: the scaffold already has one, and a second would survive accept deleting the first", newFile, marker)}
	}
	if err := descriptionHolds(newFile, text, s.cfg.Intake.Holds()); err != nil {
		return "", err
	}
	return trimBlankLines(text), nil
}

// newIssueText reads --issue-body, and refuses the combinations that cannot
// work: synced without it, a project with no tracker with it, and both flags
// reading one stdin.
func (s *session) newIssueText() (string, error) {
	if newIssueBody == "" {
		if s.cfg.Synced() && newContinues == "" {
			return "", Refusal{fmt.Errorf("[github] mode = \"synced\" numbers every new item by its issue, so the issue comes first: " +
				"write its public text to a file and pass --issue-body <file>")}
		}
		return "", nil
	}
	if s.cfg.TrackerMode() == config.ModeLocal {
		return "", Refusal{fmt.Errorf("--issue-body opens a tracker issue, and this project is local: %s", s.cfg.RegisterDeclaration())}
	}
	if newIssueBody == "-" && newFile == "-" {
		return "", Refusal{fmt.Errorf("-f and --issue-body cannot both read stdin: put one in a file")}
	}
	if localAlloc && s.cfg.Synced() {
		return "", Refusal{fmt.Errorf("--local allocates from disk, and under synced the id is the issue's number: drop --local")}
	}
	text, err := readEvidence(newIssueBody, os.Stdin)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		return "", Refusal{fmt.Errorf("%s is empty: the issue text is what the tracker shows everyone", newIssueBody)}
	}
	return text, nil
}

// trimBlankLines drops the blank lines around text and the whitespace at its
// end, and nothing else. TrimSpace would also strip the first line's indent,
// and a finding that opens with an indented command and its output, the form
// the review guidance asks for, would lose its code block.
func trimBlankLines(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	return strings.TrimRightFunc(strings.Join(lines, "\n"), unicode.IsSpace)
}

func init() {
	newCmd.Flags().StringVar(&newFoundIn, "found-in", "",
		"the merged item this was found while working, named in the scaffold body (an unmerged one is refused)")
	newCmd.Flags().StringVarP(&newFile, "file", "f", "",
		"a description written into the scaffold above the placeholder, - for stdin")
	newCmd.Flags().StringVar(&newIssueBody, "issue-body", "",
		"open the tracker issue first from this file's public text (- for stdin); required under [github] mode = \"synced\"")
	newCmd.Flags().StringVar(&newContinues, "continues", "",
		"a merged item whose issue still has work in it; the new item carries that issue on (an unmerged one is refused)")
	newCmd.Flags().StringVar(&newSev, "sev", "",
		"severity rank: C, H, M or L (default: M for a bug, unranked otherwise)")
	localFlag(newCmd)
	root.AddCommand(newCmd)
}
