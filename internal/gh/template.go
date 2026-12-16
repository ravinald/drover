package gh

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// TemplateDir is where GitHub reads a repository's issue templates and forms.
const TemplateDir = ".github/ISSUE_TEMPLATE"

// Template is one issue template or issue form, read the way GitHub reads it.
// An issue drover opens follows the one whose labels carry the item's kind, so
// it lands with the labels and the sections a person filing through the web
// form would have produced.
type Template struct {
	// Path is the file, relative to the repository root.
	Path string
	Name string
	// Labels are applied to every issue the template opens.
	Labels []string
	// Form marks an issue form (YAML). Only a form declares fields GitHub
	// enforces; a Markdown template's headings are a suggestion.
	Form   bool
	Fields []Field
}

// Field is one input of an issue form. GitHub renders a submitted form as a
// "### <Label>" heading followed by the answer, which is what Missing reads.
type Field struct {
	ID       string
	Label    string
	Required bool
}

// formFile is the subset of GitHub's issue-form schema drover reads.
type formFile struct {
	Name   string    `yaml:"name"`
	Labels labelList `yaml:"labels"`
	Body   []struct {
		Type       string `yaml:"type"`
		ID         string `yaml:"id"`
		Attributes struct {
			Label string `yaml:"label"`
		} `yaml:"attributes"`
		Validations struct {
			Required bool `yaml:"required"`
		} `yaml:"validations"`
	} `yaml:"body"`
}

// labelList accepts both spellings GitHub accepts: a YAML list, or one string
// of comma-separated names.
type labelList []string

func (l *labelList) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		var s string
		if err := n.Decode(&s); err != nil {
			return err
		}
		for _, part := range strings.Split(s, ",") {
			if p := strings.TrimSpace(part); p != "" {
				*l = append(*l, p)
			}
		}
		return nil
	case yaml.SequenceNode:
		var list []string
		if err := n.Decode(&list); err != nil {
			return err
		}
		for _, p := range list {
			if p = strings.TrimSpace(p); p != "" {
				*l = append(*l, p)
			}
		}
		return nil
	}
	return fmt.Errorf("labels: want a list or a comma-separated string")
}

// Templates reads every issue template and form under root's TemplateDir, in
// filename order. No directory is no templates, not an error. config.yml is
// the chooser's settings rather than a template, so it is skipped.
//
// A file that will not parse is an error naming it: GitHub drops a broken form
// from the chooser silently, and a drover that did the same would open issues
// with none of the labels the project relies on.
func Templates(root string) ([]Template, error) {
	dir := filepath.Join(root, TemplateDir)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Template
	for _, e := range entries {
		name := e.Name()
		ext := strings.ToLower(filepath.Ext(name))
		base := strings.TrimSuffix(strings.ToLower(name), ext)
		if e.IsDir() || base == "config" {
			continue
		}
		rel := filepath.ToSlash(filepath.Join(TemplateDir, name))
		data, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- a file in the repository's template directory
		if err != nil {
			return nil, err
		}
		var t Template
		switch ext {
		case ".yml", ".yaml":
			t, err = parseForm(data)
		case ".md":
			t, err = parseMarkdown(data)
		default:
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		t.Path = rel
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func parseForm(data []byte) (Template, error) {
	var f formFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		return Template{}, err
	}
	t := Template{Name: f.Name, Labels: f.Labels, Form: true}
	for _, b := range f.Body {
		if b.Type == "markdown" || strings.TrimSpace(b.Attributes.Label) == "" {
			continue
		}
		t.Fields = append(t.Fields, Field{ID: b.ID, Label: strings.TrimSpace(b.Attributes.Label), Required: b.Validations.Required})
	}
	return t, nil
}

// parseMarkdown reads a Markdown template's front matter. The body is prose for
// the person filing and carries nothing drover checks.
func parseMarkdown(data []byte) (Template, error) {
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	if !bytes.HasPrefix(data, []byte("---\n")) {
		return Template{}, nil
	}
	head, _, ok := bytes.Cut(data[4:], []byte("\n---"))
	if !ok {
		return Template{}, fmt.Errorf("front matter opens with --- and never closes")
	}
	var fm struct {
		Name   string    `yaml:"name"`
		Labels labelList `yaml:"labels"`
	}
	if err := yaml.Unmarshal(head, &fm); err != nil {
		return Template{}, err
	}
	return Template{Name: fm.Name, Labels: fm.Labels}, nil
}

// SelectTemplate is the template whose labels carry kind, compared without
// regard to case as GitHub compares label names. The first in filename order
// wins, which is the order the chooser lists them in.
func SelectTemplate(ts []Template, kind string) (Template, bool) {
	for _, t := range ts {
		if slices.ContainsFunc(t.Labels, func(l string) bool { return strings.EqualFold(l, kind) }) {
			return t, true
		}
	}
	return Template{}, false
}

// noResponse is what GitHub writes under a heading the submitter left empty.
const noResponse = "_No response_"

// Missing names each required field of a form that body does not answer: no
// "### <Label>" heading, or one with nothing under it before the next. A
// Markdown template requires nothing.
func (t Template) Missing(body string) []string {
	answers := sections(body)
	var out []string
	for _, f := range t.Fields {
		if !f.Required {
			continue
		}
		if a, ok := answers[strings.ToLower(f.Label)]; !ok || a == "" || a == noResponse {
			out = append(out, f.Label)
		}
	}
	return out
}

// sections maps each "### " heading in body, lowercased, to the trimmed text
// under it.
func sections(body string) map[string]string {
	out := map[string]string{}
	var cur string
	var text []string
	in := false
	flush := func() {
		if in {
			out[cur] = strings.TrimSpace(strings.Join(text, "\n"))
		}
	}
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		if h, ok := strings.CutPrefix(line, "### "); ok {
			flush()
			cur, text, in = strings.ToLower(strings.TrimSpace(h)), nil, true
			continue
		}
		text = append(text, line)
	}
	flush()
	return out
}
