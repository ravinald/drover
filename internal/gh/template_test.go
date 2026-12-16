package gh

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func writeTemplate(t *testing.T, root, name, text string) {
	t.Helper()
	dir := filepath.Join(root, TemplateDir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

const bugForm = `name: Bug report
labels: [bug, triage]
body:
  - type: markdown
    attributes:
      value: Thanks for filing.
  - type: input
    id: version
    attributes:
      label: Version
    validations:
      required: true
  - type: textarea
    id: what
    attributes:
      label: What happened
    validations:
      required: true
  - type: textarea
    id: logs
    attributes:
      label: Logs
`

// GitHub accepts labels as a list or as one comma-separated string, in forms
// and in Markdown front matter alike; reading only one spelling would open
// issues from the other without the labels the project relies on.
func TestTemplatesReadEveryLabelSpelling(t *testing.T) {
	root := t.TempDir()
	writeTemplate(t, root, "1-bug.yml", bugForm)
	writeTemplate(t, root, "2-feature.md", "---\nname: Feature\nlabels: enhancement, needs-design\n---\n\nDescribe it.\n")
	writeTemplate(t, root, "config.yml", "blank_issues_enabled: false\n")
	ts, err := Templates(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 2 {
		t.Fatalf("got %d templates, want 2 (config.yml is not one): %+v", len(ts), ts)
	}
	if !slices.Equal(ts[0].Labels, []string{"bug", "triage"}) || !ts[0].Form {
		t.Errorf("form: %+v", ts[0])
	}
	if !slices.Equal(ts[1].Labels, []string{"enhancement", "needs-design"}) || ts[1].Form {
		t.Errorf("markdown: %+v", ts[1])
	}
	if len(ts[0].Fields) != 3 {
		t.Errorf("fields %+v, want the three inputs and not the markdown block", ts[0].Fields)
	}
}

func TestTemplatesWithNoDirectoryAreNone(t *testing.T) {
	ts, err := Templates(t.TempDir())
	if err != nil || len(ts) != 0 {
		t.Fatalf("got %v, %v", ts, err)
	}
}

// A broken form is an error naming it: GitHub drops it from the chooser in
// silence, and doing the same here would open issues with none of its labels.
func TestTemplatesNameABrokenForm(t *testing.T) {
	root := t.TempDir()
	writeTemplate(t, root, "bug.yml", "labels: [bug\n")
	if _, err := Templates(root); err == nil {
		t.Fatal("a form that will not parse read cleanly")
	}
}

func TestSelectTemplateMatchesTheKindLabel(t *testing.T) {
	ts := []Template{{Path: "a.yml", Labels: []string{"enhancement"}}, {Path: "b.yml", Labels: []string{"Bug"}}}
	got, ok := SelectTemplate(ts, "bug")
	if !ok || got.Path != "b.yml" {
		t.Fatalf("got %+v, %v", got, ok)
	}
	if _, ok := SelectTemplate(ts, "feature"); ok {
		t.Fatal("a kind no template carries selected one")
	}
}

func TestMissingNamesUnansweredRequiredFields(t *testing.T) {
	root := t.TempDir()
	writeTemplate(t, root, "bug.yml", bugForm)
	ts, err := Templates(root)
	if err != nil {
		t.Fatal(err)
	}
	form := ts[0]
	for _, c := range []struct {
		name, body string
		want       []string
	}{
		{"none", "it broke", []string{"Version", "What happened"}},
		{"answered", "### Version\n\nv1\n\n### What happened\n\nit broke\n", nil},
		{"empty answer", "### Version\n\n### What happened\n\nit broke\n", []string{"Version"}},
		{"no response", "### Version\n\n_No response_\n\n### What happened\n\nx\n", []string{"Version"}},
		{"case", "### version\n\nv1\n\n### WHAT HAPPENED\n\nx\n", nil},
	} {
		if got := form.Missing(c.body); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	if got := (Template{}).Missing(""); got != nil {
		t.Errorf("a Markdown template required %q", got)
	}
}
