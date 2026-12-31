// Package lsp runs the declared language servers and serves them to an editor as one language
// server, or to `rulebook check` and `rulebook fix`.
package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/upnt/rulebook/internal/decl"
	"github.com/upnt/rulebook/internal/install"
	"github.com/upnt/rulebook/internal/jsonrpc"
)

// Role says why a server runs.
type Role int

const (
	// RoleProject servers decide what is correct: only their diagnostics, formatting and fixes are used.
	RoleProject Role = iota
	// RoleUser servers give the user comfort: completion, navigation, hints and the rest.
	RoleUser
)

func (r Role) String() string {
	if r == RoleProject {
		return "project"
	}
	return "user"
}

// clientCapabilities are what rulebook, as the client of every server, announces. They are the same
// for every server and in every use (editor or CI), so a server cannot behave differently for one
// editor than for another or for CI.
var clientCapabilities = map[string]any{
	"general": map[string]any{"positionEncodings": []string{"utf-16"}},
	"workspace": map[string]any{
		"applyEdit":              true,
		"workspaceEdit":          map[string]any{"documentChanges": true},
		"configuration":          true,
		"workspaceFolders":       true,
		"didChangeConfiguration": map[string]any{"dynamicRegistration": false},
		"executeCommand":         map[string]any{"dynamicRegistration": false},
		"diagnostics":            map[string]any{"refreshSupport": true},
	},
	"textDocument": map[string]any{
		"synchronization": map[string]any{"dynamicRegistration": false, "didSave": true},
		// Pull diagnostics: servers that register them only dynamically (pyright) answer in pull mode.
		"diagnostic":         map[string]any{"dynamicRegistration": true, "relatedDocumentSupport": false},
		"publishDiagnostics": map[string]any{"relatedInformation": true, "codeDescriptionSupport": true, "dataSupport": true},
		"formatting":         map[string]any{"dynamicRegistration": true},
		"codeAction": map[string]any{
			"dynamicRegistration": true,
			"codeActionLiteralSupport": map[string]any{"codeActionKind": map[string]any{"valueSet": []string{
				"", "quickfix", "refactor", "refactor.extract", "refactor.inline", "refactor.rewrite",
				"source", "source.organizeImports", "source.fixAll",
			}}},
			"resolveSupport":     map[string]any{"properties": []string{"edit"}},
			"dataSupport":        true,
			"isPreferredSupport": true,
		},
		"completion": map[string]any{
			"dynamicRegistration": false,
			"completionItem": map[string]any{
				"snippetSupport":       true,
				"documentationFormat":  []string{"markdown", "plaintext"},
				"resolveSupport":       map[string]any{"properties": []string{"documentation", "detail", "additionalTextEdits"}},
				"insertReplaceSupport": true,
				"labelDetailsSupport":  true,
				"deprecatedSupport":    true,
			},
			"contextSupport": true,
		},
		"hover":             map[string]any{"dynamicRegistration": false, "contentFormat": []string{"markdown", "plaintext"}},
		"signatureHelp":     map[string]any{"dynamicRegistration": false, "signatureInformation": map[string]any{"documentationFormat": []string{"markdown", "plaintext"}}},
		"definition":        map[string]any{"dynamicRegistration": false, "linkSupport": true},
		"declaration":       map[string]any{"dynamicRegistration": false, "linkSupport": true},
		"typeDefinition":    map[string]any{"dynamicRegistration": false, "linkSupport": true},
		"implementation":    map[string]any{"dynamicRegistration": false, "linkSupport": true},
		"references":        map[string]any{"dynamicRegistration": false},
		"documentHighlight": map[string]any{"dynamicRegistration": false},
		"documentSymbol":    map[string]any{"dynamicRegistration": false, "hierarchicalDocumentSymbolSupport": true},
		"rename":            map[string]any{"dynamicRegistration": false, "prepareSupport": true},
		"inlayHint":         map[string]any{"dynamicRegistration": false},
		"foldingRange":      map[string]any{"dynamicRegistration": false},
		"selectionRange":    map[string]any{"dynamicRegistration": false},
		"semanticTokens": map[string]any{
			"dynamicRegistration": false,
			"requests":            map[string]any{"full": true, "range": true},
			"formats":             []string{"relative"},
			"tokenTypes": []string{"namespace", "type", "class", "enum", "interface", "struct", "typeParameter",
				"parameter", "variable", "property", "enumMember", "event", "function", "method", "macro",
				"keyword", "modifier", "comment", "string", "number", "regexp", "operator", "decorator"},
			"tokenModifiers": []string{"declaration", "definition", "readonly", "static", "deprecated",
				"abstract", "async", "modification", "documentation", "defaultLibrary"},
		},
	},
	"window": map[string]any{"workDoneProgress": false, "showMessage": map[string]any{}},
}

// Hooks receive what a server sends that is not an answer to rulebook.
type Hooks struct {
	// Notify receives notifications (publishDiagnostics, showMessage, logMessage) and the
	// workspace/diagnostic/refresh request.
	Notify func(c *Child, method string, params json.RawMessage)
	// ApplyEdit answers the server's workspace/applyEdit request.
	ApplyEdit func(ctx context.Context, c *Child, params json.RawMessage) (any, error)
}

// Child is one running language server.
type Child struct {
	Server decl.Server
	Role   Role
	Root   string

	conn *jsonrpc.Conn
	cmd  *exec.Cmd
	done chan struct{}
	caps map[string]json.RawMessage

	mu      sync.Mutex
	docs    map[string]*childDoc // uri -> what the server has been told
	answers map[string]bool      // method -> whether the server answered it (false: method not found)
	dynamic map[string]bool      // methods registered with client/registerCapability
}

type childDoc struct {
	version int
	text    string
}

// Start installs the server if needed, starts it in root and initializes it.
func Start(ctx context.Context, s decl.Server, role Role, root string, hooks Hooks, log io.Writer) (*Child, error) {
	bin, err := install.Ensure(ctx, &s, log)
	if err != nil {
		return nil, err
	}
	c := &Child{
		Server: s, Role: role, Root: root,
		done:    make(chan struct{}),
		docs:    map[string]*childDoc{},
		answers: map[string]bool{},
		dynamic: map[string]bool{},
	}
	program := s.Spec.Command[0]
	env := os.Environ()
	if bin != "" {
		if p := filepath.Join(bin, program); fileExists(p) || fileExists(p+".cmd") || fileExists(p+".exe") {
			program = p
		}
		env = append(env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	cmd := exec.Command(program, s.Spec.Command[1:]...)
	cmd.Dir = root
	cmd.Env = env
	cmd.Stderr = prefixWriter{w: log, prefix: s.Name + ": "}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s: %w", s.Name, err)
	}
	c.cmd = cmd
	c.conn = jsonrpc.New(stdout, stdin, c.handler(hooks))
	if trace := os.Getenv("RULEBOOK_LSP_TRACE"); trace != "" {
		c.conn.Trace = tracer(trace, s.Name)
	}
	go func() {
		c.conn.Run(context.Background())
		close(c.done)
	}()

	initCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	params := map[string]any{
		"processId":             os.Getpid(),
		"clientInfo":            map[string]any{"name": "rulebook"},
		"rootUri":               PathToURI(root),
		"rootPath":              root,
		"workspaceFolders":      []any{map[string]any{"uri": PathToURI(root), "name": filepath.Base(root)}},
		"capabilities":          clientCapabilities,
		"initializationOptions": s.InitializationOptions(),
	}
	var result struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := c.conn.Call(initCtx, "initialize", params, &result); err != nil {
		c.kill()
		return nil, fmt.Errorf("initializing %s: %w", s.Name, err)
	}
	c.caps = result.Capabilities
	c.conn.Notify("initialized", map[string]any{})
	// Sent even without settings, as editors do: some servers (pyright) wait for it before answering.
	c.conn.Notify("workspace/didChangeConfiguration", map[string]any{"settings": s.Configuration("")})
	return c, nil
}

func (c *Child) handler(hooks Hooks) jsonrpc.Handler {
	return func(ctx context.Context, req *jsonrpc.Request) (any, error) {
		switch req.Method {
		case "workspace/configuration":
			var p struct {
				Items []struct {
					Section string `json:"section"`
				} `json:"items"`
			}
			json.Unmarshal(req.Params, &p)
			out := make([]any, len(p.Items))
			for i, it := range p.Items {
				out[i] = c.Server.Configuration(it.Section)
			}
			return out, nil
		case "client/registerCapability", "client/unregisterCapability":
			var p struct {
				Registrations    []struct{ Method string } `json:"registrations"`
				Unregisterations []struct{ Method string } `json:"unregisterations"`
			}
			json.Unmarshal(req.Params, &p)
			c.mu.Lock()
			for _, r := range p.Registrations {
				c.dynamic[r.Method] = true
			}
			for _, r := range p.Unregisterations {
				delete(c.dynamic, r.Method)
			}
			c.mu.Unlock()
			return nil, nil
		case "workspace/workspaceFolders":
			return []any{map[string]any{"uri": PathToURI(c.Root), "name": filepath.Base(c.Root)}}, nil
		case "workspace/applyEdit":
			if hooks.ApplyEdit != nil {
				return hooks.ApplyEdit(ctx, c, req.Params)
			}
			return map[string]any{"applied": false}, nil
		case "workspace/diagnostic/refresh":
			if hooks.Notify != nil {
				hooks.Notify(c, req.Method, nil)
			}
			return nil, nil
		case "window/workDoneProgress/create", "window/showMessageRequest", "window/showDocument",
			"workspace/semanticTokens/refresh", "workspace/inlayHint/refresh", "workspace/codeLens/refresh",
			"workspace/foldingRange/refresh":
			return nil, nil
		}
		if req.IsNotification() {
			if hooks.Notify != nil {
				hooks.Notify(c, req.Method, req.Params)
			}
			return nil, nil
		}
		return nil, &jsonrpc.Error{Code: jsonrpc.MethodNotFound, Message: "rulebook does not handle " + req.Method}
	}
}

// Capability returns the server's static capability (nil when it does not announce it).
func (c *Child) Capability(key string) json.RawMessage {
	v := c.caps[key]
	if len(v) == 0 || string(v) == "null" || string(v) == "false" {
		return nil
	}
	return v
}

// Ask sends a request that the server may not implement. It returns ok=false, without error, when
// the server answers that the method does not exist; that answer is remembered. Whether a server
// provides diagnostics, formatting or fixes is decided this way, by its answer, not by its announced
// capabilities, which servers may register later at a time no one can know.
func (c *Child) Ask(ctx context.Context, method string, params any, result any) (ok bool, err error) {
	c.mu.Lock()
	answered, known := c.answers[method]
	c.mu.Unlock()
	if known && !answered {
		return false, nil
	}
	err = c.conn.Call(ctx, method, params, result)
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) && rpcErr.Code == jsonrpc.MethodNotFound {
		c.mu.Lock()
		c.answers[method] = false
		c.mu.Unlock()
		return false, nil
	}
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	c.answers[method] = true
	c.mu.Unlock()
	return true, nil
}

// Call forwards a request.
func (c *Child) Call(ctx context.Context, method string, params any, result any) error {
	return c.conn.Call(ctx, method, params, result)
}

// Notify forwards a notification.
func (c *Child) Notify(method string, params any) {
	c.conn.Notify(method, params)
}

// Sync makes the server see text as the content of uri, opening the document if needed.
func (c *Child) Sync(uri, languageID, text string) {
	c.mu.Lock()
	d := c.docs[uri]
	if d == nil {
		c.docs[uri] = &childDoc{version: 1, text: text}
		c.mu.Unlock()
		c.conn.Notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{
			"uri": uri, "languageId": languageID, "version": 1, "text": text}})
		return
	}
	if d.text == text {
		c.mu.Unlock()
		return
	}
	d.version++
	d.text = text
	version := d.version
	c.mu.Unlock()
	c.conn.Notify("textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": version},
		"contentChanges": []any{map[string]any{"text": text}},
	})
}

// Saved tells the server that uri was saved.
func (c *Child) Saved(uri string) {
	c.mu.Lock()
	_, open := c.docs[uri]
	c.mu.Unlock()
	if open {
		c.conn.Notify("textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": uri}})
	}
}

// Close closes the document in the server.
func (c *Child) Close(uri string) {
	c.mu.Lock()
	_, open := c.docs[uri]
	delete(c.docs, uri)
	c.mu.Unlock()
	if open {
		c.conn.Notify("textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": uri}})
	}
}

// Handles reports whether the server works on the file at uri.
func (c *Child) Handles(uri string) bool {
	path, ok := URIToPath(uri)
	if !ok {
		return false
	}
	rel, err := filepath.Rel(c.Root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return c.Server.Handles(filepath.ToSlash(rel))
}

// Shutdown stops the server.
func (c *Child) Shutdown(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := c.conn.Call(ctx, "shutdown", nil, nil); err == nil {
		c.conn.Notify("exit", nil)
	}
	select {
	case <-c.done:
	case <-ctx.Done():
	}
	c.kill()
}

func (c *Child) kill() {
	if c.cmd != nil && c.cmd.Process != nil {
		c.cmd.Process.Kill()
		c.cmd.Wait()
	}
}

// URIToPath converts a file URI to a path.
func URIToPath(uri string) (string, bool) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" {
		return "", false
	}
	p := u.Path
	if runtime.GOOS == "windows" {
		p = strings.TrimPrefix(p, "/")
	}
	return filepath.Clean(filepath.FromSlash(p)), true
}

// PathToURI converts an absolute path to a file URI.
func PathToURI(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

type prefixWriter struct {
	w      io.Writer
	prefix string
}

func (p prefixWriter) Write(b []byte) (int, error) {
	for _, line := range strings.SplitAfter(string(b), "\n") {
		if line != "" {
			io.WriteString(p.w, p.prefix+line)
		}
	}
	return len(b), nil
}

var traceMu sync.Mutex

func tracer(path, name string) func(string, []byte) {
	return func(dir string, body []byte) {
		traceMu.Lock()
		defer traceMu.Unlock()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		defer f.Close()
		fmt.Fprintf(f, "%s %s %s %s\n", time.Now().Format("15:04:05.000"), name, dir, body)
	}
}
