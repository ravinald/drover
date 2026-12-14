package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravinald/drover/internal/ledger"
	"github.com/ravinald/drover/internal/prompts"
	"github.com/ravinald/drover/internal/runner"
)

// The body an item carries once both writers have touched it. Requirements
// first, then what must stay true, then what broke this round.
const guarded = `Requirements:

1. Publish by rename.

` + prompts.GuaranteeHeading + `

- Bytes an already-opened reader sees never change.

` + prompts.ChangesHeading + `

- The mode dropped to 0644.
`

func TestAppendSectionKeepsWhatEarlierPassesRecorded(t *testing.T) {
	out := appendSection(guarded, "- Replace preserves the mode an operator set.")
	for _, want := range []string{
		"- Bytes an already-opened reader sees never change.",
		"- Replace preserves the mode an operator set.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the section lost %q:\n%s", want, out)
		}
	}
	if n := strings.Count(out, prompts.GuaranteeHeading); n != 1 {
		t.Errorf("wrote %d copies of the heading, want 1:\n%s", n, out)
	}
}

// The one ordering that matters: a run reads the body top to bottom, so what
// must hold is above what broke. A section appended at the end of the file
// would land under the findings on every item that has any.
func TestAppendSectionLandsAboveTheFindings(t *testing.T) {
	body := `Requirements:

1. Publish by rename.

` + prompts.ChangesHeading + `

- The mode dropped to 0644.
`
	out := appendSection(body, "- Create honors the umask.")
	guarantees := strings.Index(out, prompts.GuaranteeHeading)
	findings := strings.Index(out, prompts.ChangesHeading)
	switch {
	case guarantees < 0:
		t.Fatalf("no guarantee section was written:\n%s", out)
	case guarantees > findings:
		t.Errorf("the guarantees finished below the findings:\n%s", out)
	}
}

// A body with no sections at all takes the heading at the end, which is the
// only place it can go.
func TestAppendSectionCreatesTheSectionWhenTheBodyHasNone(t *testing.T) {
	out := appendSection("Requirements:\n\n1. Publish by rename.\n", "- Create honors the umask.")
	if !strings.HasSuffix(out, prompts.GuaranteeHeading+"\n\n- Create honors the umask.") {
		t.Errorf("the new section is not at the end of the body:\n%s", out)
	}
}

// Four passes each adding a bullet leave one list, not four. Markdown renders
// the blank-line version as separate lists, and an agent reading the second
// list as a continuation of the first is reading a coincidence.
func TestAppendSectionKeepsOneListWhenBothSidesAreBullets(t *testing.T) {
	out := appendSection(guarded, "- Create honors the umask.")
	if !strings.Contains(out, "reader sees never change.\n- Create honors the umask.") {
		t.Errorf("a blank line split one list in two:\n%s", out)
	}
	prose := appendSection(guarded, "Publication is not atomic on this filesystem.")
	if !strings.Contains(prose, "reader sees never change.\n\nPublication is not atomic") {
		t.Errorf("a paragraph ran into the bullet above it:\n%s", prose)
	}
}

// request-changes writes to its own heading and stops at the next one, so the section
// this command builds up survives every round of findings. The two writers
// share one body and neither may reach into the other's section.
func TestRequestChangesLeavesTheGuaranteesAlone(t *testing.T) {
	out := spliceSection(guarded, "- The mode is now preserved; the umask is not honored on create.")
	if !strings.Contains(out, "- Bytes an already-opened reader sees never change.") {
		t.Errorf("a request for changes took the guarantees with it:\n%s", out)
	}
	if strings.Contains(out, "- The mode dropped to 0644.") {
		t.Errorf("the findings were appended rather than replaced:\n%s", out)
	}
}

func resetInvariantFlags(t *testing.T) {
	t.Cleanup(func() { invariantFile, invariantRemove, invariantReason = "", 0, "" })
}

const threeGuarantees = `Requirements:

1. Publish by rename.

` + prompts.GuaranteeHeading + `

- Bytes an already-opened reader sees never change.
- A correction run supplies a current test map,
  for the entire accepted contract.
- Replace preserves the mode an operator set.

` + prompts.ChangesHeading + `

- The mode dropped to 0644.
`

// The item is the bullet and its indented continuation; its neighbors and the
// findings below stay.
func TestCutItemRemovesOneBulletWithItsContinuation(t *testing.T) {
	items := guaranteeItems(threeGuarantees)
	if len(items) != 3 {
		t.Fatalf("found %d invariants, want 3", len(items))
	}
	out := cutItem(threeGuarantees, items[1])
	if strings.Contains(out, "test map") || strings.Contains(out, "entire accepted contract") {
		t.Errorf("the removed invariant or its continuation survived:\n%s", out)
	}
	for _, want := range []string{"reader sees never change.\n- Replace preserves", prompts.ChangesHeading, "1. Publish by rename."} {
		if !strings.Contains(out, want) {
			t.Errorf("the cut lost %q:\n%s", want, out)
		}
	}
}

// An emptied section goes with its last invariant.
func TestCutItemDropsAnEmptiedHeading(t *testing.T) {
	items := guaranteeItems(guarded)
	if len(items) != 1 {
		t.Fatalf("found %d invariants, want 1", len(items))
	}
	out := cutItem(guarded, items[0])
	if strings.Contains(out, prompts.GuaranteeHeading) {
		t.Errorf("an empty guarantee section was left behind:\n%s", out)
	}
	if !strings.Contains(out, prompts.ChangesHeading) {
		t.Errorf("the findings went with it:\n%s", out)
	}
}

// The operator's removal is drover's own write: the body digest is recorded,
// so the item needs no touch, and the removed text is kept with the reason.
func TestInvariantRemoveRecordsTheWriteAndKeepsTheText(t *testing.T) {
	resetInvariantFlags(t)
	dir, _ := capProject(t, 0)
	path := filepath.Join(dir, "work", "01-first.md")
	write(t, path, "---\ntitle: First\ndeps:\n---\n\n"+threeGuarantees)
	if err := execute(t, "invariant", "1", "--remove", "2", "--reason", "governs the report, not the product"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(read(t, path), "test map") {
		t.Errorf("the invariant is still in the body:\n%s", read(t, path))
	}
	l := loadLedger(t, dir)
	last := l.Rows[len(l.Rows)-1]
	if last.Cmd != ledger.CmdInvariantRemove || !strings.Contains(last.Note, "governs the report") {
		t.Fatalf("the last row is %+v, want an invariant-remove body row carrying the reason", last)
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- the fixture's own item
	if err != nil {
		t.Fatal(err)
	}
	if last.Body != bodySum(raw) {
		t.Error("the recorded digest is not the body on disk, so check would read it as hand edited")
	}
	kept := filepath.Join(dir, strings.TrimSuffix(strings.SplitN(last.Note, "(kept: ", 2)[1], ")"))
	if k := read(t, kept); !strings.Contains(k, "for the entire accepted contract") || !strings.Contains(k, "governs the report") {
		t.Errorf("the kept file lacks the removed text or the reason:\n%s", k)
	}
	if l.Counts("1").InvariantSince {
		t.Error("a removal reads as an invariant written, which would clear the repeat refusal")
	}
}

func TestInvariantRemoveRefuses(t *testing.T) {
	for _, c := range []struct {
		name, actor, want string
		args              []string
	}{
		{name: "no reason", args: []string{"--remove", "1"}, want: "--reason"},
		{name: "past the end", args: []string{"--remove", "4", "--reason", "x"}, want: "2. A correction run supplies"},
		{name: "with -f", args: []string{"--remove", "1", "--reason", "x", "-f", "-"}, want: "two commands"},
		{name: "a launched session", actor: runner.ActorAgent, args: []string{"--remove", "1", "--reason", "x"}, want: "operator's step"},
	} {
		t.Run(c.name, func(t *testing.T) {
			resetInvariantFlags(t)
			dir, _ := capProject(t, 0)
			path := filepath.Join(dir, "work", "01-first.md")
			write(t, path, "---\ntitle: First\ndeps:\n---\n\n"+threeGuarantees)
			before, rows := read(t, path), ledgerRows(t, dir)
			if c.actor != "" {
				t.Setenv(runner.EnvActor, c.actor)
			}
			err := execute(t, append([]string{"invariant", "1"}, c.args...)...)
			if err == nil || Code(err) != ExitRefused {
				t.Fatalf("err = %v, want a refusal", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("the refusal does not say %q:\n%v", c.want, err)
			}
			if read(t, path) != before || ledgerRows(t, dir) != rows {
				t.Error("a refused removal wrote")
			}
		})
	}
}
