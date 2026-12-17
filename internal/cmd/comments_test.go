package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravinald/drover/internal/ledger"
	"github.com/ravinald/drover/internal/runner"
)

// stubActivityGH is stubTrackerGH whose open-issue list, the one read asking
// for comments, answers open.json beside the stub. Every other list is empty.
func stubActivityGH(t *testing.T, open string) (bin, log string) {
	t.Helper()
	bin, log = stubTrackerGH(t)
	writeFile(t, filepath.Join(bin, "open.json"), open)
	script := "#!/bin/sh\n" +
		"printf '%s' \"$*\" | tr '\\n' ' ' >> \"$DROVER_TEST_GH_LOG\"\nprintf '\\n' >> \"$DROVER_TEST_GH_LOG\"\n" +
		"case \"$1 $2\" in\n" +
		"'auth status'|'label create'|'issue edit') exit 0 ;;\n" +
		"'label list') cat \"$DROVER_TEST_GH_FIXTURES/labels.json\" ;;\n" +
		"'issue view') cat \"$DROVER_TEST_GH_FIXTURES/view-$3.json\" ;;\n" +
		"'issue list') case \"$*\" in *comments*) cat \"$DROVER_TEST_GH_FIXTURES/open.json\" ;; *) echo '[]' ;; esac ;;\n" +
		"'pr list') echo '[]' ;;\n" +
		"*) echo \"stub gh: unexpected $*\" >&2; exit 1 ;;\n" +
		"esac\n"
	stub(t, filepath.Join(bin, "gh"), script)
	return bin, log
}

func resetNewFlags(t *testing.T) {
	t.Cleanup(func() {
		newContinues, newIssueBody, newFoundIn, newFile, newSev, commentsSeen = "", "", "", "", "", false
	})
}

// Under synced the work left on an issue takes the issue's number with the
// next successor number, opens no issue, and both items name the link.
func TestContinuesNumbersTheSuccessorByTheIssue(t *testing.T) {
	resetNewFlags(t)
	dir := syncedProject(t)
	bin, log := stubTrackerGH(t)
	writeFile(t, filepath.Join(bin, "view-41.json"), `{"number":41,"state":"OPEN","labels":[{"name":"bug"}]}`)
	writeFile(t, filepath.Join(dir, "work", "GH41-first.md"),
		"---\ntitle: First\ndeps:\nkind: bug\nissue: 41\n---\n\nRequirements:\n\n1. Do it.\n")
	markMerged(t, dir, "GH41")

	for _, title := range []string{"the rest", "the rest again"} {
		var err error
		capture(t, func() { err = execute(t, "new", "bug", title, "--continues", "GH41") })
		if err != nil {
			t.Fatalf("new --continues: %v", err)
		}
		newContinues = ""
	}
	body := readFile(t, filepath.Join(dir, "work", "GH41.1-the-rest.md"))
	for _, want := range []string{"\nissue: 41\n", "\nkind: bug\n", "Continues GH41, First,"} {
		if !strings.Contains(body, want) {
			t.Errorf("the successor lacks %q:\n%s", want, body)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "work", "GH41.2-the-rest-again.md")); err != nil {
		t.Errorf("the second successor is not GH41.2: %v (have %v)", err, workFiles(t, dir))
	}
	if creates := callsTo(t, log, "issue create"); len(creates) != 0 {
		t.Errorf("a successor opened an issue: %q", creates)
	}
	if edits := callsTo(t, log, "issue edit"); len(edits) == 0 || !strings.Contains(edits[0], "--add-label status:triage") || strings.Contains(edits[0]+" ", "--add-label drover ") {
		t.Errorf("the successor left issue #41 without its state label: %q", edits)
	}

	var err error
	out := capture(t, func() { err = execute(t, "show", "GH41", "--no-tracker") })
	if err != nil || !strings.Contains(out, "continued  by GH41.1, GH41.2") {
		t.Errorf("show GH41: %v\n%s", err, out)
	}
	out = capture(t, func() { err = execute(t, "show", "GH41.1", "--no-tracker") })
	if err != nil || !strings.Contains(out, "continues  GH41") {
		t.Errorf("show GH41.1: %v\n%s", err, out)
	}
}

// Outside synced the successor takes a namespace id and names the issue.
func TestContinuesUnderHybridKeepsANamespaceID(t *testing.T) {
	resetNewFlags(t)
	dir := registerProject(t, "")
	writeFile(t, filepath.Join(dir, "work", "B01-first.md"),
		"---\ntitle: First\ndeps:\nissue: 41\n---\n\nRequirements:\n\n1. Do it.\n")
	markMerged(t, dir, "B1")
	var err error
	capture(t, func() { err = execute(t, "new", "bug", "the rest", "--continues", "B1") })
	if err != nil {
		t.Fatal(err)
	}
	body := readFile(t, filepath.Join(dir, "work", "B02-the-rest.md"))
	if !strings.Contains(body, "\nissue: 41\n") || !strings.Contains(body, "Continues B1, First,") {
		t.Errorf("the successor:\n%s", body)
	}
	if !strings.Contains(readFile(t, filepath.Join(dir, "ledger.jsonl")), `"continues":"B1"`) {
		t.Error("the origin row records no continues")
	}
}

// Each refusal writes nothing: an unmerged item's work is its own branch's,
// and the flag opens no issue and names no found-in.
func TestContinuesRefusals(t *testing.T) {
	resetNewFlags(t)
	dir := syncedProject(t)
	stubTrackerGH(t)
	writeFile(t, filepath.Join(dir, "work", "GH41-first.md"),
		"---\ntitle: First\ndeps:\nkind: bug\nissue: 41\n---\n\nRequirements:\n\n1. Do it.\n")
	text := filepath.Join(t.TempDir(), "issue.md")
	writeFile(t, text, "### Version\n\nv1\n")
	before := snapshot(t, dir)

	cases := []struct {
		name string
		args []string
	}{
		{"unmerged", []string{"new", "bug", "rest", "--continues", "GH41"}},
		{"issue body", []string{"new", "bug", "rest", "--continues", "GH41", "--issue-body", text}},
		{"found in too", []string{"new", "bug", "rest", "--continues", "GH41", "--found-in", "GH41"}},
	}
	for _, c := range cases {
		name, args := c.name, c.args
		if name == "issue body" {
			markMerged(t, dir, "GH41")
			before = snapshot(t, dir)
		}
		var err error
		capture(t, func() { err = execute(t, args...) })
		newContinues, newIssueBody, newFoundIn = "", "", ""
		if Code(err) != 3 {
			t.Errorf("%s: exit %d, %v; want a refusal", name, Code(err), err)
		}
		if after := snapshot(t, dir); len(after) != len(before) {
			t.Errorf("%s: the refusal wrote files", name)
		}
	}
}

const activityOpen = `[
 {"number":41,"state":"OPEN","comments":[
   {"author":{"login":"me"},"body":"finish wrote this","createdAt":"2026-12-10T00:00:00Z","url":"u0","viewerDidAuthor":true},
   {"author":{"login":"someone"},"body":"the hosts with no fetch are missing","createdAt":"2026-12-12T00:00:00Z","url":"u1","viewerDidAuthor":false}]},
 {"number":42,"state":"OPEN","comments":[]}
]`

// An issue left partial, one reopened after its close, and a comment nobody
// read are each reported; --seen and a successor clear what they answer.
func TestCheckReportsWhatTheTrackerSaid(t *testing.T) {
	resetNewFlags(t)
	dir := syncedProject(t)
	bin, _ := stubActivityGH(t, activityOpen)
	writeFile(t, filepath.Join(bin, "view-41.json"), `{"number":41,"state":"OPEN","comments":[
   {"author":{"login":"me"},"body":"finish wrote this","createdAt":"2026-12-10T00:00:00Z","url":"u0","viewerDidAuthor":true},
   {"author":{"login":"someone"},"body":"the hosts with no fetch are missing","createdAt":"2026-12-12T00:00:00Z","url":"u1","viewerDidAuthor":false}]}`)
	writeFile(t, filepath.Join(dir, "work", "GH41-partly.md"),
		"---\ntitle: Partly\ndeps:\nkind: bug\nissue: 41\n---\n\nRequirements:\n\n1. Do it.\n")
	writeFile(t, filepath.Join(dir, "work", "GH42-closed.md"),
		"---\ntitle: Closed\ndeps:\nkind: bug\nissue: 42\n---\n\nRequirements:\n\n1. Do it.\n")
	markMerged(t, dir, "GH41")
	markMerged(t, dir, "GH42")
	if err := ledger.Append(filepath.Join(dir, "ledger.jsonl"), ledger.Row{ID: "GH41", Issue: 41, Disposition: ledger.DispositionPartial, Date: "2026-12-11"}); err != nil {
		t.Fatal(err)
	}

	check := func() string {
		return capture(t, func() { _ = execute(t, "check", "--json") })
	}
	out := check()
	for _, want := range []string{`"OPEN REMAINDER"`, `"OPEN AFTER MERGE"`, `"ISSUE COMMENTS"`, "--continues GH41", "drover comments GH41"} {
		if !strings.Contains(out, want) {
			t.Errorf("check lacks %s:\n%s", want, out)
		}
	}
	if strings.Count(out, `"ISSUE COMMENTS"`) != 1 {
		t.Errorf("want one ISSUE COMMENTS, for the comment the viewer did not write:\n%s", out)
	}

	t.Setenv(runner.EnvActor, runner.ActorAgent)
	var err error
	capture(t, func() { err = execute(t, "comments", "GH41", "--seen") })
	if Code(err) != 3 {
		t.Errorf("a launched session recorded comments read: exit %d, %v", Code(err), err)
	}
	commentsSeen = false
	t.Setenv(runner.EnvActor, runner.ActorOperator)
	printed := capture(t, func() { err = execute(t, "comments", "GH41", "--seen") })
	if err != nil || !strings.Contains(printed, "the hosts with no fetch are missing") || strings.Contains(printed, "finish wrote this") {
		t.Fatalf("comments --seen: %v\n%s", err, printed)
	}
	commentsSeen = false
	if out := check(); strings.Contains(out, `"ISSUE COMMENTS"`) {
		t.Errorf("comments read are still reported:\n%s", out)
	}

	capture(t, func() { err = execute(t, "new", "bug", "the rest", "--continues", "GH41") })
	if err != nil {
		t.Fatal(err)
	}
	if out := check(); strings.Contains(out, `"OPEN REMAINDER"`) {
		t.Errorf("a remainder an open item carries is still reported:\n%s", out)
	}
}

// An item written by hand names its issue in closes alone; that is the issue
// its successor carries on, and of several, the one recorded partial.
func TestContinuesReadsTheClosesKey(t *testing.T) {
	resetNewFlags(t)
	dir := syncedProject(t)
	stubTrackerGH(t)
	writeFile(t, filepath.Join(dir, "work", "B01-one.md"),
		"---\ntitle: One\ndeps:\nkind: bug\ncloses: 41\n---\n\nRequirements:\n\n1. Do it.\n")
	writeFile(t, filepath.Join(dir, "work", "B02-two.md"),
		"---\ntitle: Two\ndeps:\nkind: bug\ncloses: 42 43\n---\n\nRequirements:\n\n1. Do it.\n")
	markMerged(t, dir, "B1")
	markMerged(t, dir, "B2")

	var err error
	capture(t, func() { err = execute(t, "new", "bug", "rest of one", "--continues", "B1") })
	newContinues = ""
	if err != nil {
		t.Fatalf("closes alone: %v", err)
	}
	if body := readFile(t, filepath.Join(dir, "work", "GH41-rest-of-one.md")); !strings.Contains(body, "\nissue: 41\n") {
		t.Errorf("the successor:\n%s", body)
	}

	capture(t, func() { err = execute(t, "new", "bug", "rest of two", "--continues", "B2") })
	newContinues = ""
	if Code(err) != 3 || !strings.Contains(err.Error(), "drover resolve B2") {
		t.Fatalf("two issues, none partial: exit %d, %v", Code(err), err)
	}
	if err := ledger.Append(filepath.Join(dir, "ledger.jsonl"), ledger.Row{ID: "B2", Issue: 43, Disposition: ledger.DispositionPartial, Date: "2026-12-11"}); err != nil {
		t.Fatal(err)
	}
	capture(t, func() { err = execute(t, "new", "bug", "rest of two", "--continues", "B2") })
	if err != nil {
		t.Fatalf("one of two partial: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "work", "GH43-rest-of-two.md")); err != nil {
		t.Errorf("want GH43 for the partial issue: %v (have %v)", err, workFiles(t, dir))
	}
}
