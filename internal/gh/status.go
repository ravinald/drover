package gh

import (
	"encoding/json"
	"fmt"
	"strings"
)

// IssueStatus is an issue's native status, GitHub's per-repository planning
// status (Draft, Todo, In progress, In review, Done...), with every status
// the repository offers. It is a field of the issue itself, not of a Projects
// board, and gh's issue commands do not read or write it, so this goes
// through GraphQL.
type IssueStatus struct {
	// IssueID is the issue's node id, which the mutation takes.
	IssueID string
	// Current is the status the issue holds now, empty when it holds none.
	Current string
	// Offered is the repository's statuses by lowercased name, each to its id.
	Offered map[string]string
	// Names is the repository's statuses as it writes them, in its order.
	Names []string
}

// The issue is a separate selection because GraphQL fails the whole query
// on an issue number the repository lacks, so the statuses alone cannot be
// read by asking about a placeholder issue.
const (
	statusesQuery = `query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    planningStatuses(first: 50) { nodes { id name } }
  }
}`
	statusQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    planningStatuses(first: 50) { nodes { id name } }
    issue(number: $number) { id status { name } }
  }
}`
)

// ReadIssueStatus reads one issue's status and the statuses its repository
// offers in one query. number zero reads the offered statuses alone.
func ReadIssueStatus(labels Labels, number int) (IssueStatus, error) {
	owner, name, err := ownerName(labels)
	if err != nil {
		return IssueStatus{}, err
	}
	args := []string{"api", "graphql", "-F", "owner=" + owner, "-F", "name=" + name}
	if number > 0 {
		args = append(args, "-f", "query="+statusQuery, "-F", fmt.Sprintf("number=%d", number))
	} else {
		args = append(args, "-f", "query="+statusesQuery)
	}
	out, err := run(labels.Dir, args)
	if err != nil {
		return IssueStatus{}, fmt.Errorf("read issue statuses of %s/%s: %w", owner, name, err)
	}
	var r struct {
		Data struct {
			Repository struct {
				PlanningStatuses struct {
					Nodes []struct {
						ID   string `json:"id"`
						Name string `json:"name"`
					} `json:"nodes"`
				} `json:"planningStatuses"`
				Issue *struct {
					ID     string `json:"id"`
					Status *struct {
						Name string `json:"name"`
					} `json:"status"`
				} `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return IssueStatus{}, fmt.Errorf("read issue statuses of %s/%s: %w", owner, name, err)
	}
	st := IssueStatus{Offered: map[string]string{}}
	for _, n := range r.Data.Repository.PlanningStatuses.Nodes {
		st.Offered[strings.ToLower(n.Name)] = n.ID
		st.Names = append(st.Names, n.Name)
	}
	if number > 0 && r.Data.Repository.Issue != nil {
		st.IssueID = r.Data.Repository.Issue.ID
		if s := r.Data.Repository.Issue.Status; s != nil {
			st.Current = s.Name
		}
	}
	return st, nil
}

// SetIssueStatus moves the issue st was read for to the named status.
func SetIssueStatus(labels Labels, st IssueStatus, status string) error {
	id, ok := st.Offered[strings.ToLower(status)]
	if !ok {
		return fmt.Errorf("the repository offers no issue status %q (it offers %s)", status, strings.Join(st.Names, ", "))
	}
	if st.IssueID == "" {
		return fmt.Errorf("no issue to set %q on", status)
	}
	if _, err := run(labels.Dir, []string{"api", "graphql",
		"-f", "query=mutation($issue: ID!, $status: ID!) { setIssueStatus(input: {issueId: $issue, statusId: $status}) { clientMutationId } }",
		"-F", "issue=" + st.IssueID, "-F", "status=" + id}); err != nil {
		return fmt.Errorf("set issue status %q: %w", status, err)
	}
	return nil
}

// ownerName is the repository as owner and name: labels.Repo when set, else
// what gh resolves from the project root's remote.
func ownerName(labels Labels) (string, string, error) {
	repo := labels.Repo
	if repo == "" {
		url, err := RepoURL(labels)
		if err != nil {
			return "", "", fmt.Errorf("resolve the repository: %w", err)
		}
		parts := strings.Split(url, "/")
		if len(parts) < 2 {
			return "", "", fmt.Errorf("resolve the repository from %q", url)
		}
		repo = parts[len(parts)-2] + "/" + parts[len(parts)-1]
	}
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return "", "", fmt.Errorf("[github] repo = %q is not owner/name", repo)
	}
	return owner, name, nil
}
