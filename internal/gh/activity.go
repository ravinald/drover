package gh

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"time"
)

// IssueComment is one comment on an issue. Mine is GitHub's viewerDidAuthor: the
// account gh runs as wrote it, which covers finish's own comments and the
// operator's, neither of which is news to the operator.
type IssueComment struct {
	Author string
	At     time.Time
	Body   string
	URL    string
	Mine   bool
}

// Activity is one issue's state and comments, oldest comment first.
type Activity struct {
	Number   int
	State    string
	Comments []IssueComment
}

// Open reports whether the issue is open.
func (a Activity) Open() bool { return a.State == "OPEN" }

// Since is the comments someone other than the viewer posted after t.
func (a Activity) Since(t time.Time) []IssueComment {
	var out []IssueComment
	for _, c := range a.Comments {
		if !c.Mine && c.At.After(t) {
			out = append(out, c)
		}
	}
	return out
}

// Newest is the creation time of the issue's latest comment, anyone's, zero
// when it has none.
func (a Activity) Newest() time.Time {
	var t time.Time
	for _, c := range a.Comments {
		if c.At.After(t) {
			t = c.At
		}
	}
	return t
}

type rawActivity struct {
	Number   int    `json:"number"`
	State    string `json:"state"`
	Comments []struct {
		Author struct {
			Login string `json:"login"`
		} `json:"author"`
		Body            string `json:"body"`
		CreatedAt       string `json:"createdAt"`
		URL             string `json:"url"`
		ViewerDidAuthor bool   `json:"viewerDidAuthor"`
	} `json:"comments"`
}

func (r rawActivity) activity() Activity {
	a := Activity{Number: r.Number, State: r.State}
	for _, c := range r.Comments {
		at, _ := time.Parse(time.RFC3339, c.CreatedAt)
		a.Comments = append(a.Comments, IssueComment{Author: c.Author.Login, At: at, Body: c.Body, URL: c.URL, Mine: c.ViewerDidAuthor})
	}
	return a
}

const activityFields = "number,state,comments"

// OpenActivity reads every open issue's comments in one call, so check costs
// one round trip however many items name an issue. An issue reopened after
// its item merged is open, so it is in the read; a comment on a closed issue
// is not.
//
// Truncated reports the page limit was reached, so an issue past it went
// unread rather than quiet.
func OpenActivity(labels Labels) (out []Activity, truncated bool, err error) {
	if _, err := exec.LookPath("gh"); err != nil {
		return nil, false, fmt.Errorf("gh is not on PATH — install it from https://cli.github.com")
	}
	limit := labels.Limit
	if limit <= 0 {
		limit = 300
	}
	raw, err := run(labels.Dir, labels.scope([]string{"issue", "list", "--state", "open",
		"--limit", strconv.Itoa(limit), "--json", activityFields}))
	if err != nil {
		return nil, false, fmt.Errorf("cannot read the open issues' comments: %w", err)
	}
	var rs []rawActivity
	if err := json.Unmarshal(raw, &rs); err != nil {
		return nil, false, fmt.Errorf("gh returned something that is not an issue list: %w", err)
	}
	for _, r := range rs {
		out = append(out, r.activity())
	}
	return out, len(rs) >= limit, nil
}

// IssueActivity reads one issue's state and comments, open or closed.
func IssueActivity(labels Labels, number int) (Activity, error) {
	raw, err := run(labels.Dir, labels.scope([]string{"issue", "view", strconv.Itoa(number), "--json", activityFields}))
	if err != nil {
		return Activity{}, fmt.Errorf("read issue #%d (not found, or no access): %w", number, err)
	}
	var r rawActivity
	if err := json.Unmarshal(raw, &r); err != nil {
		return Activity{}, fmt.Errorf("gh returned something that is not an issue: %w", err)
	}
	return r.activity(), nil
}
