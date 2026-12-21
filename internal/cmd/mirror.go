package cmd

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ravinald/drover/internal/backlog"
	"github.com/ravinald/drover/internal/config"
	"github.com/ravinald/drover/internal/gh"
)

// The mirror's label vocabulary. Under [backlog] mirror = "github" membership
// is its own label, and it separates an issue drover opened from the one an
// intaken item was taken in from: that issue is the reporter's, so the mirror
// labels, closes and rewrites only the ones carrying this. Synced writes no
// membership label: a GH item is numbered by its issue, so the id already says
// which issues are drover's, and a label repeating it could only disagree.
const (
	mirrorMember = "drover"
	// stateRunning exists on the tracker alone. A session in progress leaves
	// nothing workState can read, and "someone is on this" is the one fact a
	// collaborator browsing issues most needs.
	stateRunning = "running"
	// stateShelved is tracker-only for the same reason: a shelved body leaves
	// the backlog, so no state is ever derived for it, and its issue is closed
	// as not planned under this label rather than left under its last one.
	stateShelved = "shelved"
)

// The fences around the published requirements. drover never reads text back
// out of them as a contract; check compares what sits between them with the
// file, and a mirror whose fences somebody deleted has drifted by definition.
const (
	mirrorOpen  = "<!-- drover:requirements -->"
	mirrorClose = "<!-- /drover:requirements -->"
)

// mirrorIssue is what drover read off one mirrored issue: enough to say where it
// disagrees with the file without asking the tracker again.
type mirrorIssue struct {
	gh.Issue
	// Member is whether drover opened it. An issue without the membership label
	// is somebody else's, and the mirror never writes to it.
	Member bool
}

func asMirror(is gh.Issue) mirrorIssue {
	return mirrorIssue{Issue: is, Member: slices.Contains(is.Labels, mirrorMember)}
}

// stateRoles maps an item's state to the role [github] state_labels names it
// by. The label itself is the project's choice (config.StateLabel): a label is
// a word for a collaborator browsing the tracker, so the two vocabularies are
// free to differ, and check compares against what this resolves to and
// nothing else.
var stateRoles = map[string]string{
	stateScaffold: "draft",
	stateReady:    "ready",
	stateBlocked:  "blocked",
	stateRunning:  "in-progress",
	stateRan:      "implemented",
	stateDone:     "merged",
	stateShelved:  "deferred",
}

// stateLabelName is the label one state renders as, "" when the project writes
// none for it. A state outside the table is a state somebody added without
// deciding its label, and it renders under drover's prefix rather than
// vanishing, so check names it instead of passing it.
func (s *session) stateLabelName(state string) string {
	role, ok := stateRoles[state]
	if !ok {
		return config.LegacyStatePrefix + state
	}
	name, _ := s.cfg.StateLabel(role)
	return name
}

// stateLabel is the label one state writes, false when it writes none. A
// default is created on first use; a label the project named is its own, and
// is never created, so a repository someone else manages gets no label it did
// not define.
func (s *session) stateLabel(state string) (gh.Label, bool) {
	role, ok := stateRoles[state]
	if !ok {
		role = state
	}
	name, chosen := s.cfg.StateLabel(role)
	if !ok {
		name, chosen = config.LegacyStatePrefix+state, false
	}
	if name == "" {
		return gh.Label{}, false
	}
	if chosen {
		return gh.Label{Name: name}, true
	}
	desc := "drover item state: " + role
	if !strings.HasPrefix(name, config.LegacyStatePrefix) {
		desc = "Status: " + strings.ReplaceAll(role, "-", " ")
	}
	return gh.Label{Name: name, Color: "C5DEF5", Description: desc}, true
}

// isStateLabel reports whether l is a state label: one the project's mapping
// writes for any state, or one of drover's own, which a project that renamed
// its labels still carries until drover labels --relabel moves it.
func (s *session) isStateLabel(l string) bool {
	if strings.HasPrefix(l, config.LegacyStatePrefix) {
		return true
	}
	for _, state := range sortedStates() {
		if name := s.stateLabelName(state); name != "" && strings.EqualFold(name, l) {
			return true
		}
	}
	return false
}

func sortedStates() []string {
	out := make([]string, 0, len(stateRoles))
	for st := range stateRoles {
		out = append(out, st)
	}
	slices.Sort(out)
	return out
}

// stateLabelsOn are the state labels the issue carries now.
func (s *session) stateLabelsOn(m mirrorIssue) []string {
	var out []string
	for _, l := range m.Labels {
		if s.isStateLabel(l) {
			out = append(out, l)
		}
	}
	return out
}

// labelFits reports whether the issue's state labels say what the backlog says.
// in-progress stands for ready or ran: a live session writes nothing workState can
// see, so check cannot tell a running label that is true from one left behind.
// A state that writes no label fits an issue carrying none.
func (s *session) labelFits(m mirrorIssue, state string) bool {
	got := s.stateLabelsOn(m)
	want := s.stateLabelName(state)
	if want == "" {
		return len(got) == 0
	}
	if len(got) != 1 {
		return false
	}
	if strings.EqualFold(got[0], want) {
		return true
	}
	running := s.stateLabelName(stateRunning)
	return running != "" && strings.EqualFold(got[0], running) && (state == stateReady || state == stateRan)
}

// missingLinks are the dep issues GitHub does not record this one as blocked by.
func (m mirrorIssue) missingLinks(want []int) []int {
	var out []int
	for _, n := range want {
		if !slices.Contains(m.BlockedBy, n) {
			out = append(out, n)
		}
	}
	return out
}

// mirroring reports whether drover keeps issue labels and open state in step
// with the backlog: under the mirror, and for items numbered by their issue.
func (s *session) mirroring() bool {
	return s.cfg.BacklogMirror() == config.MirrorGitHub || s.cfg.Synced()
}

// publishing reports whether drover writes item requirements into issue
// bodies. Only the mirror does: under synced the body is the public text
// written for the issue, and the item can hold far more than belongs there.
func (s *session) publishing() bool { return s.cfg.BacklogMirror() == config.MirrorGitHub }

// issueOf is the number in an item's issue key, zero when it names none.
func issueOf(it backlog.Item) int {
	n, err := strconv.Atoi(strings.TrimSpace(it.Get(backlog.KeyIssue)))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// handedOn reports whether another item now speaks for its issue on the
// tracker. One issue can carry several items once new --continues has written
// a successor, and each would otherwise write its own state label and open
// state there, the merged one closing what the open one reopens. issueHeir
// says which one speaks.
func (s *session) handedOn(it backlog.Item) bool {
	n := issueOf(it)
	if n == 0 {
		return false
	}
	var naming []backlog.Item
	for _, other := range s.backlog.Items {
		if issueOf(other) == n {
			naming = append(naming, other)
		}
	}
	return len(naming) > 1 && s.issueHeir(naming).ID != it.ID
}

var memberLabel = gh.Label{Name: mirrorMember, Color: "0E8A16",
	Description: "Mirrors a drover backlog item; the backlog file is the contract"}

// mirrorBody is the whole issue body: the line saying which side is the
// contract, then the requirements between fences. It names no item id: the
// issue number is the public handle, and the frontmatter's issue key is what
// ties the two together.
func mirrorBody(requirements string) string {
	return fmt.Sprintf("This issue mirrors a drover backlog item. The backlog file is the contract: "+
		"edit the file, not this text, because nothing here is read back.\n\n%s\n%s\n%s\n",
		mirrorOpen, requirements, mirrorClose)
}

var rawMaterial = regexp.MustCompile(`(?ms)^--- raw material:.*?^--- end raw material ---[ \t]*$`)

// mirrorRequirements is the numbered list as the file holds it, continuation
// lines included, and nothing else.
//
// Intake's raw-material block is cut before anything is matched. It quotes the
// issue an item was taken in from, which is evidence rather than contract, and
// publishing it would repost somebody's report under drover's name.
func mirrorRequirements(body string) string {
	lines := strings.Split(rawMaterial.ReplaceAllString(body, ""), "\n")
	var out []string
	in := false
	for _, line := range lines {
		switch {
		case numberedLine.MatchString(line):
			in = true
		case !in:
			continue
		case strings.TrimSpace(line) != "" && line[0] != ' ' && line[0] != '\t':
			in = false
			continue
		}
		out = append(out, strings.TrimRight(line, " \t"))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// numberedLine is backlog's requirement pattern with text required, so the
// scaffold's bare "1." placeholders are not a list.
var numberedLine = regexp.MustCompile(`^\d+\.[ \t]+\S`)

// published is the requirements text an issue body carries between the fences,
// and false when either fence is gone.
func published(body string) (string, bool) {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	_, rest, ok := strings.Cut(body, mirrorOpen)
	if !ok {
		return "", false
	}
	text, _, ok := strings.Cut(rest, mirrorClose)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(text), true
}

// depIssues resolves each dep to the issue its item names. A dep with no
// readable item or no issue key is returned by id, for the caller to name.
func (s *session) depIssues(it backlog.Item) (nums []int, unlinked []string) {
	for _, dep := range it.Deps() {
		di, err := s.item(dep)
		if err != nil || issueOf(di) == 0 {
			unlinked = append(unlinked, dep)
			continue
		}
		nums = append(nums, issueOf(di))
	}
	return nums, unlinked
}

// mirrorWarn reports a tracker write that did not happen. Every caller carries
// on afterwards: the file is the contract and it is already written, so a
// tracker nobody can reach costs the mirror and never the command.
//
// It and every progress line here go to stderr, as the launch banner does: run
// and drive reach the mirror mid-command, and stdout under drive --json carries
// one object per line and nothing else.
func mirrorWarn(format string, args ...any) {
	fmt.Fprintf(errOut, "  ! mirror: "+format+"; drover check lists it until it finishes\n", args...)
}

// publish brings the item's issue in line with its file, opening the issue when
// the item names none. accept is the one caller: it is where an item becomes a
// contract, and running it again on an accepted item is how a mirror that fell
// behind is repaired.
//
// An issue opened here changes what its dependents' issues should carry, since
// each of them is now blocked by a number that did not exist a moment ago. A
// batch accept in backlog order publishes the dependent first, so the link is
// written from this side as well as from the dependent's own publish.
//
// The only error returned is a local one: an issue opened whose number could not
// be written back. Every tracker failure is reported and swallowed.
func (s *session) publish(it backlog.Item) error {
	if !s.mirroring() {
		return nil
	}
	if !s.publishing() {
		if issueOf(it) != 0 {
			s.mirrorSync(it, false)
		}
		return nil
	}
	id := it.ID.Bare()
	if issueOf(it) == 0 {
		n, err := gh.CreateIssue(s.labels(), it.Title(), mirrorBody(mirrorRequirements(it.Body)), []gh.Label{memberLabel}, 0)
		if err != nil {
			mirrorWarn("%s was not published: %v", id, err)
			return nil
		}
		if n == 0 {
			mirrorWarn("%s was published and gh printed no issue number, so %s carries none; "+
				"find it under the %q label and set issue: by hand before accepting again", id, rel(s.cfg.Root, it.Path), mirrorMember)
			return nil
		}
		if err := s.recordIssue(it, n); err != nil {
			return fmt.Errorf("issue #%d opened for %s, but its number would not write to %s: %w.\n"+
				"Set issue: %d there by hand, or the next accept opens a second one",
				n, id, rel(s.cfg.Root, it.Path), err, n)
		}
		fmt.Printf("published: %s as issue %s (the file stays the contract)\n", id, s.issueRefTo(os.Stdout, n))
		// The dependents resolve this item's issue through the loaded backlog,
		// which still holds the body without the number.
		s.mirrorReloaded(id, true)
		return nil
	}
	s.mirrorSync(it, true)
	return nil
}

// recordIssue writes the issue key and records the body row, so the write reads
// as drover's own rather than a hand edit.
func (s *session) recordIssue(it backlog.Item, number int) error {
	lines, err := bodyLines(it.Path)
	if err != nil {
		return err
	}
	written, err := setFrontmatter(lines, backlog.KeyIssue, strconv.Itoa(number), s.cfg.DeclaredKeys())
	if err != nil {
		return err
	}
	return s.writeBody(it, "accept", written)
}

// mirrorState rewrites the item's state label after drover changed the state.
// One read and at most one write; nothing when the project does not mirror or
// the issue is not drover's.
func (s *session) mirrorState(it backlog.Item, state string) {
	m, ok := s.mirrored(it)
	if !ok {
		return
	}
	s.writeState(m, it.ID.Bare(), state)
}

// mirrorNow is mirrorState with the state read off the backlog as it stands.
// It is for a change that moves the item alone: a run ending moves it to ran,
// which no other item's state or links derive from.
func (s *session) mirrorNow(it backlog.Item) {
	state, _ := s.workState(it, s.cfg.LogDir())
	s.mirrorState(it, state)
}

// mirrorAround is the mirror's half of every command that changes what the
// mirror derives for an item without publishing it: finish, drive's
// reconciliation of a merge, mark-merged, unmark-merged, split and unaccept. The caller passes
// the item as it now stands on disk.
func (s *session) mirrorAround(it backlog.Item) {
	if s.mirroring() {
		s.mirrorSync(it, false)
	}
}

// mirrorReloaded is mirrorSync for a caller that has just rewritten the item's
// body: workState reads deps and the stop marker off the loaded item, so
// the backlog is read again first. The body is already written, so a backlog
// that will not reload costs the mirror and never the command.
//
// publishing is honored only for an item that reloads accepted: unshelve can
// revive a scaffold, and a scaffold's draft is published by accept alone.
func (s *session) mirrorReloaded(id string, publishing bool) {
	if !s.mirroring() {
		return
	}
	err := s.reload()
	var it backlog.Item
	if err == nil {
		it, err = s.item(id)
	}
	if err != nil {
		mirrorWarn("%s's issue was not rewritten, because the backlog would not reload: %v", id, err)
		return
	}
	s.mirrorSync(it, publishing && !s.isScaffold(it))
}

// mirrorShelved retires the issue of a body just moved to the shelf: the
// drover:deferred label in place of its state's, and closed as not planned. A
// shelved body is never parsed again, so this is the last write its issue gets
// until unshelve, and check's MIRROR SHELVED is what reports one that failed.
func (s *session) mirrorShelved(id backlog.ID, path string) {
	if !s.mirroring() {
		return
	}
	bare := id.Bare()
	meta, err := s.shelvedMeta(path)
	if err != nil {
		fmt.Fprintf(errOut, "  ! mirror: %s moved, and its issue, if it names one, was not closed: %v\n", bare, err)
		return
	}
	m, ok := s.mirrored(backlog.Item{ID: id, Path: path, Meta: meta})
	if !ok {
		return
	}
	s.writeState(m, bare, stateShelved)
	if !strings.EqualFold(m.State, "OPEN") {
		return
	}
	if err := gh.CloseNotPlanned(s.labels(), m.Number, "Closed as not planned."); err != nil {
		mirrorWarn("%v", err)
		return
	}
	fmt.Fprintf(errOut, "  ✓ %s closed as not planned: %s is shelved\n", s.issueRefTo(os.Stderr, m.Number), bare)
}

// shelvedMeta reads a shelved body's frontmatter and nothing else. Nothing
// renders off the shelf, so the one key read here is the issue it names.
func (s *session) shelvedMeta(path string) (map[string]string, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- a body under the configured shelf
	if err != nil {
		return nil, err
	}
	meta, _, err := backlog.ParseFrontmatter(path, data, s.cfg)
	return meta, err
}

// mirrorSync writes everything the mirror derives from one item: its own
// issue's state label, open or closed state and blocked-by links, the
// requirements too when publishing, and then each mirrored dependent's label and
// its link to this item's issue.
//
// The dependents are written because workState derives blocked from deps that
// have not merged and depIssues reads each dep's issue key, so a change to this
// item moves them without anything being written about them. Only direct
// dependents move: an item two hops away is still blocked on the one between.
//
// The item's own label is written outright, because the caller just changed its
// state. A dependent's label is left alone where it already fits, so a running
// label a live session put there survives a finish that unblocked it.
// Closing is not a disposition and needs none: the issue was drover's index
// entry for the item.
func (s *session) mirrorSync(it backlog.Item, publishing bool) {
	id := it.ID.Bare()
	logDir := s.cfg.LogDir()
	if m, ok := s.mirrored(it); ok {
		if publishing && s.publishing() {
			s.writeRequirements(m, it)
		}
		state, _ := s.workState(it, logDir)
		s.writeState(m, id, state)
		s.writeOpen(m, id, state == stateDone)
		s.writeLinks(m, it, publishing)
		s.syncCarried(it, state)
	}
	for _, dep := range s.mirroredDependents(id) {
		m, ok := s.mirrored(dep)
		if !ok {
			continue
		}
		if state, _ := s.workState(dep, logDir); !s.labelFits(m, state) {
			s.writeState(m, dep.ID.Bare(), state)
		}
		s.writeLinks(m, dep, false)
	}
}

// carriedIssues are the issues in the item's closes key other than its own:
// the ones it carries for reports that came in separately.
func carriedIssues(it backlog.Item) []int {
	own := issueOf(it)
	var out []int
	for _, n := range backlog.Ints(it.Get(closesKey)) {
		if n != own {
			out = append(out, n)
		}
	}
	return out
}

// carriedIssue reads one carried issue for a label write: under synced every
// issue is drover's to label, and under the mirror only one it opened.
func (s *session) carriedIssue(number int, id string) (mirrorIssue, bool) {
	is, err := gh.View(s.labels(), number)
	if err != nil {
		mirrorWarn("issue %s, carried by %s, could not be read, so its label was not written: %v", s.issueRefTo(os.Stderr, number), id, err)
		return mirrorIssue{}, false
	}
	m := asMirror(is)
	return m, m.Member || s.cfg.Synced()
}

// mirrorCarried is what an issue gets when it joins an item's closes key: one
// comment naming the issue that now carries it, and that item's state label,
// so whoever filed it sees the work moving rather than nothing. It is not
// closed here: finish closes it on the disposition a reviewer records.
func (s *session) mirrorCarried(it backlog.Item, numbers []int) {
	if !s.mirroring() {
		return
	}
	id, own := it.ID.Bare(), issueOf(it)
	state, _ := s.workState(it, s.cfg.LogDir())
	for _, n := range numbers {
		if n == own {
			continue
		}
		m, ok := s.carriedIssue(n, id)
		if !ok {
			continue
		}
		// An item id resolves only against the operator's backlog, so the
		// comment names the carrying issue or says nothing.
		if own != 0 {
			body := fmt.Sprintf("Carried by #%d.", own)
			if err := gh.Comment(s.labels(), n, body); err != nil {
				mirrorWarn("%v", err)
			} else {
				fmt.Fprintf(errOut, "  ✓ %s: carried by %s\n", s.issueRefTo(os.Stderr, n), s.issueRefTo(os.Stderr, own))
			}
		}
		s.writeState(m, id, state)
	}
}

// syncCarried keeps each carried issue's state label on the carrying item's.
// A merged item's label goes only on the issues its review recorded fixed,
// since finish leaves the others open and merged would misreport them.
//
// Synced alone: the mirror labels issues it opened, and a reconcile there must
// not reach the reports a closes key names, which only finish answers.
func (s *session) syncCarried(it backlog.Item, state string) {
	if !s.cfg.Synced() {
		return
	}
	id := it.ID.Bare()
	closing := map[int]bool{}
	for _, r := range s.ledger.Resolutions(id) {
		closing[r.Issue] = r.Closes()
	}
	for _, n := range carriedIssues(it) {
		if state == stateDone && !closing[n] {
			continue
		}
		if m, ok := s.carriedIssue(n, id); ok && !s.labelFits(m, state) {
			s.writeState(m, id, state)
		}
	}
}

// mirroredDependents are the items naming id on deps: that name an issue.
func (s *session) mirroredDependents(id string) []backlog.Item {
	var out []backlog.Item
	for _, it := range s.backlog.Items {
		if issueOf(it) != 0 && slices.Contains(it.Deps(), id) {
			out = append(out, it)
		}
	}
	return out
}

// reportMirror is finish --no-tracker's line: the mirror writes it did not make.
func (s *session) reportMirror(it backlog.Item) {
	if !s.mirroring() {
		return
	}
	var issues []int
	if n := issueOf(it); n != 0 {
		issues = append(issues, n)
	}
	var ids []string
	for _, dep := range s.mirroredDependents(it.ID.Bare()) {
		issues = append(issues, issueOf(dep))
		ids = append(ids, dep.ID.Bare())
	}
	if len(issues) == 0 {
		return
	}
	fix := "drover accept " + strings.Join(append([]string{it.ID.Bare()}, ids...), " ")
	fmt.Fprintf(errOut, "  · --no-tracker: %s not relabeled or closed; %s brings the mirror up to date\n",
		s.issueRefsTo(os.Stderr, issues), fix)
}

// mirrored reads the item's issue, links included, when the project mirrors and
// drover opened it. An intaken item's issue is the report it came from, and
// rewriting anything on it would replace somebody's words with drover's.
func (s *session) mirrored(it backlog.Item) (mirrorIssue, bool) {
	number := issueOf(it)
	if !s.mirroring() || number == 0 || s.handedOn(it) {
		return mirrorIssue{}, false
	}
	is, err := gh.ViewLinked(s.labels(), number)
	if err != nil {
		mirrorWarn("issue %s for %s could not be read, so its labels and links were not written: %v", s.issueRefTo(os.Stderr, number), it.ID.Bare(), err)
		return mirrorIssue{}, false
	}
	m := asMirror(is)
	return m, m.Member || s.numberedBy(it)
}

// numberedBy reports whether the item is numbered by its issue, which under
// synced is what makes the issue drover's to label.
func (s *session) numberedBy(it backlog.Item) bool {
	return s.cfg.Synced() && it.ID.Prefix == config.TrackerPrefix
}

// mirrorRead is what check lists the tracker by: the membership label, or under
// synced every state label, since synced writes no membership label. drover's
// own names are read too, so an issue not yet relabeled is still compared.
func (s *session) mirrorRead() []string {
	if !s.cfg.Synced() {
		return []string{mirrorMember}
	}
	seen := map[string]bool{}
	var names []string
	for _, state := range sortedStates() {
		for _, name := range []string{s.stateLabelName(state), config.LegacyStatePrefix + stateRoles[state]} {
			if name != "" && !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return names
}

// writeState leaves at most one state label on the issue: state's, or none
// when the project writes none for it.
func (s *session) writeState(m mirrorIssue, id, state string) {
	s.writeBoardStatus(m, id, state)
	want, wanted := s.stateLabel(state)
	var remove []string
	have := false
	for _, l := range s.stateLabelsOn(m) {
		if wanted && strings.EqualFold(l, want.Name) {
			have = true
			continue
		}
		remove = append(remove, l)
	}
	var add []gh.Label
	if wanted && !have {
		add = []gh.Label{want}
	}
	if len(add) == 0 && len(remove) == 0 {
		return
	}
	what := want.Name
	if !wanted {
		what = "no state label"
	}
	if err := gh.EditIssue(s.labels(), m.Number, add, remove, nil); err != nil {
		mirrorWarn("issue %s is not labeled %s for %s: %v", s.issueRefTo(os.Stderr, m.Number), what, id, err)
		return
	}
	fmt.Fprintf(errOut, "  ✓ %s: %s\n", s.issueRefTo(os.Stderr, m.Number), what)
}

// assignIssue assigns the item's own issue to [github] assignee as work on it
// starts, in every tracker mode: an issue intake brought in is worked on as much
// as one drover opened. A failure warns and never stops the session.
func (s *session) assignIssue(it backlog.Item) {
	n := issueOf(it)
	if s.cfg.GitHub.Assignee == "" || n == 0 || s.handedOn(it) {
		return
	}
	if err := gh.Assign(s.labels(), "issue", n); err != nil {
		mirrorWarn("%v", err)
	}
}

// boardRead is one board as read for one project, or why it could not be.
type boardRead struct {
	board gh.Board
	repo  string
	err   error
}

// boards caches each project's board for the life of the process: a drive
// writes a state per item per stage, and reading the board's fields for each
// would double what every write costs. Keyed by project root, because tests
// and a re-executed drive open more than one project in one process.
var boards sync.Map

// board is [github] board read once, with the repository's URL that issue
// URLs are built from. The error is kept too, so a board that will not read
// warns once per process rather than once per write.
func (s *session) board() (gh.Board, string, error) {
	owner, number, ok := s.cfg.Board()
	if !ok {
		return gh.Board{}, "", errors.New("no board")
	}
	key := s.cfg.Root + "\x00" + s.cfg.GitHub.Board + "\x00" + s.cfg.BoardField()
	if v, ok := boards.Load(key); ok {
		r := v.(boardRead)
		return r.board, r.repo, r.err
	}
	var r boardRead
	r.repo, r.err = gh.RepoURL(s.labels())
	if r.err == nil {
		r.board, r.err = gh.LoadBoard(s.labels(), owner, number, s.cfg.BoardField())
	}
	if r.err != nil {
		mirrorWarn("[github] board: %v; no board status is written", r.err)
	}
	v, _ := boards.LoadOrStore(key, r)
	r = v.(boardRead)
	return r.board, r.repo, r.err
}

// writeBoardStatus sets the issue's status on [github] board to what the
// state maps to, adding the issue to the board when it is not on it. It writes
// only a change: the issue read that precedes it carries the issue's status on
// each board, so a state the board already shows costs no call.
func (s *session) writeBoardStatus(m mirrorIssue, id, state string) {
	if s.cfg.GitHub.Board == "" {
		return
	}
	role, ok := stateRoles[state]
	if !ok {
		return
	}
	want := s.cfg.BoardOption(role)
	if want == "" {
		return
	}
	b, repo, err := s.board()
	if err != nil {
		return
	}
	if have, on := m.Boards[b.Title]; on && strings.EqualFold(have, want) {
		return
	}
	url := fmt.Sprintf("%s/issues/%d", repo, m.Number)
	if err := b.SetStatus(s.labels(), url, want); err != nil {
		mirrorWarn("issue %s is not at %s on its board for %s: %v", s.issueRefTo(os.Stderr, m.Number), want, id, err)
		return
	}
	fmt.Fprintf(errOut, "  ✓ %s: %s %s on %s\n", s.issueRefTo(os.Stderr, m.Number), b.Field, want, b.Title)
}

// writeOpen closes or reopens the issue to match whether the item merged.
func (s *session) writeOpen(m mirrorIssue, id string, done bool) {
	open := strings.EqualFold(m.State, "OPEN")
	switch {
	case done && open:
		comment := "Completed."
		if change := s.changeRef(id); change != "" {
			comment = "Fixed by " + change + "."
		}
		if err := gh.Close(s.labels(), m.Number, comment); err != nil {
			mirrorWarn("%v", err)
			return
		}
		fmt.Fprintf(errOut, "  ✓ %s closed: %s is recorded done\n", s.issueRefTo(os.Stderr, m.Number), id)
	case !done && !open:
		if err := gh.Reopen(s.labels(), m.Number, "Reopened: the work for this is not finished."); err != nil {
			mirrorWarn("%v", err)
			return
		}
		fmt.Fprintf(errOut, "  ✓ %s reopened: %s is not recorded done\n", s.issueRefTo(os.Stderr, m.Number), id)
	}
}

// writeRequirements rewrites the issue's requirements where they differ from the file's.
func (s *session) writeRequirements(m mirrorIssue, it backlog.Item) {
	reqs := mirrorRequirements(it.Body)
	got, ok := published(m.Body)
	if ok && got == reqs {
		return
	}
	body := mirrorBody(reqs)
	if err := gh.EditIssue(s.labels(), m.Number, nil, nil, &body); err != nil {
		mirrorWarn("issue %s still carries %s's old requirements: %v", s.issueRefTo(os.Stderr, m.Number), it.ID.Bare(), err)
	} else if ok {
		fmt.Fprintf(errOut, "  ✓ %s: requirements rewritten from %s\n", s.issueRefTo(os.Stderr, m.Number), rel(s.cfg.Root, it.Path))
	}
}

// writeLinks adds the blocked-by links the issue lacks for the item's deps.
// named is whether to say which deps have no issue to link, which publish does
// and the relabeling commands do not repeat.
func (s *session) writeLinks(m mirrorIssue, it backlog.Item, named bool) {
	deps, unlinked := s.depIssues(it)
	if named && len(unlinked) > 0 {
		fmt.Fprintf(errOut, "  · %s: no blocked-by link for %s, which %s no issue\n",
			s.issueRefTo(os.Stderr, m.Number), strings.Join(unlinked, ", "), plural(len(unlinked), "names", "name"))
	}
	missing := m.missingLinks(deps)
	if len(missing) == 0 {
		return
	}
	if err := gh.AddBlockedBy(s.labels(), m.Number, missing); err != nil {
		mirrorWarn("%v", err)
		return
	}
	fmt.Fprintf(errOut, "  ✓ %s: blocked by %s\n", s.issueRefTo(os.Stderr, m.Number), s.issueRefsTo(os.Stderr, missing))
}
