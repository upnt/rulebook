// Package decl reads what the project and the user declare, and the table of language servers.
//
// The project declares, in rulebook.toml, the servers that decide what is correct for it: their
// names, versions and settings. The user declares, in their own configuration, the servers they use
// for comfort (completion, navigation, hints) in every project. How a server is started and installed
// is not declared by either: it is a fact about the server, kept in the table (servers.toml).
package decl

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/upnt/rulebook/internal/glob"
)

// ProjectFile is the name of the project's declaration. Its directory is the project root.
const ProjectFile = "rulebook.toml"

// Install says how to install a server.
type Install struct {
	Pypi string `toml:"pypi"`
	Npm  string `toml:"npm"`
	Go   string `toml:"go"`
}

// Spec is a server's entry in the table.
type Spec struct {
	Command []string `toml:"command"`
	Files   []string `toml:"files"`
	Install Install  `toml:"install"`
	Section string   `toml:"section"`
	InitKey string   `toml:"init_key"`
}

//go:embed servers.toml
var tableSource string

// Table returns the table of servers: the built-in one, with the entries of the file named by
// $RULEBOOK_TABLE added or replacing built-in ones (for servers not in the table yet).
func Table() (map[string]Spec, error) {
	var t map[string]Spec
	if _, err := toml.Decode(tableSource, &t); err != nil {
		return nil, fmt.Errorf("servers.toml: %w", err)
	}
	if path := os.Getenv("RULEBOOK_TABLE"); path != "" {
		var extra map[string]Spec
		if err := decodeStrict(path, &extra); err != nil {
			return nil, err
		}
		for name, spec := range extra {
			t[name] = spec
		}
	}
	for name, spec := range t {
		if len(spec.Command) == 0 || len(spec.Files) == 0 {
			return nil, fmt.Errorf("table: server %q needs command and files", name)
		}
	}
	return t, nil
}

// Server is a server named in a declaration, resolved against the table.
type Server struct {
	Name     string         `toml:"name"`
	Version  string         `toml:"version"`
	Settings map[string]any `toml:"settings"`
	Spec     Spec           `toml:"-"`
}

// Severity names for fail_on, from the most to the least severe (LSP's numbering).
var severities = map[string]int{"error": 1, "warning": 2, "information": 3, "hint": 4}

// Project is a project's declaration.
type Project struct {
	Root    string
	Servers []Server // in declaration order, which is the order formatting and fixes are applied in
	// FailOn is the least severe diagnostic that makes `rulebook check` fail (LSP severity number).
	FailOn int
}

// User is the user's declaration.
type User struct {
	Path    string
	Servers []Server
}

type projectFile struct {
	Version int      `toml:"version"`
	FailOn  string   `toml:"fail_on"`
	Server  []Server `toml:"server"`
}

type userFile struct {
	Server []Server `toml:"server"`
}

// FindRoot returns the nearest directory at or above start that contains rulebook.toml.
func FindRoot(start string) (string, bool) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", false
	}
	if fi, err := os.Stat(dir); err == nil && !fi.IsDir() {
		dir = filepath.Dir(dir)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ProjectFile)); err == nil {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// LoadProject reads root/rulebook.toml.
func LoadProject(root string, table map[string]Spec) (*Project, error) {
	path := filepath.Join(root, ProjectFile)
	var f projectFile
	if err := decodeStrict(path, &f); err != nil {
		return nil, err
	}
	if f.Version != 0 && f.Version != 1 {
		return nil, fmt.Errorf("%s: unsupported version %d", path, f.Version)
	}
	p := &Project{Root: root, FailOn: severities["error"]}
	if f.FailOn != "" {
		n, ok := severities[f.FailOn]
		if !ok {
			return nil, fmt.Errorf("%s: fail_on must be error, warning, information or hint", path)
		}
		p.FailOn = n
	}
	servers, err := resolve(path, f.Server, table)
	if err != nil {
		return nil, err
	}
	p.Servers = servers
	return p, nil
}

// UserPath is where the user's declaration is read from: $RULEBOOK_USER_CONFIG, or rulebook/config.toml
// in the user's configuration directory.
func UserPath() string {
	if p := os.Getenv("RULEBOOK_USER_CONFIG"); p != "" {
		return p
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "rulebook", "config.toml")
}

// LoadUser reads the user's declaration. A missing file is an empty declaration.
func LoadUser(path string, table map[string]Spec) (*User, error) {
	u := &User{Path: path}
	if path == "" {
		return u, nil
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return u, nil
	}
	var f userFile
	if err := decodeStrict(path, &f); err != nil {
		return nil, err
	}
	servers, err := resolve(path, f.Server, table)
	if err != nil {
		return nil, err
	}
	u.Servers = servers
	return u, nil
}

func decodeStrict(path string, v any) error {
	md, err := toml.DecodeFile(path, v)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			// settings are the server's own and are passed on as they are
			if !strings.Contains(k.String(), ".settings") {
				keys = append(keys, k.String())
			}
		}
		if len(keys) > 0 {
			return fmt.Errorf("%s: unknown keys: %s", path, strings.Join(keys, ", "))
		}
	}
	return nil
}

func resolve(path string, servers []Server, table map[string]Spec) ([]Server, error) {
	seen := map[string]bool{}
	for i := range servers {
		s := &servers[i]
		if s.Name == "" {
			return nil, fmt.Errorf("%s: server #%d: name is required", path, i+1)
		}
		if seen[s.Name] {
			return nil, fmt.Errorf("%s: server %q is declared twice", path, s.Name)
		}
		seen[s.Name] = true
		spec, ok := table[s.Name]
		if !ok {
			return nil, fmt.Errorf("%s: unknown server %q (not in rulebook's table of servers)", path, s.Name)
		}
		if s.Version == "" {
			return nil, fmt.Errorf("%s: server %q: version is required", path, s.Name)
		}
		for _, p := range spec.Files {
			if err := glob.Validate(p); err != nil {
				return nil, fmt.Errorf("table: server %q: %w", s.Name, err)
			}
		}
		s.Spec = spec
	}
	return servers, nil
}

// Handles reports whether the server works on a file (path relative to its root).
func (s *Server) Handles(rel string) bool {
	return glob.MatchAny(s.Spec.Files, rel)
}

// InitializationOptions is what the server receives in initialize.
func (s *Server) InitializationOptions() any {
	if s.Settings == nil {
		return nil
	}
	if s.Spec.InitKey != "" {
		return map[string]any{s.Spec.InitKey: s.Settings}
	}
	return s.Settings
}

// Configuration answers a workspace/configuration item: the value of a section (dotted path), or
// nil when the declaration does not set it, so that the server uses its own default.
func (s *Server) Configuration(section string) any {
	root := map[string]any{}
	if s.Settings != nil {
		if s.Spec.Section != "" {
			root[s.Spec.Section] = s.Settings
		} else {
			root = s.Settings
		}
	}
	if section == "" {
		return root
	}
	var cur any = root
	for _, key := range strings.Split(section, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		if cur, ok = m[key]; !ok {
			return nil
		}
	}
	return cur
}
