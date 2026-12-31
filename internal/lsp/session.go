package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"

	"github.com/upnt/rulebook/internal/decl"
)

// Session runs the declared servers and does with them what both the editor and CI need: diagnose a
// document, format it, fix it. Editors and `rulebook check` use the same Session code, so they ask
// the same servers the same questions about the same text and get the same answers.
type Session struct {
	Project  *decl.Project // nil when there is no rulebook.toml
	Children []*Child      // project servers in declaration order, then user servers
	log      io.Writer

	// view serializes everything that changes what a server sees of a document (formatting and fixes
	// move a server through intermediate texts), so that one operation never sees another's text.
	view sync.Mutex

	mu      sync.Mutex
	pulled  map[*Child]map[string][]json.RawMessage // last answers to textDocument/diagnostic
	pushed  map[*Child]map[string][]json.RawMessage // last textDocument/publishDiagnostics
	capture map[*Child]*capture                     // fixes running a command: edits go to this text

	// OnPushed is called after a server pushed diagnostics for uri.
	OnPushed func(uri string)
	// OnRefresh is called when a server asks for its diagnostics to be pulled again.
	OnRefresh func()
	// ForwardApplyEdit handles a user server's workspace/applyEdit outside of fixes (the editor's).
	ForwardApplyEdit func(ctx context.Context, params json.RawMessage) (any, error)
	// OnMessage receives window/showMessage and window/logMessage from servers.
	OnMessage func(c *Child, method string, params json.RawMessage)
}

type capture struct {
	uri  string
	text *string
	err  error
}

// StartSession starts the project's servers in the project root and the user's servers in
// userRoot. A server that fails to start is reported and left out.
func StartSession(ctx context.Context, project *decl.Project, user *decl.User, userRoot string, log io.Writer) (*Session, []error) {
	s := &Session{
		Project: project,
		log:     log,
		pulled:  map[*Child]map[string][]json.RawMessage{},
		pushed:  map[*Child]map[string][]json.RawMessage{},
		capture: map[*Child]*capture{},
	}
	hooks := Hooks{Notify: s.notify, ApplyEdit: s.applyEdit}
	var errs []error
	if project != nil {
		for _, srv := range project.Servers {
			c, err := Start(ctx, srv, RoleProject, project.Root, hooks, log)
			if err != nil {
				errs = append(errs, fmt.Errorf("project server %s: %w", srv.Name, err))
				continue
			}
			s.Children = append(s.Children, c)
		}
	}
	if user != nil {
		for _, srv := range user.Servers {
			c, err := Start(ctx, srv, RoleUser, userRoot, hooks, log)
			if err != nil {
				errs = append(errs, fmt.Errorf("user server %s: %w", srv.Name, err))
				continue
			}
			s.Children = append(s.Children, c)
		}
	}
	return s, errs
}

// Shutdown stops every server.
func (s *Session) Shutdown(ctx context.Context) {
	var wg sync.WaitGroup
	for _, c := range s.Children {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Shutdown(ctx)
		}()
	}
	wg.Wait()
}

func (s *Session) declaredByProject(name string) bool {
	if s.Project == nil {
		return false
	}
	for _, srv := range s.Project.Servers {
		if srv.Name == name {
			return true
		}
	}
	return false
}

// judges are the servers whose diagnostics, formatting and fixes count for uri: the project's servers
// that work on it. Only when the project declares none for the file do the user's servers count, and
// never the user's own instance of a server the project declares (its settings are the user's).
func (s *Session) judges(uri string) []*Child {
	var project, user []*Child
	for _, c := range s.Children {
		if !c.Handles(uri) {
			continue
		}
		if c.Role == RoleProject {
			project = append(project, c)
		} else if !s.declaredByProject(c.Server.Name) {
			user = append(user, c)
		}
	}
	if len(project) > 0 {
		return project
	}
	return user
}

// diagnosticSources are the servers whose diagnostics are shown for uri: the project's servers, and
// the user's servers for tools the project does not declare.
func (s *Session) diagnosticSources(uri string) []*Child {
	var out []*Child
	for _, c := range s.Children {
		if c.Handles(uri) && (c.Role == RoleProject || !s.declaredByProject(c.Server.Name)) {
			out = append(out, c)
		}
	}
	return out
}

// LanguageID is the languageId rulebook gives servers for a file. It comes from the file name, the
// same way for every editor and for CI, so servers see the same document everywhere.
func LanguageID(path string) string {
	base := filepath.Base(path)
	switch base {
	case "go.mod":
		return "go.mod"
	case "go.work":
		return "go.work"
	case "Dockerfile":
		return "dockerfile"
	}
	ids := map[string]string{
		".py": "python", ".pyi": "python", ".go": "go", ".rs": "rust", ".c": "c", ".h": "c",
		".cc": "cpp", ".cpp": "cpp", ".hpp": "cpp", ".js": "javascript", ".mjs": "javascript",
		".cjs": "javascript", ".jsx": "javascriptreact", ".ts": "typescript", ".mts": "typescript",
		".cts": "typescript", ".tsx": "typescriptreact", ".json": "json", ".jsonc": "jsonc",
		".css": "css", ".graphql": "graphql", ".toml": "toml", ".yaml": "yaml", ".yml": "yaml",
		".sh": "shellscript", ".bash": "shellscript", ".lua": "lua", ".md": "markdown",
		".vue": "vue", ".svelte": "svelte", ".astro": "astro", ".nix": "nix",
	}
	if id, ok := ids[strings.ToLower(filepath.Ext(base))]; ok {
		return id
	}
	return "plaintext"
}

// Sync makes every server that works on uri see text.
func (s *Session) Sync(uri, text string) {
	lang := LanguageID(uri)
	for _, c := range s.Children {
		if c.Handles(uri) {
			c.Sync(uri, lang, text)
		}
	}
}

// Close closes uri in every server and forgets its diagnostics.
func (s *Session) Close(uri string) {
	for _, c := range s.Children {
		c.Close(uri)
	}
	s.mu.Lock()
	for _, m := range s.pulled {
		delete(m, uri)
	}
	for _, m := range s.pushed {
		delete(m, uri)
	}
	s.mu.Unlock()
}

// Saved tells every server that works on uri that it was saved.
func (s *Session) Saved(uri string) {
	for _, c := range s.Children {
		if c.Handles(uri) {
			c.Saved(uri)
		}
	}
}

// Lock and Unlock bracket a sequence that must not see another operation's text.
func (s *Session) Lock()   { s.view.Lock() }
func (s *Session) Unlock() { s.view.Unlock() }

// ErrNoPull reports a server that does not answer textDocument/diagnostic.
var ErrNoPull = errors.New("does not answer textDocument/diagnostic")

// Pull asks one server for the diagnostics of uri, as it now sees it. The caller holds the lock and
// has synced the text.
func (s *Session) Pull(ctx context.Context, c *Child, uri string) error {
	var report struct {
		Kind  string            `json:"kind"`
		Items []json.RawMessage `json:"items"`
	}
	ok, err := c.Ask(ctx, "textDocument/diagnostic", map[string]any{"textDocument": map[string]any{"uri": uri}}, &report)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoPull
	}
	s.mu.Lock()
	if s.pulled[c] == nil {
		s.pulled[c] = map[string][]json.RawMessage{}
	}
	if report.Kind != "unchanged" {
		s.pulled[c][uri] = report.Items
	}
	s.mu.Unlock()
	return nil
}

// Diagnose syncs text and pulls diagnostics for uri from every server whose diagnostics are shown.
// Servers that do not answer pulls keep the diagnostics they push. It returns the servers that do
// not answer pulls.
func (s *Session) Diagnose(ctx context.Context, uri, text string) ([]*Child, error) {
	s.Sync(uri, text)
	var pushOnly []*Child
	for _, c := range s.diagnosticSources(uri) {
		err := s.Pull(ctx, c, uri)
		if errors.Is(err, ErrNoPull) {
			pushOnly = append(pushOnly, c)
			continue
		}
		if err != nil {
			return pushOnly, fmt.Errorf("%s: %w", c.Server.Name, err)
		}
	}
	return pushOnly, nil
}

// Diagnostic is a diagnostic and the server that reported it.
type Diagnostic struct {
	Server string
	Role   Role
	Raw    json.RawMessage
}

// Diagnostics returns the current diagnostics of uri from every server whose diagnostics are shown.
// A project server's diagnostics are its answers to pulls only: a server that does not answer pulls
// may diagnose by pushing or not diagnose at all, and nothing in LSP tells which, nor when pushed
// diagnostics are complete; so its pushes count neither in CI nor in the editor. A user server's
// diagnostics are its answers to pulls, or else what it last pushed.
func (s *Session) Diagnostics(uri string) []Diagnostic {
	sources := s.diagnosticSources(uri)
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Diagnostic
	for _, c := range sources {
		items, ok := s.pulled[c][uri]
		if !ok && c.Role == RoleUser {
			items = s.pushed[c][uri]
		}
		for _, it := range items {
			out = append(out, Diagnostic{Server: c.Server.Name, Role: c.Role, Raw: it})
		}
	}
	return out
}

// FormatOptions are the formatting options rulebook sends. They are fixed, not the editor's, so that
// formatting does not depend on the editor; projects configure formatting in the tools' own files.
var FormatOptions = map[string]any{"tabSize": 4, "insertSpaces": true}

// Format applies the formatting of the servers that judge uri, in declaration order, each to the
// previous one's result. The caller holds the lock; afterwards the servers see the result.
func (s *Session) Format(ctx context.Context, uri, text string) (string, error) {
	lang := LanguageID(uri)
	for _, c := range s.judges(uri) {
		c.Sync(uri, lang, text)
		var edits []TextEdit
		ok, err := c.Ask(ctx, "textDocument/formatting", map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"options":      FormatOptions,
		}, &edits)
		if err != nil {
			return "", fmt.Errorf("%s: formatting: %w", c.Server.Name, err)
		}
		if !ok {
			continue
		}
		if text, err = ApplyEdits(text, edits); err != nil {
			return "", fmt.Errorf("%s: formatting: %w", c.Server.Name, err)
		}
	}
	return text, nil
}

// FixAll applies the source.fixAll code actions of the servers that judge uri, in declaration order,
// each to the previous one's result. The caller holds the lock; afterwards the servers see the result.
func (s *Session) FixAll(ctx context.Context, uri, text string) (string, error) {
	lang := LanguageID(uri)
	for _, c := range s.judges(uri) {
		c.Sync(uri, lang, text)
		var actions []json.RawMessage
		ok, err := c.Ask(ctx, "textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"range":        Range{End: EndOf(text)},
			"context":      map[string]any{"diagnostics": []any{}, "only": []string{"source.fixAll"}, "triggerKind": 1},
		}, &actions)
		if err != nil {
			return "", fmt.Errorf("%s: fix: %w", c.Server.Name, err)
		}
		if !ok {
			continue
		}
		for _, raw := range actions {
			if text, err = s.applyAction(ctx, c, uri, lang, text, raw); err != nil {
				return "", fmt.Errorf("%s: fix: %w", c.Server.Name, err)
			}
		}
	}
	return text, nil
}

type command struct {
	Title     string            `json:"title"`
	Command   string            `json:"command"`
	Arguments []json.RawMessage `json:"arguments,omitempty"`
}

func (s *Session) applyAction(ctx context.Context, c *Child, uri, lang, text string, raw json.RawMessage) (string, error) {
	var probe struct {
		Command json.RawMessage `json:"command"`
	}
	json.Unmarshal(raw, &probe)
	if len(probe.Command) > 0 && probe.Command[0] == '"' { // a bare Command
		var cmd command
		json.Unmarshal(raw, &cmd)
		return s.execute(ctx, c, uri, lang, text, cmd)
	}
	var action struct {
		Kind    string          `json:"kind"`
		Edit    json.RawMessage `json:"edit"`
		Command *command        `json:"command"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &action); err != nil {
		return "", err
	}
	if action.Kind != "" && action.Kind != "source.fixAll" && !strings.HasPrefix(action.Kind, "source.fixAll.") {
		return text, nil
	}
	if len(action.Edit) == 0 && action.Command == nil && len(action.Data) > 0 {
		var resolved json.RawMessage
		ok, err := c.Ask(ctx, "codeAction/resolve", raw, &resolved)
		if err != nil {
			return "", err
		}
		if ok {
			json.Unmarshal(resolved, &action)
		}
	}
	var err error
	if len(action.Edit) > 0 && string(action.Edit) != "null" {
		if text, err = ApplyWorkspaceEdit(text, uri, action.Edit); err != nil {
			return "", err
		}
		c.Sync(uri, lang, text)
	}
	if action.Command != nil {
		return s.execute(ctx, c, uri, lang, text, *action.Command)
	}
	return text, nil
}

// execute runs a server command whose workspace/applyEdit edits the text being fixed, not the editor.
func (s *Session) execute(ctx context.Context, c *Child, uri, lang, text string, cmd command) (string, error) {
	cap := &capture{uri: uri, text: &text}
	s.mu.Lock()
	s.capture[c] = cap
	s.mu.Unlock()
	err := c.Call(ctx, "workspace/executeCommand", map[string]any{"command": cmd.Command, "arguments": cmd.Arguments}, nil)
	s.mu.Lock()
	delete(s.capture, c)
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	if cap.err != nil {
		return "", cap.err
	}
	c.Sync(uri, lang, text)
	return text, nil
}

func (s *Session) applyEdit(ctx context.Context, c *Child, params json.RawMessage) (any, error) {
	s.mu.Lock()
	cap := s.capture[c]
	s.mu.Unlock()
	if cap != nil {
		var p struct {
			Edit json.RawMessage `json:"edit"`
		}
		json.Unmarshal(params, &p)
		out, err := ApplyWorkspaceEdit(*cap.text, cap.uri, p.Edit)
		if err != nil {
			cap.err = err
			return map[string]any{"applied": false, "failureReason": err.Error()}, nil
		}
		*cap.text = out
		return map[string]any{"applied": true}, nil
	}
	if c.Role == RoleUser && s.ForwardApplyEdit != nil {
		return s.ForwardApplyEdit(ctx, params)
	}
	return map[string]any{"applied": false, "failureReason": "rulebook applies a project server's edits only as part of a fix"}, nil
}

func (s *Session) notify(c *Child, method string, params json.RawMessage) {
	switch method {
	case "textDocument/publishDiagnostics":
		var p struct {
			URI         string            `json:"uri"`
			Diagnostics []json.RawMessage `json:"diagnostics"`
		}
		if json.Unmarshal(params, &p) != nil {
			return
		}
		s.mu.Lock()
		if s.pushed[c] == nil {
			s.pushed[c] = map[string][]json.RawMessage{}
		}
		s.pushed[c][p.URI] = p.Diagnostics
		s.mu.Unlock()
		if s.OnPushed != nil {
			s.OnPushed(p.URI)
		}
	case "workspace/diagnostic/refresh":
		if s.OnRefresh != nil {
			s.OnRefresh()
		}
	case "window/showMessage", "window/logMessage":
		if s.OnMessage != nil {
			s.OnMessage(c, method, params)
		}
	}
}
