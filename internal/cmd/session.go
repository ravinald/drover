package cmd

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravinald/drover/internal/backlog"
	"github.com/ravinald/drover/internal/config"
	"github.com/ravinald/drover/internal/lease"
	"github.com/ravinald/drover/internal/ledger"
	"github.com/ravinald/drover/internal/prompts"
	"github.com/ravinald/drover/internal/runner"
)

// session is the three things nearly every command needs: where the project
// keeps its work, what that work is, and what has been recorded about it.
type session struct {
	cfg     *config.Config
	backlog *backlog.Backlog
	ledger  *ledger.Ledger
	// shelf is the retired-bodies directory, empty when the project configures
	// none. Two commands consult it and nothing else may: it carries ids, not
	// work, and anything that rendered from it would show a backlog of items
	// nobody intends to do.
	shelf *backlog.Shelf
	// announced holds the renamed ids current has already named, so a command
	// resolving one id many times says it once.
	announced map[string]bool
	// tree is the worktree drive opened for the item in hand, empty everywhere
	// else. Records stay at cfg.Root whatever it holds: tree answers where the
	// work happens, never where it is written down.
	tree string
	// trunkResults is what each gate said about the trunk alone, by trunk commit
	// and gate command, for the life of one drive. Every item caught up to the
	// same trunk commit asks the same question of it.
	trunkResults map[string]trunkResult
	// slot is this item's place in a drive's schedule, nil everywhere else.
	slot *driveSlot
	// inputs is what a drive's session runs under, so a stage boundary can
	// tell a resume that reloaded them from one that changed nothing.
	inputs *driveInputs
	// resumeAt is the boundary an item carried across a drive's re-exec held
	// at, nil for every item the drive dispatched itself.
	resumeAt *lease.Hold
	// forgeURL is the repository's web address once a link needed it: nil until
	// asked, empty when gh could not say.
	forgeURL *string
	// offline is a command told by --no-tracker to ask the forge nothing. A link
	// is then built only from a URL already in hand, never by asking gh for one.
	offline bool
	// zone is a --tz for this one call, nil to take [status] timezone.
	zone *time.Location
	// window is a --window for this one call, zero for defaultWindow.
	window int
	// verifyID, verifyMS and verifyHead are a [verify] run's wall time, and the
	// commit it passed on when it passed, waiting for the next row drive writes
	// for that item, which carries them as verify_ms and verify_head.
	verifyID   string
	verifyMS   int64
	verifyHead string
	// conflict is the trunk merge drive left conflicted in the worktree before
	// the round in hand, nil when the round started clean. The round's prompt,
	// its implement stage row and its review all read it.
	conflict *prompts.Conflict
	// mergeResuming is true while a merge-path resume runs driveFinish, the one
	// stretch where a catch-up conflict goes to resolve_conflict instead of a park.
	mergeResuming bool
}

// location is the zone status reports times in.
func (s *session) location() *time.Location {
	if s.zone != nil {
		return s.zone
	}
	return s.cfg.Status.Location()
}

// workDir is the checkout the item in hand is built in: its own worktree under
// drive, the operator's checkout under every other command.
func (s *session) workDir() string {
	if s.tree != "" {
		return s.tree
	}
	return s.cfg.Root
}

// where is what a launched session needs: the checkout to work in, and the
// project to report to, which differ under drive.
func (s *session) where() runner.Where {
	return runner.Where{Dir: s.workDir(), Root: s.cfg.Root}
}

func open() (*session, error) {
	wd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(wd)
	if err != nil {
		return nil, err
	}
	enroll(cfg)
	return openFrom(cfg)
}

// openFrom is open's second half: the work and the record, once the config is
// settled. The two are apart because check has a decision to make between them.
// A project whose own file declares no schema_version loads fine when the
// per-user file declares the current one, and that project has to be reported
// before anything opens a backlog or a ledger: an unreadable one otherwise
// answers first, with an error about a path rather than about the version.
func openFrom(cfg *config.Config) (*session, error) {
	c, err := backlog.Load(cfg.Abs(cfg.Paths.Backlog), cfg.Prefixes(), cfg)
	if err != nil {
		return nil, err
	}
	l, err := ledger.Load(cfg.Abs(cfg.Paths.Ledger))
	if err != nil {
		return nil, err
	}
	sh, err := backlog.LoadShelf(cfg.Abs(cfg.Paths.Shelf), cfg.Prefixes())
	if err != nil {
		return nil, err
	}
	return &session{cfg: cfg, backlog: c, ledger: l, shelf: sh}, nil
}

// record appends a row and keeps the loaded ledger in step, so a command that
// reads the record back after writing it — `run` capturing a report, `finish`
// resolving who to attribute the work to — sees what it just wrote rather than
// the file as it stood when the process started.
//
// A usage row takes no waiting verify time, which belongs to the item's next
// row of work, and lands in the loaded ledger's Usage where Load would put it.
func (s *session) record(row ledger.Row) error {
	if row.Usage == nil {
		row = s.verifyStamp(row)
	}
	row = ledger.Stamp(driveStamp(row))
	path := s.cfg.Abs(s.cfg.Paths.Ledger)
	if row.Usage != nil {
		// A usage backfill in another process may have read this session's
		// log the moment its result landed. One session is one row, whoever
		// wrote it, or the session counts twice.
		wrote, err := ledger.AppendUnless(path, row, func(l *ledger.Ledger) bool {
			return row.SessionID != "" && l.HasSession("", row.SessionID)
		})
		if err != nil || !wrote {
			return err
		}
		s.ledger.Usage = append(s.ledger.Usage, row)
		return nil
	}
	if err := ledger.Append(path, row); err != nil {
		return err
	}
	s.ledger.Rows = append(s.ledger.Rows, row)
	appended()
	return nil
}

// verifyStamp moves a waiting gate time onto row when row is the gated item's.
// A row for any other item leaves it waiting.
func (s *session) verifyStamp(row ledger.Row) ledger.Row {
	if s.verifyID != "" && row.ID == s.verifyID && row.VerifyMS == 0 {
		row.VerifyMS, row.VerifyHead = s.verifyMS, s.verifyHead
		s.verifyID, s.verifyMS, s.verifyHead = "", 0, ""
	}
	return row
}

// recordDone records a completion unless the ledger on disk already holds one,
// and reports whether it wrote. A drive and an operator's finish can record one
// merge from two processes, and each read its ledger before the other wrote, so
// the question is asked again under the ledger's lock. A row it skips means the
// other process wrote first, and the loaded ledger is read again rather than
// left missing that row.
func (s *session) recordDone(row ledger.Row) (bool, error) {
	path := s.cfg.Abs(s.cfg.Paths.Ledger)
	row = ledger.Stamp(driveStamp(s.verifyStamp(row)))
	wrote, err := ledger.AppendUnless(path, row, func(l *ledger.Ledger) bool { return l.State(row.ID).Merged })
	switch {
	case err != nil:
		return false, err
	case wrote:
		s.ledger.Rows = append(s.ledger.Rows, row)
		appended()
		return true, nil
	}
	l, err := ledger.Load(path)
	if err != nil {
		return false, err
	}
	s.ledger = l
	return false, nil
}

// launched records which runner drover resolved for one stage of an item. It
// is written before the launch: a session killed halfway still happened, and a
// row written afterwards would be missing from exactly the runs worth auditing.
//
// A review row also carries the body's digest as the session found it, which
// is what the end of the pass is compared against. An implement row does not:
// an implementer edits the body legitimately and nothing reads that digest.
//
// It returns where the session runs, carrying the launch id the row recorded,
// so the caller hands runner.Run the id the ledger already holds.
func (s *session) launched(it backlog.Item, cmd, stage, name string) (runner.Where, error) {
	at := s.where()
	at.Session = runner.NewSession()
	row := ledger.Row{ID: it.ID.Bare(), Stage: stage, Runner: name, Session: at.Session, Date: ledger.Today(),
		Conflict: stage == ledger.StageImplement && s.conflict != nil}
	// The branch as rendered now, which is the one this session works on, so
	// status names a running item's branch before its first push records a head.
	if stage != ledger.StageDraft {
		if b, err := s.branchFor(it); err == nil {
			row.Branch = b
		}
	}
	if stage == ledger.StageReview {
		sum, err := bodyDigest(it.Path)
		if err != nil {
			return at, err
		}
		by := ledger.BodyRow(it.ID.Bare(), sum, s.author(cmd))
		row.Body, row.Cmd, row.Actor, row.Agent = by.Body, by.Cmd, by.Actor, by.Agent
	}
	if err := s.record(row); err != nil {
		return at, err
	}
	if stage == ledger.StageImplement {
		s.mirrorState(it, stateRunning)
		s.assignIssue(it)
	}
	return at, nil
}

// wroteBody records the digest of a body drover just wrote, so the next
// comparison reads the write as drover's own rather than a hand edit. Called
// after the write succeeds, never before: a row for a write that failed would
// vouch for bytes that are not on disk.
//
// cmd is the drover command doing the writing, named by the caller rather than
// read off the process: drive writes through request-changes in-process, and
// the body is request-changes' however it was reached.
func (s *session) wroteBody(id, cmd string, written []byte) error {
	return s.record(ledger.BodyRow(id, bodySum(written), s.author(cmd)))
}

// Variables an interactive agent sets in the shell it runs commands from, the
// one way a command typed into an operator's terminal can tell that an agent
// typed it. codex sets CODEX_THREAD_ID for every command its threads run
// (codex-rs/protocol/src/shell_environment.rs, create_env).
const (
	envClaudeCode  = "CLAUDECODE"
	envCodexThread = "CODEX_THREAD_ID"
)

// author is who a row this process writes is by. A session drover launched
// names its agent from the runner its stage row recorded, which is what drover
// itself resolved; the environment answers only for a terminal drover did not
// start, where nothing else can.
func (s *session) author(cmd string) ledger.Author {
	a := ledger.Author{Cmd: cmd, Actor: runner.ActorOperator}
	if !runner.Launched() {
		a.Agent = interactiveAgent()
		return a
	}
	a.Actor = runner.ActorAgent
	if runner.Supervising() {
		a.Actor = runner.ActorSupervisor
	}
	if st, ok := s.ledger.StageOf(runner.Session()); ok {
		a.Agent = st.Runner
	}
	return a
}

// interactiveAgent names the agent driving this terminal, empty for a person
// or an agent that marks its shell with nothing drover knows.
func interactiveAgent() string {
	switch {
	case os.Getenv(envClaudeCode) == "1":
		return "claude"
	case os.Getenv(envCodexThread) != "":
		return "codex"
	}
	return ""
}

// recordOrigin writes the origin row for an item mint just created.
func (s *session) recordOrigin(id string, o ledger.Origin) error {
	a := s.author(o.Cmd)
	o.Actor, o.Agent, o.Session = a.Actor, a.Agent, runner.Session()
	return s.record(ledger.Row{ID: id, Origin: &o, Date: ledger.Today()})
}

// bodyDigest is the digest of an item file as it stands on disk.
func bodyDigest(path string) (string, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- the path came from the backlog
	if err != nil {
		return "", err
	}
	return bodySum(b), nil
}

// attribution resolves who to credit with the work: the --runner flag, then the
// runner the recorded run actually used, then the project default. The flag
// defaults to empty rather than to a runner name so that "the operator said
// nothing" stays distinguishable here from "the operator named claude".
func (s *session) attribution(flag, id string) string {
	if flag != "" {
		return flag
	}
	if r := s.ledger.State(id).Implementer; r != "" {
		return r
	}
	return s.cfg.Run.DefaultRunner
}

// warnUndeclaredRunner reports a --runner on finish or mark-merged naming nobody the
// project declares.
//
// It warns rather than refuses, which is the split run, draft and review do not
// have. There the value selects an executable and an unknown one cannot launch;
// here it is attribution, and a runner that did the work outside drover has no
// [runners] entry to match. Refusing would make the honest record of an outside
// run impossible to write.
//
// So the only thing left is a typo drover cannot tell from a legitimate outside
// runner. Naming the value and the declared set lets the operator see which it
// was, before the row becomes permanent.
func warnUndeclaredRunner(w io.Writer, flag string, declared map[string]runner.Spec) {
	if flag == "" {
		return
	}
	if _, ok := declared[flag]; ok {
		return
	}
	fmt.Fprintf(w, "warn: --runner %q is not declared in [runners] (declared: %s).\n",
		flag, strings.Join(keys(declared), ", "))
	fmt.Fprintf(w, "      Recording it as given. Attribution takes the name you supply, "+
		"because a runner that ran the work outside drover has no entry to match.\n")
}

// done reports completion for a bare id.
func (s *session) done(id string) bool { return s.ledger.State(id).Merged }

// idState is what drover found behind an id, and the token --json carries for
// it. Its underlying type is the token so that a state and the word for it
// cannot drift apart: one vocabulary, in the report, the brief and the table.
type idState string

const (
	idReadable   idState = "readable"   // a body in the backlog, parsed
	idUnparsed   idState = "unparsed"   // a body on disk whose frontmatter will not parse
	idShelved    idState = "shelved"    // retired to the shelf
	idAbsent     idState = "absent"     // no body in either directory
	idUnresolved idState = "unresolved" // not an id this project can parse
)

// phrase is the sentence for a state with no readable body, empty for one
// drover read. check's wording, so a reader who has seen one report recognizes
// the brief and the table.
func (st idState) phrase() string {
	switch st {
	case idUnparsed:
		return "will not parse"
	case idShelved:
		return "is shelved"
	case idAbsent:
		return "has no body"
	case idUnresolved:
		return "does not resolve to an item id"
	}
	return ""
}

// resolve answers "what is this id", and is the only thing that answers it.
// check, the prompt, show and every command taking an id read it: two
// classifiers over the same states let check call a dep shelved while run
// calls the same dep merged, or shelve call a body missing that check read
// seconds earlier.
//
// The path is where the body sits, empty for the two states with no file.
func (s *session) resolve(bare string) (idState, string) {
	id, err := backlog.ParseID(bare, s.cfg.Prefixes())
	if err != nil {
		return idUnresolved, ""
	}
	if it, ok := s.backlog.Find(id); ok {
		return idReadable, it.Path
	}
	// On disk first: a body in the backlog directory is the one that would render,
	// so repairing it is the fix even when a shelved copy of the id exists.
	if path, ok := s.bodyPath(id); ok {
		return idUnparsed, path
	}
	if path, ok := s.shelf.Path(id); ok {
		return idShelved, path
	}
	return idAbsent, ""
}

// item resolves a bare id to its body, with an error naming what a caller can
// do about a miss.
func (s *session) item(bare string) (backlog.Item, error) {
	bare = s.current(bare)
	id, err := s.parseID(bare)
	if err != nil {
		return backlog.Item{}, err
	}
	state, path := s.resolve(bare)
	if state != idReadable {
		if state != idUnparsed {
			if err := s.carriedMiss(id); err != nil {
				return backlog.Item{}, err
			}
		}
		return backlog.Item{}, s.unresolved(id, state, path)
	}
	it, _ := s.backlog.Find(id)
	return it, nil
}

// carrier is the item that carries issue number for another: its closes key
// names the number and the item is not numbered by it. An unmerged carrier
// answers before a merged one, because the open one is where the work is.
func (s *session) carrier(number int) (backlog.Item, bool) {
	var merged backlog.Item
	found := false
	for _, it := range s.backlog.Items {
		if issueOf(it) == number || (it.ID.Prefix == config.TrackerPrefix && it.ID.Num == number) {
			continue
		}
		if !containsInt(backlog.Ints(it.Get(closesKey)), number) {
			continue
		}
		if !s.done(it.ID.Bare()) {
			return it, true
		}
		if !found {
			merged, found = it, true
		}
	}
	return merged, found
}

// carriedBy is the item that now speaks for an id with no live body: for a GH
// id, the item carrying its issue; for any id, the item a fold moved its
// requirements onto. The sentence says which, for the refusal and for show.
func (s *session) carriedBy(id backlog.ID) (string, string, bool) {
	bare := id.Bare()
	if id.Prefix == config.TrackerPrefix && id.Seq == 0 && id.Sub == "" {
		if it, ok := s.carrier(id.Num); ok {
			parent := it.ID.Bare()
			return parent, fmt.Sprintf("%s is carried by %s (#%d is in its closes)", bare, parent, id.Num), true
		}
	}
	if s.ledger != nil {
		if parent, ok := s.ledger.FoldedInto(bare); ok {
			return parent, fmt.Sprintf("%s was folded into %s, which holds its requirements", bare, parent), true
		}
	}
	return "", "", false
}

// carriedByBare is carriedBy for an id as typed.
func (s *session) carriedByBare(bare string) (string, string, bool) {
	id, err := backlog.ParseID(bare, s.cfg.Prefixes())
	if err != nil {
		return "", "", false
	}
	return s.carriedBy(id)
}

// carriedMiss answers a command naming an id another item speaks for, with
// the command to run on that item instead. It is the same miss as a shelved
// id, one sentence more useful, and exits the same way. Nothing is run on the
// parent unasked: the operator named something else, and a run is not a read.
func (s *session) carriedMiss(id backlog.ID) error {
	parent, why, ok := s.carriedBy(id)
	if !ok {
		return nil
	}
	if invokedAs == "" {
		return fmt.Errorf("%s: name %s instead", why, parent)
	}
	return fmt.Errorf("%s: run drover %s %s", why, invokedAs, parent)
}

// ref is how output meant for the operator names an item. Under synced, once
// the item has a pull request, the operator is as likely to be looking at the
// PR as at the issue, so the pair is named: GH493/PR510. Anything a command
// takes as an argument, and every --json field, stays the bare id.
func (s *session) ref(id string) string {
	if s == nil || s.cfg == nil || !s.cfg.Synced() || s.ledger == nil {
		return id
	}
	if n, _ := s.ledger.PR(id); n > 0 {
		return fmt.Sprintf("%s/PR%d", id, n)
	}
	return id
}

// prRef reads PR510 as a pull request number, under synced and only where no
// namespace already claims the PR prefix.
func (s *session) prRef(bare string) (int, bool) {
	if !s.cfg.Synced() || slices.Contains(s.cfg.Prefixes(), "PR") {
		return 0, false
	}
	m := prRefPattern.FindStringSubmatch(bare)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil && n > 0
}

var prRefPattern = regexp.MustCompile(`^(?i:pr)#?([0-9]+)$`)

// body resolves a bare id to the file holding it, parsed or not. shelve is why
// this is separate from item: retiring a body that will not read is the case
// that verb exists for, and a rename needs a path rather than a parsed item.
func (s *session) body(bare string) (backlog.ID, string, error) {
	bare = s.current(bare)
	id, err := s.parseID(bare)
	if err != nil {
		return backlog.ID{}, "", err
	}
	state, path := s.resolve(bare)
	if state == idReadable || state == idUnparsed {
		return id, path, nil
	}
	if err := s.carriedMiss(id); err != nil {
		return backlog.ID{}, "", err
	}
	return backlog.ID{}, "", s.unresolved(id, state, path)
}

// current is the id bare names now. An id `drover migrate` moved answers for
// the item under its new id, and says so once, because a person typing the old
// one is about to read output that names the new.
func (s *session) current(bare string) string {
	if s.ledger == nil {
		return bare
	}
	if n, ok := s.prRef(bare); ok {
		id, found := s.ledger.ItemForPR(n)
		if !found {
			return bare
		}
		if s.announced == nil {
			s.announced = map[string]bool{}
		}
		if !s.announced[bare] {
			s.announced[bare] = true
			fmt.Fprintf(errOut, "note: %s is %s\n", bare, id)
		}
		bare = id
	}
	now, moved := s.ledger.Current(bare)
	if !moved {
		return bare
	}
	if s.announced == nil {
		s.announced = map[string]bool{}
	}
	if !s.announced[bare] {
		s.announced[bare] = true
		fmt.Fprintf(errOut, "note: %s is now %s\n", bare, now)
	}
	return now
}

// parseID reads an id and holds it to the range the project declares.
func (s *session) parseID(bare string) (backlog.ID, error) {
	if n, ok := s.prRef(bare); ok {
		return backlog.ID{}, fmt.Errorf(
			"no item recorded pull request #%d, so %s names nothing here; drover status lists the pull request each item opened", n, bare)
	}
	id, err := backlog.ParseID(bare, s.cfg.Prefixes())
	if err != nil {
		return backlog.ID{}, err
	}
	if limit := s.cfg.IDs.PlannedMax; limit > 0 && id.Planned() && id.Num > limit {
		return backlog.ID{}, fmt.Errorf(
			"planned id %s is outside the backlog (1-%d); intake ids carry a namespace prefix (%v)",
			bare, limit, s.cfg.Prefixes())
	}
	return id, nil
}

// unresolved is the refusal for an id with no readable body, one sentence per
// state. They answer different questions: a body drover read and could not
// parse is on disk, and reporting it as missing sends a reader to write a file
// that is already there.
func (s *session) unresolved(id backlog.ID, state idState, path string) error {
	switch state {
	case idUnparsed:
		return fmt.Errorf("%s: %s will not parse.\nRepair the frontmatter there; the body is not missing",
			id.Bare(), rel(s.cfg.Root, path))
	case idShelved:
		return fmt.Errorf("%s is shelved: %s.\nRun `drover unshelve %s` to bring it back into %s",
			id.Bare(), rel(s.cfg.Root, path), id.Bare(), s.cfg.Paths.Backlog)
	}
	return fmt.Errorf("no such item: %s (no body at %s/%s-*.md)",
		id.Bare(), s.cfg.Paths.Backlog, id.Stem())
}

// bodyPath finds the file in the bodies directory holding an id, parsed or not.
// backlog.Broken keeps only the path, and the stem at the head of that filename
// is where the id was authored.
func (s *session) bodyPath(id backlog.ID) (string, bool) {
	for _, it := range s.backlog.Items {
		if it.ID == id {
			return it.Path, true
		}
	}
	for _, b := range s.backlog.Broken {
		if got, ok := b.ID(s.cfg.Prefixes()); ok && got == id {
			return b.Path, true
		}
	}
	return "", false
}
