package cmd

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ravinald/drover/internal/backlog"
	"github.com/ravinald/drover/internal/gitcmd"
	"github.com/ravinald/drover/internal/ledger"
	"github.com/ravinald/drover/internal/prompts"
	"github.com/ravinald/drover/internal/runlog"
	"github.com/ravinald/drover/internal/runner"
)

// Why the session or the push under a park failed. park is what drive stopped
// on and reason the sentence; detail is the cause a supervisor would otherwise
// learn by reading session logs: a reviewer denied Bash, a gate left running in the
// background, an agy stream cut, a SIGKILL beside another item's gate, an
// OAuth token that expired, a pre-push hook or ssh refusing the push.
//
// A token rather than prose for the reason park is one: a wrapper keys on it.
// unknown is a session-caused park whose cause none of the others names, and it
// carries the last lines of the log so the operator reads them in the park
// rather than opening the file. unrecorded is a park no session caused whose
// code path named no detail of its own: it carries the cause and drive's
// reason, because a session log there would describe work that went fine.
const (
	detailRunnerExit  = "runner_exit"
	detailToolDenied  = "tool_denied"
	detailLeftRunning = "background_left_running"
	detailStreamCut   = "stream_cut"
	detailAuth        = "auth"
	detailOOM         = "oom"
	detailPushHook    = "push_hook"
	detailPushNetwork = "push_network"
	detailChecksDue   = "checks_pending"
	detailProtected   = "protected_file"
	detailUnknown     = "unknown"
	detailUnrecorded  = "unrecorded"
)

// mergeDetail names a merge GitHub refused under branch protection, which is
// what it says while a required check has not finished: the pull request is
// sound and its checks are still due. Any other refusal is left for
// recordPark, carrying the forge's own words.
func mergeDetail(err error) parkDetail {
	line := firstMatch(err.Error(), []string{"base branch policy prohibits the merge"})
	if line == "" {
		return parkDetail{}
	}
	return parkDetail{Detail: detailChecksDue, Evidence: trim(line, 300)}
}

// unrecordedLimit is the most of a reason an unrecorded detail carries: enough
// for the sentence and the verify output tail some reasons end on.
const unrecordedLimit = 2000

// sessionPark reports a park cause a session's own ending produces: the
// implement run's, a review pass's, and a runner fault. sessionDetail reads
// these; every other cause is drive's, after its sessions were done.
func sessionPark(park string) bool {
	switch park {
	case "runner_fault", parkImplementDied, parkImplementUnreadable, parkNoCommits, parkUncommitted,
		passDied, passFaulted, passUnreadable, passSilent, passRepeating, passNeedsDecision,
		passStanding, passChangesUnrecorded, passEdited:
		return true
	}
	return false
}

// tailLines is how many of a log's last lines an unknown detail carries.
const tailLines = 5

// parkDetail is the detail token, the line that is its evidence, and the log
// that line came from.
type parkDetail struct {
	Detail   string
	Evidence string
	Log      string
}

// lostReview reports a review pass that never reached a result about the work:
// its session died, or recorded nothing because it was cut or killed.
// rerun_lost_review answers these with one more pass on the same head. A pass
// that recorded nothing because the runner denied it tools is not here, since
// the same prompt meets the same denial; nor is one that recorded a changes row or
// an audit and then exited non-zero, because that pass reached its result.
func lostReview(v, detail string) bool {
	return v == passDied ||
		v == passSilent && (detail == detailStreamCut || detail == detailOOM || detail == detailRunnerExit)
}

// sessionDetail reads why one launch failed from what it left: the terminal
// event, the exit status, the processes it left behind, and the log.
//
// The order is the evidence's strength. A runner that said it holds no
// credentials is believed before its exit status, which is that refusal's
// consequence; a SIGKILL outranks a stream that also ended mid-event, because
// the kill is what cut it; and a denial is last of the named causes, because
// a session that exited non-zero after one failed on the exit, not the denial.
func sessionDetail(oc runner.Outcome, err error) parkDetail {
	pd := parkDetail{Log: oc.LogPath}
	res := oc.Result
	tail := logTail(oc.LogPath, 20)
	switch {
	case res.Fault == runlog.FaultAuth:
		pd.Detail, pd.Evidence = detailAuth, trim(firstLine(strings.TrimSpace(res.Text)), 300)
	case oc.Exit == 137 || oc.Signal == int(syscall.SIGKILL):
		pd.Detail, pd.Evidence = detailOOM, exitLine(oc)+", which is the kernel or a supervisor killing it, most often for memory"
	case cutLine(res.Text, tail) != "":
		pd.Detail, pd.Evidence = detailStreamCut, cutLine(res.Text, tail)
	case len(oc.LeftRunning) > 0:
		pd.Detail = detailLeftRunning
		pd.Evidence = "still running when the session exited, and killed: " + strings.Join(oc.LeftRunning, "; ")
	case oc.Exit != 0:
		pd.Detail, pd.Evidence = detailRunnerExit, exitLine(oc)
		if oc.Exit == -1 && oc.Signal == 0 && err != nil {
			pd.Evidence = "no session started: " + err.Error()
		}
	case len(res.Denied) > 0:
		pd.Detail, pd.Evidence = detailToolDenied, res.Denials()
	default:
		pd.Detail, pd.Evidence = detailUnknown, lastLines(strings.Join(tail, "\n"), tailLines)
	}
	return pd
}

// exitLine is how the runner process ended, in the terms a person checks
// against a kill log.
func exitLine(oc runner.Outcome) string {
	if oc.Signal != 0 {
		return fmt.Sprintf("the runner was killed by signal %d (%s)", oc.Signal, syscall.Signal(oc.Signal))
	}
	return fmt.Sprintf("the runner exited %d", oc.Exit)
}

// cutSigns are what a runner writes when its stream to the model ended under
// it: agy's "The stream was interrupted", and the same event in other words.
var cutSigns = []string{"stream was interrupted", "stream interrupted", "stream ended unexpectedly", "stream closed"}

// cutLine is the line naming a cut stream, from the terminal event or the
// log's last lines, and empty when neither names one.
func cutLine(text string, tail []string) string {
	for _, line := range append([]string{text}, tail...) {
		l := strings.ToLower(line)
		for _, sign := range cutSigns {
			if strings.Contains(l, sign) {
				return trim(firstLine(strings.TrimSpace(line)), 300)
			}
		}
	}
	return ""
}

// logTail is a log's last n lines, each cut to a width a park can carry. A
// log that will not open has no tail, which is itself what an unknown with an
// empty evidence says.
func logTail(path string, n int) []string {
	if path == "" {
		return nil
	}
	f, err := os.Open(path) // #nosec G304 -- a log drover itself wrote
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			lines = append(lines, trim(line, 200))
			if len(lines) > n {
				lines = lines[1:]
			}
		}
	}
	return lines
}

// networkSigns are a push that never reached the remote's answer: ssh or
// HTTPS failing underneath git, such as "Connection to github.com closed by
// remote host", which `git push` reports in those words.
var networkSigns = []string{
	"could not read from remote repository",
	"could not resolve host",
	"could not resolve hostname",
	"closed by remote host",
	"connection refused",
	"connection reset",
	"connection timed out",
	"operation timed out",
	"remote end hung up unexpectedly",
	"unable to access",
	"early eof",
	"kex_exchange_identification",
	"broken pipe",
}

// pushDetail reads why `git push` refused, from its output and the hooks the
// tree declares.
//
// git names no hook when one refuses: a pre-push hook that exits 1 leaves its
// own output and then "error: failed to push some refs", the same line a
// rejected ref leaves. So the hook is found by asking git which one would
// have run, and a refusal is read as the hook's only where one exists and the
// remote said nothing of its own. A remote rejection (a protected branch, a
// server-side hook) is the forge's answer and stays unknown, with its lines.
//
// drover never adds --no-verify to answer either: a hook is the project's
// check on what leaves the machine, and the operator owns the decision to
// skip it.
func pushDetail(root string, err error) parkDetail {
	msg := strings.TrimSpace(err.Error())
	low := strings.ToLower(msg)
	if line := firstMatch(msg, networkSigns); line != "" {
		return parkDetail{Detail: detailPushNetwork, Evidence: trim(line, 300)}
	}
	if !strings.Contains(msg, "[rejected]") && !strings.Contains(msg, "[remote rejected]") &&
		!strings.HasPrefix(low, "no branch ") {
		if hook := prePushHook(root); hook != "" {
			return parkDetail{Detail: detailPushHook, Evidence: hook + ": " + trim(firstLine(msg), 300)}
		}
	}
	return parkDetail{Detail: detailUnknown, Evidence: lastLines(msg, tailLines)}
}

// firstMatch is the first line of text carrying any of signs, which is the
// one nearest the cause: git prints the transport's own line, then its
// generic "Could not read from remote repository".
func firstMatch(text string, signs []string) string {
	for _, line := range strings.Split(text, "\n") {
		l := strings.ToLower(line)
		for _, sign := range signs {
			if strings.Contains(l, sign) {
				return strings.TrimSpace(line)
			}
		}
	}
	return ""
}

// prePushHook names the pre-push hook git would run in root, empty when none
// would. Config hooks (git 2.54's hook.<name>.event) are named by their
// name; a hook file by its path, which core.hooksPath moves.
func prePushHook(root string) string {
	if out, err := gitcmd.Command(root, "config", "--get-regexp", `^hook\..*\.event$`).Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			key, val, ok := strings.Cut(strings.TrimSpace(line), " ")
			if ok && strings.TrimSpace(val) == "pre-push" {
				return "pre-push hook " + strings.TrimSuffix(strings.TrimPrefix(key, "hook."), ".event")
			}
		}
	}
	out, err := gitcmd.Command(root, "rev-parse", "--git-path", "hooks/pre-push").Output()
	if err != nil {
		return ""
	}
	path := strings.TrimSpace(string(out))
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	if info, err := os.Stat(path); err == nil && info.Mode()&0o111 != 0 {
		return "pre-push hook " + path
	}
	return ""
}

// recordPark fills the detail of a park nothing named one for, and appends the
// twelfth-shape row status and show read it back from. Only a park a session
// caused reads the last launch the item made; one before any launch says no
// session ran. Any other park names its cause and reason instead, since the
// last session there finished cleanly and its log explains nothing.
func (s *session) recordPark(d *DriveItem, last *runner.Outcome, lastErr error) {
	if d.Detail == "" {
		switch {
		case !sessionPark(d.Park):
			d.setDetail(parkDetail{Detail: detailUnrecorded, Evidence: trim(d.Park+": "+d.Reason, unrecordedLimit)})
		case last != nil:
			d.setDetail(sessionDetail(*last, lastErr))
		default:
			d.setDetail(parkDetail{Detail: detailUnknown, Evidence: "no session ran for this item in this drive"})
		}
	}
	row := ledger.Row{ID: d.ID, Park: d.Park, Detail: d.Detail, Evidence: d.Evidence, Log: d.Log, Date: ledger.Today()}
	if err := s.record(row); err != nil {
		fmt.Fprintf(errOut, "  · %s: the ledger refused the park row (%v); status will read the item as implemented\n", d.ID, err)
	}
}

// loopDetail is the detail of a repeating park: what repeated, and as evidence the
// first paragraph of the last request for changes. The session finished
// cleanly, so its log tail would explain nothing.
func (s *session) loopDetail(it backlog.Item, p pass) parkDetail {
	c := p.after
	n := c.ChangesRequested
	var pd parkDetail
	switch {
	case c.RepeatedChanges:
		pd.Detail = fmt.Sprintf("identical evidence in rounds %d and %d", n-1, n)
	default:
		pd.Detail = fmt.Sprintf("%s still open after rounds %d and %d", requirementList(c.StillOpenReqs), n-1, n)
	}
	pd.Evidence, pd.Log = s.lastRequest(it)
	return pd
}

// decisionDetail is the detail of a needs_decision park: the requirements the
// review handed to the operator, and as evidence the first sentence of its
// reason for each, read off the body request-changes wrote. For a request the
// cap refused it is the file holding the refused findings instead, since the
// body never received them.
func decisionDetail(p pass) parkDetail {
	if p.refused {
		named := "no requirement"
		if len(p.after.RefusedReqs) > 0 {
			named = requirementList(p.after.RefusedReqs)
		}
		kept := ", and no file kept its findings"
		if f := p.after.RefusedFindings; f != "" {
			kept = ", its findings kept in " + f
		}
		why := fmt.Sprintf("max_review_rounds %d reached", p.cap)
		if p.after.RefusedWhy == ledger.RefusedRepeat {
			why = "sent back by two reviews running"
		}
		return parkDetail{
			Detail: fmt.Sprintf("%s; the refused request named %s%s", why, named, kept),
			Log:    p.after.RefusedFindings,
		}
	}
	reqs := p.after.Operator
	verb := " needs"
	if len(reqs) > 1 {
		verb = " need"
	}
	return parkDetail{
		Detail:   requirementList(reqs) + verb + " an operator decision",
		Evidence: strings.Join(operatorReasons(prompts.Data{Body: p.text}.Changes(), reqs), "\n"),
	}
}

// lastRequest is the first paragraph of the item's latest request for changes,
// with the kept round it came from when there is one. A kept round counts only
// when its evidence digests to the latest changes row's: request-changes records
// that row even when keeping the round failed, and the newest file on disk is
// then an older request, which a park line would present as the current one.
// Otherwise the body's own section is read off the file, since request-changes
// writes it before the row and the loaded item predates the review that wrote
// it; that carries no log, because no kept round holds it.
func (s *session) lastRequest(it backlog.Item) (evidence, log string) {
	want := ""
	for _, r := range s.ledger.Rows {
		if r.ID == it.ID.Bare() && r.Changes != "" {
			want = r.Changes
		}
	}
	if want == "" {
		return "", ""
	}
	if rounds, err := s.rounds(it); err == nil && len(rounds) > 0 {
		last := rounds[len(rounds)-1].Path
		if raw, err := os.ReadFile(s.cfg.Abs(last)); err == nil { // #nosec G304 — drover's own reports directory
			if text := dropRoundHeader(string(raw)); digest(text) == want {
				return firstParagraph(text), last
			}
		}
	}
	raw, err := os.ReadFile(it.Path)
	if err != nil {
		return "", ""
	}
	_, body, err := splitFrontmatter(string(raw))
	if err != nil {
		return "", ""
	}
	if d := (prompts.Data{Body: body}); !d.Cleared() {
		return firstParagraph(d.Changes()), ""
	}
	return "", ""
}

// dropRoundHeader is a kept round's evidence without the header line keepRound
// writes above it.
func dropRoundHeader(raw string) string {
	if strings.HasPrefix(raw, "# ") {
		if _, rest, ok := strings.Cut(raw, "\n"); ok {
			return rest
		}
		return ""
	}
	return raw
}

// firstParagraph is evidence up to its first blank line after prose, so a
// finding that opens on its heading carries the sentence under it.
func firstParagraph(text string) string {
	lines := strings.Split(text, "\n")
	var out []string
	prose := false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			if prose {
				break
			}
			continue
		}
		out = append(out, t)
		prose = prose || headingDepth(t) == 0
	}
	return strings.Join(out, "\n")
}

// announcePark says a park on stderr the moment it happens. driveSummary says
// it again once the queue drains, which under --follow is long after the next
// item's banner has pushed the review result before it out of sight, and a
// park nobody sees is a reviewed item nobody merges.
func (s *session) announcePark(d DriveItem) {
	at := "no head"
	if d.Branch != "" {
		if sha, err := revParse(s.cfg.Root, d.Branch); err == nil {
			at = shortSHA(sha)
		}
	}
	why, _, _ := strings.Cut(d.Reason, "\n")
	fmt.Fprintf(errOut, "  ! %s parked %s at %s: %s\n", d.ID, d.Park, at, why)
}

// blankDetail is a park row's detail for display; a row written by hand may
// carry none.
func blankDetail(d string) string {
	if d == "" {
		return detailUnknown
	}
	return d
}

// setDetail copies a detail onto the item's account.
func (d *DriveItem) setDetail(pd parkDetail) {
	d.Detail, d.Evidence, d.Log = pd.Detail, pd.Evidence, pd.Log
}
