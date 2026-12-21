package gh

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Board is a GitHub Projects board drover writes one single-select field on:
// the board's node id, the field's, and the field's options by name.
//
// It goes through gh's project commands rather than GraphQL directly, which
// keeps one transport for everything drover asks the forge and lets the tests
// stub the board the way they stub every other call. Those commands need a
// token with project scope, which repo scope does not imply.
type Board struct {
	Owner  string
	Number int
	Title  string
	ID     string
	Field  string
	// FieldID is empty when the board has no single-select field by that name.
	FieldID string
	options map[string]string
	names   []string
}

// LoadBoard reads a board and its field. owner is a login or organization;
// empty resolves to the repository's owner.
func LoadBoard(labels Labels, owner string, number int, field string) (Board, error) {
	if owner == "" {
		url, err := RepoURL(labels)
		if err != nil {
			return Board{}, fmt.Errorf("resolve the board's owner from the repository: %w", err)
		}
		parts := strings.Split(url, "/")
		owner = parts[len(parts)-2]
	}
	b := Board{Owner: owner, Number: number, Field: field, options: map[string]string{}}
	n := strconv.Itoa(number)
	out, err := run(labels.Dir, []string{"project", "view", n, "--owner", owner, "--format", "json"})
	if err != nil {
		return Board{}, fmt.Errorf("read board %s/%d (a token without project scope cannot: gh auth refresh -s project): %w", owner, number, err)
	}
	var view struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(out, &view); err != nil {
		return Board{}, fmt.Errorf("read board %s/%d: %w", owner, number, err)
	}
	b.ID, b.Title = view.ID, view.Title
	out, err = run(labels.Dir, []string{"project", "field-list", n, "--owner", owner, "--format", "json", "--limit", "100"})
	if err != nil {
		return Board{}, fmt.Errorf("read the fields of board %s/%d: %w", owner, number, err)
	}
	var fields struct {
		Fields []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Options []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"options"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(out, &fields); err != nil {
		return Board{}, fmt.Errorf("read the fields of board %s/%d: %w", owner, number, err)
	}
	for _, f := range fields.Fields {
		if !strings.EqualFold(f.Name, field) || len(f.Options) == 0 {
			continue
		}
		b.FieldID = f.ID
		for _, o := range f.Options {
			b.options[strings.ToLower(o.Name)] = o.ID
			b.names = append(b.names, o.Name)
		}
		break
	}
	return b, nil
}

// Offers reports whether the field has an option by that name, case ignored.
func (b Board) Offers(option string) bool {
	_, ok := b.options[strings.ToLower(option)]
	return ok
}

// Options is the field's options as the board writes them.
func (b Board) Options() []string { return slices.Clone(b.names) }

// SetStatus puts the issue at url on the board, if it is not there already,
// and sets the field to option. item-add answers with the existing item when
// the issue is already on the board, so one call covers both cases.
func (b Board) SetStatus(labels Labels, url, option string) error {
	if b.FieldID == "" {
		return fmt.Errorf("board %q has no single-select field named %q", b.Title, b.Field)
	}
	opt, ok := b.options[strings.ToLower(option)]
	if !ok {
		return fmt.Errorf("board %q's %s field has no option %q (it offers %s)", b.Title, b.Field, option, strings.Join(b.names, ", "))
	}
	out, err := run(labels.Dir, []string{"project", "item-add", strconv.Itoa(b.Number), "--owner", b.Owner, "--url", url, "--format", "json"})
	if err != nil {
		return fmt.Errorf("add %s to board %q: %w", url, b.Title, err)
	}
	var item struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(out, &item); err != nil || item.ID == "" {
		return fmt.Errorf("add %s to board %q: no item id in %q", url, b.Title, strings.TrimSpace(string(out)))
	}
	if _, err := run(labels.Dir, []string{"project", "item-edit", "--id", item.ID, "--project-id", b.ID,
		"--field-id", b.FieldID, "--single-select-option-id", opt}); err != nil {
		return fmt.Errorf("set %s to %q on board %q: %w", b.Field, option, b.Title, err)
	}
	return nil
}
