package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"text/template"

	"github.com/BurntSushi/toml"
)

// GlobalFileName is the per-user config layered under every project's
// .drover.toml. It is not named .drover.toml, so that the upward walk in Find
// can never mistake a home directory for a project root.
const GlobalFileName = "config.toml"

// GlobalPath is where the per-user config lives: $XDG_CONFIG_HOME/drover, else
// ~/.config/drover. It returns empty on a machine with no resolvable home,
// which drover treats as "no global config" rather than as an error — the file
// is optional, and a project that names everything it needs must still load.
func GlobalPath() string {
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" {
		return filepath.Join(base, "drover", GlobalFileName)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "drover", GlobalFileName)
}

// Sources are the files that produced this Config, in the order they were
// layered: the global file first where one is in effect, then the project's.
// `drover check` reports them, because a setting whose origin a reader cannot
// find is worse than a setting nobody made.
func (c *Config) Sources() []string { return slices.Clone(c.sources) }

// Raw returns the project file's bytes as Load decoded them. A caller that
// hashes or compares the file takes these rather than reading it again, since
// a second read can see an edit the parsed config never did.
func (c *Config) Raw() []byte { return slices.Clone(c.raw) }

// GlobalKeys reports the file the per-user config was read from and every key
// it defines, dotted: "paths.backlog", "verify.default". Both are empty when
// there is no global config.
//
// `drover init` uses it to leave those keys out of the file it generates. A
// project that repeats a global value is not inheriting it, it is shadowing it,
// and the next edit to the global file then silently misses that project.
//
// An unparseable file is an error rather than a shrug: a config that will not
// load is one the operator believes is in effect.
func GlobalKeys() (string, []string, error) {
	path := GlobalPath()
	if path == "" {
		return "", nil, nil
	}
	if _, err := os.Stat(path); err != nil {
		return "", nil, nil
	}
	var probe Config
	md, err := toml.DecodeFile(path, &probe)
	if err != nil {
		return path, nil, fmt.Errorf("read %s: %w", path, err)
	}
	defined := md.Keys()
	keys := make([]string, len(defined))
	for i, k := range defined {
		keys[i] = k.String()
	}
	return path, keys, nil
}

// layerGlobal decodes the per-user config into c before the project's own file
// is decoded over the top of it.
func (c *Config) layerGlobal(path string) error {
	md, err := toml.DecodeFile(path, c)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	// Before the unknown keys, matching the order Load uses for the project file
	// and for the same reason: the keys a stale config carries are unknown as a
	// consequence of the version being old, so reporting them first names the
	// symptom and leaves the reader to work out that a rename happened. The
	// refusal versionMatches writes names the keys that changed between versions,
	// which is the whole value of reaching it.
	//
	// c holds this file's values and nothing else, because the project's own file
	// is decoded over the top of it afterwards. So c.SchemaVersion here is the
	// per-user file's own declaration, which is what has to decide: a project at
	// the current version would otherwise mask a per-user file left behind at an
	// older one, and the reader would be told a key does not exist.
	//
	// An absent schema_version is not version 1. Refusing a per-user file that
	// predates the key would stop every command on machines whose file has been
	// fine all along, and it says nothing about which format that file was
	// written against.
	if md.IsDefined("schema_version") {
		if err := c.versionMatches(path); err != nil {
			return err
		}
	}
	if err := unknownKeys(path, md); err != nil {
		return err
	}
	// project names the log directory and the status banner. One value here
	// would give every project on the machine the same name, and the collision
	// is silent: two projects' run logs land in one directory.
	if md.IsDefined("project") {
		return fmt.Errorf("%s: project is per-project — set it in each %s, not here", path, FileName)
	}
	if md.IsDefined("git", "merge_method") {
		return fmt.Errorf("%s: git.merge_method is how one repository merges, so it is per-project: "+
			"set it in that project's %s, not here", path, FileName)
	}
	if md.IsDefined("drive", "catch_up_verify") {
		return fmt.Errorf("%s: drive.catch_up_verify depends on what one repository's CI runs, so it is per-project: "+
			"set it in that project's %s, not here", path, FileName)
	}
	for _, key := range []string{"signoff", "trailers"} {
		if md.IsDefined("git", key) {
			return fmt.Errorf("%s: git.%s says how one repository certifies what merges, so it is per-project: "+
				"set it in that project's %s, not here", path, key, FileName)
		}
	}
	if md.IsDefined("backlog", "mirror") {
		return fmt.Errorf("%s: backlog.mirror publishes one project's item text, so it is per-project: "+
			"set it in that project's %s, not here", path, FileName)
	}
	if md.IsDefined("github", "board") {
		return fmt.Errorf("%s: github.board names one repository's board, so it is per-project: "+
			"set it in that project's %s, not here", path, FileName)
	}
	if md.IsDefined("github", "mode") {
		return fmt.Errorf("%s: github.mode decides whether one project's items open public issues, so it is per-project: "+
			"set it in that project's %s, not here", path, FileName)
	}
	// Checked against this file alone, because validate runs once over the
	// layered value and names the project's file for whatever it finds there.
	// The rest of [usage] stays with validate: its pairs may be completed by the
	// project, and a mode is whole on its own.
	if err := c.validOverageMode(path); err != nil {
		return err
	}
	c.absorbDeclared(md, path, false)
	c.inheritedUsage = c.Usage
	return c.checkGlobalPaths(md, path)
}

// locationKeys are the [paths] values that name a directory or a file.
// root_marker and log_prefix are deliberately absent: the marker is a filename
// resolved against whatever root reads it, which is the whole point of it, and
// the prefix is not a path at all.
var locationKeys = []string{"backlog", "ledger", "reports", "register", "specs", "skills", "shelf", "logs"}

// checkGlobalPaths holds the global file's locations to absolute or ~-rooted
// values.
//
// A relative path here has no root of its own to resolve against, so it would
// resolve against whichever project happened to read it — giving every project
// a backlog at the same spot inside itself, which is not what one setting
// serving every project can mean. The prefix must be literal, so a value
// opening with {{ .Project }} is rejected too: it is the same mistake wearing a
// template.
func (c *Config) checkGlobalPaths(md toml.MetaData, path string) error {
	v := reflect.ValueOf(c.Paths)
	t := v.Type()
	for i := range t.NumField() {
		key := t.Field(i).Tag.Get("toml")
		if !slices.Contains(locationKeys, key) || !md.IsDefined("paths", key) {
			continue
		}
		raw := v.Field(i).String()
		if raw == "" || filepath.IsAbs(raw) || strings.HasPrefix(raw, "~/") {
			continue
		}
		return fmt.Errorf(
			"%s: paths.%s = %q is relative — a global path must start with / or ~/, "+
				"and may name the project it resolves for with {{ .Project }}",
			path, key, raw)
	}
	return nil
}

// expandPaths renders the template in every [paths] value.
//
// It exists for the global config, where one setting serves every project and
// so needs a way to name the project it is resolving for at the moment it
// resolves: ~/drover/{{ .Project }}/items. Project files get the same
// treatment because one rule is easier to hold than two, and a directory whose
// name contains a literal {{ was never going to survive a shell anyway.
func (c *Config) expandPaths() error {
	v := reflect.ValueOf(&c.Paths).Elem()
	t := v.Type()
	data := struct{ Project string }{Project: c.Project}
	for i := range t.NumField() {
		f := v.Field(i)
		raw := f.String()
		if !strings.Contains(raw, "{{") {
			continue
		}
		key := "paths." + t.Field(i).Tag.Get("toml")
		tmpl, err := template.New(key).Parse(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		var b strings.Builder
		if err := tmpl.Execute(&b, data); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		f.SetString(b.String())
	}
	return nil
}

// unknownKeys reports every key in a decoded file that no field reads. A typo
// would otherwise take effect as silence, and it does so in the global file
// exactly as readily as in a project's.
func unknownKeys(path string, md toml.MetaData) error {
	var keys []string
	for _, k := range undecoded(md) {
		keys = append(keys, k.String())
	}
	if len(keys) == 0 {
		return nil
	}
	slices.Sort(keys)
	return fmt.Errorf("%s: unknown key(s): %v", path, keys)
}

// undecoded is md.Undecoded less the keys inside a [notify] destination and
// inside a removed [supervise.ntfy]. The decoder hands a table under an untyped
// map over whole and lists every key in it as undecoded, so without this a
// correct destination reads as unknown keys, and an old ntfy table as a typo
// rather than the removal validateSupervise names with its migration.
// validateNotify names the destination keys that are unknown.
func undecoded(md toml.MetaData) []toml.Key {
	var out []toml.Key
	for _, k := range md.Undecoded() {
		s := k.String()
		if !strings.HasPrefix(s, "notify.destinations.") && !strings.HasPrefix(s, "supervise."+SuperviseNtfyKey+".") {
			out = append(out, k)
		}
	}
	return out
}
