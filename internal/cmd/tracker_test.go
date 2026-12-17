package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// syncedConf turns synced on over the register fixture, which declares the
// issue and kind keys synced needs.
const syncedConf = "\n[github]\nmode = \"synced\"\n"

// bugForm is a bug form with one required field, carrying the kind label, a
// label the repository defines and one it does not.
const bugForm = `name: Bug report
labels: [bug, triage, no-such-label]
body:
  - type: input
    id: version
    attributes:
      label: Version
    validations:
      required: true
  - type: textarea
    id: logs
    attributes:
      label: Logs
`

// stubTrackerGH answers what opening, adopting and relabeling an issue ask, and
// logs every call. `issue view N` reads view-N.json beside the stub; `issue
// create` answers #500, or fails when DROVER_TEST_GH_CREATE_FAILS is set.
func stubTrackerGH(t *testing.T) (bin, log string) {
	t.Helper()
	bin = ghPATH(t)
	log = filepath.Join(t.TempDir(), "gh.log")
	t.Setenv("DROVER_TEST_GH_LOG", log)
	t.Setenv("DROVER_TEST_GH_FIXTURES", bin)
	writeFile(t, filepath.Join(bin, "labels.json"),
		`[{"name":"bug"},{"name":"triage"},{"name":"follow-up"},{"name":"severity:high"}]`)
	script := "#!/bin/sh\n" +
		"printf '%s' \"$*\" | tr '\\n' ' ' >> \"$DROVER_TEST_GH_LOG\"\nprintf '\\n' >> \"$DROVER_TEST_GH_LOG\"\n" +
		"case \"$1 $2\" in\n" +
		"'auth status'|'label create'|'issue edit') exit 0 ;;\n" +
		"'label list') cat \"$DROVER_TEST_GH_FIXTURES/labels.json\" ;;\n" +
		"'issue create') if [ -n \"$DROVER_TEST_GH_CREATE_FAILS\" ]; then echo 'gh: HTTP 502' >&2; exit 1; fi; echo https://github.com/o/r/issues/500 ;;\n" +
		"'issue view') cat \"$DROVER_TEST_GH_FIXTURES/view-$3.json\" ;;\n" +
		"'issue list'|'pr list') echo '[]' ;;\n" +
		"*) echo \"stub gh: unexpected $*\" >&2; exit 1 ;;\n" +
		"esac\n"
	stub(t, filepath.Join(bin, "gh"), script)
	return bin, log
}

func syncedProject(t *testing.T) string {
	t.Helper()
	dir := registerProject(t, syncedConf)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Join(dir, ".github", "ISSUE_TEMPLATE"), 0o750); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, ".github", "ISSUE_TEMPLATE", "bug.yml"), bugForm)
	return dir
}

func workFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "work"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- a fixture this test wrote
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The issue opens first, through the form, and the item is written under its
// number with the kind recorded, because GH names no kind.
func TestSyncedNewOpensTheIssueFirst(t *testing.T) {
	dir := syncedProject(t)
	_, log := stubTrackerGH(t)
	text := filepath.Join(t.TempDir(), "issue.md")
	writeFile(t, text, "### Version\n\nv1.2.0\n\n### Logs\n\n_No response_\n")

	var err error
	capture(t, func() { err = execute(t, "new", "bug", "sign-in refused", "--issue-body", text, "--sev", "H") })
	if err != nil {
		t.Fatal(err)
	}
	body := readFile(t, filepath.Join(dir, "work", "GH500-sign-in-refused.md"))
	for _, want := range []string{"\nkind: bug\n", "\nissue: 500\n", "\nseverity: H\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("the body lacks %q:\n%s", want, body)
		}
	}
	creates := callsTo(t, log, "issue create")
	if len(creates) != 1 {
		t.Fatalf("issue create calls %q, want one", creates)
	}
	for _, want := range []string{"--label bug", "--label triage", "--label severity:high", "--label drover:draft"} {
		if !strings.Contains(creates[0]+" ", want) {
			t.Errorf("the issue opened without %q: %s", want, creates[0])
		}
	}
	if strings.Contains(creates[0]+" ", "--label drover ") {
		t.Errorf("synced applied the mirror's membership label: %s", creates[0])
	}
	if strings.Contains(creates[0], "no-such-label") {
		t.Errorf("a label the repository does not define was applied: %s", creates[0])
	}
	if !strings.Contains(readFile(t, filepath.Join(dir, "ledger.jsonl")), `"issue":500`) {
		t.Error("the origin row does not name the issue")
	}
}

// No issue, no item: a tracker that refuses leaves nothing on either side.
func TestSyncedNewWritesNothingWhenTheTrackerRefuses(t *testing.T) {
	dir := syncedProject(t)
	stubTrackerGH(t)
	t.Setenv("DROVER_TEST_GH_CREATE_FAILS", "1")
	text := filepath.Join(t.TempDir(), "issue.md")
	writeFile(t, text, "### Version\n\nv1\n")
	var err error
	capture(t, func() { err = execute(t, "new", "bug", "refused", "--issue-body", text) })
	if err == nil {
		t.Fatal("new succeeded with the tracker refusing")
	}
	if files := workFiles(t, dir); len(files) != 0 {
		t.Errorf("wrote %v", files)
	}
	if _, err := os.Stat(filepath.Join(dir, "ledger.jsonl")); err == nil {
		t.Error("wrote a ledger row")
	}
}

func TestSyncedNewRefusesAnUnansweredForm(t *testing.T) {
	dir := syncedProject(t)
	_, log := stubTrackerGH(t)
	text := filepath.Join(t.TempDir(), "issue.md")
	writeFile(t, text, "It broke.\n")
	var err error
	capture(t, func() { err = execute(t, "new", "bug", "unanswered", "--issue-body", text) })
	if code := Code(err); code != 3 || !strings.Contains(err.Error(), `"Version"`) {
		t.Fatalf("exit %d, %v: want 3 naming the field", code, err)
	}
	if len(callsTo(t, log, "issue create")) != 0 || len(workFiles(t, dir)) != 0 {
		t.Error("a refused form still opened an issue or wrote an item")
	}
}

func TestSyncedNewNeedsTheIssueBody(t *testing.T) {
	syncedProject(t)
	stubTrackerGH(t)
	var err error
	capture(t, func() { err = execute(t, "new", "bug", "no issue") })
	if code := Code(err); code != 3 || !strings.Contains(err.Error(), "--issue-body") {
		t.Fatalf("exit %d, %v", code, err)
	}
}

// intake takes the issue's own number and makes the issue drover's to keep in
// step, labels only: the body is the reporter's.
func TestSyncedIntakeMintsTheIssueNumber(t *testing.T) {
	dir := syncedProject(t)
	bin, log := stubTrackerGH(t)
	writeFile(t, filepath.Join(bin, "view-41.json"),
		`{"number":41,"title":"proxy breaks sign-in","body":"report","state":"OPEN","labels":[{"name":"bug"}]}`)
	var err error
	capture(t, func() { err = execute(t, "intake", "41") })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "work", "GH41-proxy-breaks-sign-in.md")); err != nil {
		t.Fatalf("no GH41 body: %v (have %v)", err, workFiles(t, dir))
	}
	edits := callsTo(t, log, "issue edit")
	if len(edits) != 1 || !strings.Contains(edits[0], "--add-label drover:draft") ||
		strings.Contains(edits[0]+" ", "--add-label drover ") || strings.Contains(edits[0], "--body") {
		t.Errorf("issue edits %q, want one adding the state label, no membership label and no body", edits)
	}
}

// Under synced a publish relabels and never writes the body: that text is the
// public issue, and the item holds what does not belong there.
func TestSyncedAcceptLeavesTheIssueBodyAlone(t *testing.T) {
	dir := syncedProject(t)
	bin, log := stubTrackerGH(t)
	writeFile(t, filepath.Join(dir, "work", "GH77-publish.md"),
		strings.Replace(strings.Replace(toPublish, "issue:\n", "issue: 77\nkind: bug\n", 1), "deps: B2 B3\n", "deps:\n", 1))
	writeFile(t, filepath.Join(bin, "view-77.json"),
		`{"number":77,"title":"Publish me","body":"public text","state":"OPEN","labels":[{"name":"drover:draft"},{"name":"bug"}]}`)
	var err error
	capture(t, func() { err = execute(t, "accept", "GH77") })
	if err != nil {
		t.Fatal(err)
	}
	if len(callsTo(t, log, "issue create")) != 0 {
		t.Error("accept opened a second issue")
	}
	for _, c := range callsTo(t, log, "issue edit") {
		if strings.Contains(c, "--body") {
			t.Errorf("accept wrote the issue body: %s", c)
		}
	}
	if edits := callsTo(t, log, "issue edit 77"); len(edits) == 0 || !strings.Contains(strings.Join(edits, "\n"), "drover:ready") {
		t.Errorf("accept did not relabel the issue ready: %q", edits)
	}
}

// migrate renames an unmerged item that names an issue to the issue's number,
// carries its ledger history across with a rename row, and rewrites the deps
// naming it. Without --apply it writes nothing, and --apply refuses until the
// config names the mode.
func TestMigrateAdoptsUnderTheIssueNumber(t *testing.T) {
	dir := registerProject(t, "")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	bin, log := stubTrackerGH(t)
	writeFile(t, filepath.Join(dir, "work", "B01-adopt-me.md"),
		"---\ntitle: Adopt me\ndeps:\nissue: 41\nseverity: H\n---\n\nRequirements:\n\n1. Do it.\n")
	writeFile(t, filepath.Join(dir, "work", "B02-waits.md"),
		"---\ntitle: Waits\ndeps: B1\n---\n\nRequirements:\n\n1. Then this.\n")
	writeFile(t, filepath.Join(dir, "work", "B03-no-issue.md"), body("No issue", ""))
	writeFile(t, filepath.Join(bin, "view-41.json"),
		`{"number":41,"title":"Adopt me","body":"report","state":"OPEN","labels":[]}`)

	before := workFiles(t, dir)
	var err error
	capture(t, func() { err = execute(t, "migrate", "--to", "synced", "--adopt", "all") })
	if err != nil {
		t.Fatal(err)
	}
	if got := workFiles(t, dir); strings.Join(got, " ") != strings.Join(before, " ") {
		t.Fatalf("a report-only run changed the backlog: %v", got)
	}
	capture(t, func() { err = execute(t, "migrate", "--to", "synced", "--adopt", "all", "--apply") })
	if code := Code(err); code != 3 {
		t.Fatalf("--apply with the config still hybrid: exit %d, %v", code, err)
	}

	conf := filepath.Join(dir, ".drover.toml")
	writeFile(t, conf, readFile(t, conf)+syncedConf)
	capture(t, func() { err = execute(t, "migrate", "--to", "synced", "--adopt", "all", "--apply") })
	if err != nil {
		t.Fatal(err)
	}
	adopted := readFile(t, filepath.Join(dir, "work", "GH41-adopt-me.md"))
	if !strings.Contains(adopted, "\nkind: bug\n") {
		t.Errorf("the adopted body records no kind:\n%s", adopted)
	}
	if !strings.Contains(readFile(t, filepath.Join(dir, "work", "B02-waits.md")), "\ndeps: GH41\n") {
		t.Error("the dependent still waits on the old id")
	}
	if _, err := os.Stat(filepath.Join(dir, "work", "B03-no-issue.md")); err != nil {
		t.Errorf("an item with no issue moved: %v", err)
	}
	if !strings.Contains(readFile(t, filepath.Join(dir, "ledger.jsonl")), `"renamed_to":"GH41"`) {
		t.Error("no rename row")
	}
	edits := callsTo(t, log, "issue edit 41")
	if len(edits) != 1 || !strings.Contains(edits[0], "--add-label severity:high") || strings.Contains(edits[0], "--body") {
		t.Errorf("issue edits %q", edits)
	}

	out := capture(t, func() { err = execute(t, "show", "B1", "--no-tracker") })
	if err != nil || !strings.Contains(out, "GH41") {
		t.Errorf("show B1 after the rename: %v\n%s", err, out)
	}
}

// The rank sits in every row, whatever the configurable column shows.
func TestStatusShowsSeverityBesideAnyColumn(t *testing.T) {
	dir := registerProject(t, "")
	writeFile(t, filepath.Join(dir, "work", "B01-ranked.md"),
		"---\ntitle: Ranked\ndeps:\nseverity: H\n---\n\nRequirements:\n\n1. Do it.\n")
	writeFile(t, filepath.Join(dir, "work", "B02-unranked.md"), body("Unranked", ""))
	var err error
	out := capture(t, func() { err = execute(t, "status", "--no-tracker") })
	if err != nil {
		t.Fatal(err)
	}
	var ranked, unranked string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.Contains(line, "Ranked"):
			ranked = line
		case strings.Contains(line, "Unranked"):
			unranked = line
		}
	}
	if !strings.Contains(ranked, "B1    H bug") {
		t.Errorf("ranked row %q, want its H beside the id", ranked)
	}
	if !strings.Contains(unranked, "B2      bug") {
		t.Errorf("unranked row %q, want a blank rank cell", unranked)
	}
}

// A GH item whose issue drover does not hold as its own is reported, naming
// the intake that relabels it.
func TestCheckReportsAnUnlabeledIssue(t *testing.T) {
	dir := syncedProject(t)
	_, log := stubTrackerGH(t)
	writeFile(t, filepath.Join(dir, "work", "GH41-adopted.md"),
		"---\ntitle: Adopted\ndeps:\nkind: bug\nissue: 41\n---\n\nRequirements:\n\n1. Do it.\n")
	var err error
	out := capture(t, func() { err = execute(t, "check", "--json") })
	if Code(err) != 2 || !strings.Contains(out, `"UNLABELED"`) || !strings.Contains(out, "drover intake 41") {
		t.Fatalf("exit %d, %v:\n%s", Code(err), err, out)
	}
	// Synced writes no membership label, so the read is by state label.
	var read string
	for _, c := range callsTo(t, log, "issue list") {
		if strings.Contains(c, "--state all") {
			read = c
		}
	}
	if !strings.Contains(read, `--search label:"drover:blocked","drover:deferred"`) || strings.Contains(read, "--label drover") {
		t.Errorf("check read the mirrored issues with %q, want a search over the state labels", read)
	}
}
