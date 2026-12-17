package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravinald/drover/internal/ledger"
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
		"'auth status'|'label create'|'label delete'|'issue edit'|'issue comment'|'issue close') exit 0 ;;\n" +
		"'label list') cat \"$DROVER_TEST_GH_FIXTURES/labels.json\" ;;\n" +
		"'issue create') if [ -n \"$DROVER_TEST_GH_CREATE_FAILS\" ]; then echo 'gh: HTTP 502' >&2; exit 1; fi; echo https://github.com/o/r/issues/500 ;;\n" +
		"'issue view') cat \"$DROVER_TEST_GH_FIXTURES/view-$3.json\" ;;\n" +
		"'issue list') if [ -f \"$DROVER_TEST_GH_FIXTURES/issues.json\" ]; then cat \"$DROVER_TEST_GH_FIXTURES/issues.json\"; else echo '[]'; fi ;;\n" +
		"'pr list') echo '[]' ;;\n" +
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
	for _, want := range []string{"--label bug", "--label triage", "--label severity:high", "--label status:triage"} {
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
	if len(edits) != 1 || !strings.Contains(edits[0], "--add-label status:triage") ||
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
	if edits := callsTo(t, log, "issue edit 77"); len(edits) == 0 || !strings.Contains(strings.Join(edits, "\n"), "status:ready") {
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

// carriedPair is GH493 and GH494, two accepted bugs a synced project could
// resolve with one change, each with an open issue labeled ready.
func carriedPair(t *testing.T, dir, bin string) {
	t.Helper()
	withShelf(t, dir)
	for _, n := range []string{"493", "494"} {
		writeFile(t, filepath.Join(dir, "work", "GH"+n+"-bug-"+n+".md"),
			"---\ntitle: Bug "+n+"\ndeps:\nissue: "+n+"\nkind: bug\n---\n\nRequirements:\n\n1. Fix "+n+".\n")
		writeFile(t, filepath.Join(bin, "view-"+n+".json"),
			`{"number":`+n+`,"title":"Bug `+n+`","body":"public text","state":"OPEN","labels":[{"name":"status:ready"},{"name":"bug"}]}`)
	}
}

// Folding one synced item into another carries its issue: the number joins the
// parent's closes key, the issue is told which issue carries it and takes the
// parent's state, and it stays open for finish to close on its disposition.
// The folded id then answers with the parent.
func TestSyncedFoldCarriesTheFoldedIssue(t *testing.T) {
	dir := syncedProject(t)
	bin, log := stubTrackerGH(t)
	carriedPair(t, dir, bin)
	t.Cleanup(func() { foldInto = "" })

	var err error
	capture(t, func() { err = execute(t, "fold", "GH494", "--into", "GH493") })
	if err != nil {
		t.Fatalf("fold: %v", err)
	}
	if body := readFile(t, filepath.Join(dir, "work", "GH493-bug-493.md")); !strings.Contains(body, "\ncloses: 494\n") {
		t.Errorf("GH493 does not close #494:\n%s", body)
	}
	comments := callsTo(t, log, "issue comment 494")
	if len(comments) != 1 || !strings.Contains(comments[0], "Carried by #493") {
		t.Errorf("issue comments on #494: %q, want one naming #493", comments)
	}
	if closes := callsTo(t, log, "issue close"); len(closes) != 0 {
		t.Errorf("fold closed an issue it carries: %q", closes)
	}
	for _, e := range callsTo(t, log, "issue edit 494") {
		if strings.Contains(e, "drover:deferred") || strings.Contains(e, "--remove-label status:ready") {
			t.Errorf("the carried issue was labeled deferred: %s", e)
		}
	}

	out := capture(t, func() { err = execute(t, "show", "GH494") })
	if err != nil {
		t.Fatalf("show GH494: %v", err)
	}
	for _, want := range []string{"GH494 is carried by GH493 (#494 is in its closes)", "GH493  Bug 493", "carries    #494"} {
		if !strings.Contains(out, want) {
			t.Errorf("show GH494 lacks %q:\n%s", want, out)
		}
	}
	capture(t, func() { err = execute(t, "run", "GH494", "--dry-run") })
	if err == nil || !strings.Contains(err.Error(), "run drover run GH493") {
		t.Errorf("run GH494: %v, want a miss naming drover run GH493", err)
	}
	capture(t, func() { err = execute(t, "unshelve", "GH494") })
	if err == nil || !strings.Contains(err.Error(), "Work on GH493") {
		t.Errorf("unshelve GH494: %v, want a refusal naming GH493", err)
	}

	out = capture(t, func() { err = execute(t, "status") })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "carries #494") || strings.Contains(out, "GH494 ") {
		t.Errorf("status does not show one row for GH493 carrying #494:\n%s", out)
	}
	out = capture(t, func() { err = execute(t, "status", "--json") })
	if err != nil || !strings.Contains(out, `"carries": [`) && !strings.Contains(out, `"carries":[494]`) {
		t.Errorf("status --json lacks carries (%v):\n%s", err, out)
	}
}

// Outside synced and the mirror a fold still carries the issue numbers onto
// the parent, and writes nothing to a tracker.
func TestFoldCarriesIssuesWithoutWritingTheTracker(t *testing.T) {
	dir := registerProject(t, "")
	withShelf(t, dir)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	bin, log := stubTrackerGH(t)
	writeFile(t, filepath.Join(dir, "work", "B01-keep.md"), "---\ntitle: Keep\ndeps:\n---\n\nRequirements:\n\n1. Keep.\n")
	writeFile(t, filepath.Join(dir, "work", "B02-fold.md"), "---\ntitle: Fold\ndeps:\nissue: 41\ncloses: 41 42\n---\n\nRequirements:\n\n1. Fold.\n")
	for _, n := range []string{"41", "42"} {
		writeFile(t, filepath.Join(bin, "view-"+n+".json"), `{"number":`+n+`,"title":"r","body":"","state":"OPEN","labels":[]}`)
	}
	t.Cleanup(func() { foldInto = "" })
	var err error
	capture(t, func() { err = execute(t, "fold", "B2", "--into", "B1") })
	if err != nil {
		t.Fatalf("fold: %v", err)
	}
	if body := readFile(t, filepath.Join(dir, "work", "B01-keep.md")); !strings.Contains(body, "\ncloses: 41 42\n") {
		t.Errorf("B1 does not close #41 and #42:\n%s", body)
	}
	for _, verb := range []string{"issue edit", "issue comment", "issue close"} {
		if c := callsTo(t, log, verb); len(c) != 0 {
			t.Errorf("fold wrote to the tracker outside synced and the mirror: %q", c)
		}
	}
	capture(t, func() { err = execute(t, "show", "B2") })
	if err != nil {
		t.Errorf("show B2: %v", err)
	}
	capture(t, func() { err = execute(t, "review", "B2") })
	if err == nil || !strings.Contains(err.Error(), "B2 was folded into B1") {
		t.Errorf("review B2: %v, want a refusal naming B1", err)
	}
}

// Under synced, once open-pr recorded a pull request, output meant for the
// operator names the pair, show takes the PR number, and --json keeps the bare id.
func TestSyncedOutputNamesTheIssueAndPullRequest(t *testing.T) {
	dir := syncedProject(t)
	bin, _ := stubTrackerGH(t)
	carriedPair(t, dir, bin)
	if err := openIn(t, dir).record(ledger.Row{ID: "GH493", Branch: "fix/gh493", PR: 510, Date: "2026-12-17"}); err != nil {
		t.Fatal(err)
	}

	var err error
	out := capture(t, func() { err = execute(t, "show", "GH493") })
	if err != nil || !strings.Contains(out, "GH493/PR510  Bug 493") {
		t.Errorf("show GH493 (%v) does not name the pair:\n%s", err, out)
	}
	out = capture(t, func() { err = execute(t, "show", "PR510") })
	if err != nil || !strings.Contains(out, "GH493/PR510  Bug 493") {
		t.Errorf("show PR510 (%v) does not show GH493:\n%s", err, out)
	}
	capture(t, func() { err = execute(t, "show", "PR999") })
	if err == nil || !strings.Contains(err.Error(), "drover status") {
		t.Errorf("show PR999: %v, want a miss naming drover status", err)
	}
	out = capture(t, func() { err = execute(t, "status", "--json") })
	if err != nil || strings.Contains(out, "GH493/PR510") {
		t.Errorf("status --json names the pair, or failed (%v):\n%s", err, out)
	}
	if got := eventRef(DriveEvent{ID: "GH493", PR: 510}); got != "GH493/PR510" {
		t.Errorf("eventRef = %q", got)
	}
	if got := eventRef(DriveEvent{ID: "B7", PR: 510}); got != "B7" {
		t.Errorf("eventRef outside GH = %q", got)
	}
	agents := capture(t, func() { err = execute(t, "agents") })
	if err != nil || !strings.Contains(agents, "`GH340/PR512`") {
		t.Errorf("drover agents under synced lacks the GH/PR line (%v)", err)
	}
}

// A number two unmerged items both claim is answered by whichever finishes
// first, for work the other may not have done.
func TestCheckReportsAnIssueCarriedTwice(t *testing.T) {
	dir := registerProject(t, "")
	writeFile(t, filepath.Join(dir, "work", "B01-a.md"), "---\ntitle: A\ndeps:\ncloses: 7\n---\n\nRequirements:\n\n1. A.\n")
	writeFile(t, filepath.Join(dir, "work", "B02-b.md"), "---\ntitle: B\ndeps:\ncloses: 7\n---\n\nRequirements:\n\n1. B.\n")
	s := openIn(t, dir)
	var got []Finding
	s.addCarriedTwice(func(f Finding) { got = append(got, f) })
	if len(got) != 1 || got[0].Kind != "CARRIED TWICE" || !strings.Contains(got[0].Message, "B1 and B2") {
		t.Errorf("findings %+v, want one CARRIED TWICE naming B1 and B2", got)
	}
}

// withShelf declares a shelf in a register fixture, which a fold needs.
func withShelf(t *testing.T, dir string) {
	t.Helper()
	conf := filepath.Join(dir, ".drover.toml")
	writeFile(t, conf, strings.Replace(readFile(t, conf), "reports = \"reports\"\n", "reports = \"reports\"\nshelf = \"shelved\"\n", 1))
}

// labels reports what each role writes and exits 2 for a mapped label the
// repository lacks, which drover never creates on its own; --create makes it.
func TestLabelsReportsAndCreatesWhatIsMissing(t *testing.T) {
	dir := syncedProject(t)
	_, log := stubTrackerGH(t)
	conf := filepath.Join(dir, ".drover.toml")
	writeFile(t, conf, strings.Replace(readFile(t, conf), "mode = \"synced\"\n",
		"mode = \"synced\"\nstate_labels = { \"in-progress\" = \"status: in progress\", merged = \"\" }\n", 1))

	var err error
	out := capture(t, func() { err = execute(t, "labels") })
	if Code(err) != ExitFindings || !strings.Contains(err.Error(), `"status: in progress"`) {
		t.Fatalf("labels: %v (exit %d), want exit 2 naming the mapped label", err, Code(err))
	}
	for _, want := range []string{"state.in-progress", "status: in progress", "mapped", "MISSING", "state.ready", "status:ready", "missing; created on first use", "state.merged", "(none)", "kind.bug"} {
		if !strings.Contains(out, want) {
			t.Errorf("the report lacks %q:\n%s", want, out)
		}
	}
	capture(t, func() { err = execute(t, "labels", "--create") })
	if err != nil {
		t.Fatalf("labels --create: %v", err)
	}
	creates := strings.Join(callsTo(t, log, "label create"), "\n")
	for _, want := range []string{"label create status: in progress", "label create status:ready"} {
		if !strings.Contains(creates, want) {
			t.Errorf("--create did not make %q:\n%s", want, creates)
		}
	}
	if strings.Contains(creates, "label create bug") {
		t.Errorf("--create made a label the repository already has:\n%s", creates)
	}
}

// --map prints the [github] lines with each change applied over the current
// mapping, and refuses a role that names nothing.
func TestLabelsMapPrintsThePaste(t *testing.T) {
	syncedProject(t)
	stubTrackerGH(t)
	t.Cleanup(func() { labelsMap = false })
	var err error
	out := capture(t, func() {
		err = execute(t, "labels", "--map", "in-progress=status: in progress", "merged=", "kind.bug=type: bug")
	})
	if err != nil {
		t.Fatalf("labels --map: %v", err)
	}
	for _, want := range []string{
		`state_labels = { "in-progress" = "status: in progress", "merged" = "" }`,
		`kind_labels = { "bug" = "type: bug" }`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the paste lacks %q:\n%s", want, out)
		}
	}
	capture(t, func() { err = execute(t, "labels", "--map", "doing=wip") })
	if Code(err) != ExitRefused {
		t.Errorf("an unknown role: %v (exit %d), want exit 3", err, Code(err))
	}
	if got := closestLabels("in-progress", []string{"bug", "wip", "status: in progress", "docs"}, 5); len(got) < 2 || got[0] != "status: in progress" {
		t.Errorf("closestLabels = %q, want status: in progress first and wip offered", got)
	}
}

// --relabel moves issues off drover's own state labels onto the mapped ones,
// drops those that map to none, and deletes the labels it emptied.
func TestLabelsRelabelMovesIssuesOffDroverLabels(t *testing.T) {
	syncedProject(t)
	bin, log := stubTrackerGH(t)
	writeFile(t, filepath.Join(bin, "issues.json"),
		`[{"number":11,"title":"a","state":"OPEN","labels":[{"name":"drover:ready"},{"name":"bug"}]},`+
			`{"number":12,"title":"b","state":"CLOSED","labels":[{"name":"drover:merged"}]}]`)
	writeFile(t, filepath.Join(bin, "labels.json"), `[{"name":"bug"},{"name":"drover:ready"},{"name":"drover:merged"}]`)
	t.Cleanup(func() { labelsRelabel = false })
	var err error
	capture(t, func() { err = execute(t, "labels", "--relabel") })
	if err != nil {
		t.Fatalf("labels --relabel: %v", err)
	}
	edits := strings.Join(callsTo(t, log, "issue edit"), "\n")
	for _, want := range []string{"issue edit 11 --add-label status:ready --remove-label drover:ready", "issue edit 12 --remove-label drover:merged"} {
		if !strings.Contains(edits, want) {
			t.Errorf("relabel edits lack %q:\n%s", want, edits)
		}
	}
	deletes := strings.Join(callsTo(t, log, "label delete"), "\n")
	if !strings.Contains(deletes, "drover:ready") || !strings.Contains(deletes, "drover:merged") {
		t.Errorf("relabel did not delete the emptied labels:\n%s", deletes)
	}
}

// A mapped label the repository lacks is a finding, because drover never
// creates it and every write carrying it fails.
func TestCheckReportsAnUnmappedLabel(t *testing.T) {
	dir := syncedProject(t)
	stubTrackerGH(t)
	conf := filepath.Join(dir, ".drover.toml")
	writeFile(t, conf, strings.Replace(readFile(t, conf), "mode = \"synced\"\n", "mode = \"synced\"\nkind_labels = { bug = \"type: bug\" }\n", 1))
	s := openIn(t, dir)
	var got []Finding
	s.addUnmappedLabels(&CheckReport{}, func(f Finding) { got = append(got, f) })
	if len(got) != 1 || got[0].Kind != "UNMAPPED LABEL" || !strings.Contains(got[0].Message, `"type: bug"`) {
		t.Errorf("findings %+v, want one UNMAPPED LABEL naming type: bug", got)
	}
}

// The pull request body references each issue on a line of its own in the form
// GitHub links: Closes for the item's own issue under synced, Refs for the
// rest, so a review's disposition still decides what else closes.
func TestPRBodyReferencesEachIssueAsGitHubLinksIt(t *testing.T) {
	body := openPRBody(prFacts{Title: "Fix it", Own: 493, Closes: []int{493, 494, 495}})
	for _, want := range []string{"\nCloses #493\n", "\nRefs #494\n", "\nRefs #495\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("the body lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Closes #494") || strings.Contains(body, "Refs #493") || strings.Contains(body, "Related:") {
		t.Errorf("the body closes a carried issue or lists them on one line:\n%s", body)
	}
	if body := openPRBody(prFacts{Title: "Fix it", Closes: []int{47}}); strings.Contains(body, "Closes") || !strings.Contains(body, "Refs #47") {
		t.Errorf("outside synced the body must reference and never close:\n%s", body)
	}
}

// Every comment the tracker gets names the change as GitHub links it and
// carries nothing of drover's.
func TestTrackerCommentsUseGitHubForms(t *testing.T) {
	for _, c := range []struct {
		change string
		res    ledger.Resolution
		want   string
	}{
		{"#510", ledger.Resolution{Disposition: ledger.DispositionSatisfied}, "Fixed by #510."},
		{"#510", ledger.Resolution{Disposition: ledger.DispositionPartial}, "Partly addressed by #510; the rest stays open."},
		{"#510", ledger.Resolution{Disposition: "unrelated"}, "#510 merged without addressing this; it stays open."},
		{"", ledger.Resolution{Disposition: ledger.DispositionSatisfied}, "Fixed."},
	} {
		got := dispositionComment(c.change, c.res)
		if !strings.HasPrefix(got, c.want) {
			t.Errorf("dispositionComment(%q, %s) = %q, want it to open %q", c.change, c.res.Disposition, got, c.want)
		}
	}
}
