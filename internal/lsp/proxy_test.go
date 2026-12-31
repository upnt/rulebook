package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/upnt/rulebook/internal/fakels"
	"github.com/upnt/rulebook/internal/jsonrpc"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakels.Env) == "1" {
		fakels.Main(os.Args[1:])
		return
	}
	os.Exit(m.Run())
}

// setup writes a table of fake servers, the project and the user's declaration, and returns the root.
func setup(t *testing.T, project, user string, files map[string]string) string {
	t.Helper()
	t.Setenv(fakels.Env, "1")
	dir := t.TempDir()
	var table strings.Builder
	for _, mode := range []string{"linter", "cmdfixer", "formatter", "pusher", "completer"} {
		fmt.Fprintf(&table, "[%s]\ncommand = [%q, %q]\nfiles = [\"*.txt\"]\n\n", mode, os.Args[0], mode)
	}
	write := func(path, content string) {
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "table.toml"), table.String())
	write(filepath.Join(dir, "user.toml"), user)
	root := filepath.Join(dir, "project")
	write(filepath.Join(root, "rulebook.toml"), project)
	for name, content := range files {
		write(filepath.Join(root, name), content)
	}
	t.Setenv("RULEBOOK_TABLE", filepath.Join(dir, "table.toml"))
	t.Setenv("RULEBOOK_USER_CONFIG", filepath.Join(dir, "user.toml"))
	return root
}

type editor struct {
	t       *testing.T
	conn    *jsonrpc.Conn
	notes   chan *jsonrpc.Request
	backlog []*jsonrpc.Request
}

func startEditor(t *testing.T, root string) *editor {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Serve(ctx, inR, outW, io.Discard)
		close(done)
	}()
	e := &editor{t: t, notes: make(chan *jsonrpc.Request, 100)}
	e.conn = jsonrpc.New(bufio.NewReader(outR), inW, func(ctx context.Context, req *jsonrpc.Request) (any, error) {
		if req.IsNotification() {
			e.notes <- req
		}
		return nil, nil
	})
	go e.conn.Run(ctx)
	t.Cleanup(func() {
		e.conn.Call(context.Background(), "shutdown", nil, nil)
		e.conn.Notify("exit", nil)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the server did not exit")
		}
		cancel()
	})
	var res map[string]any
	e.call("initialize", map[string]any{"rootUri": PathToURI(root), "capabilities": map[string]any{}}, &res)
	e.conn.Notify("initialized", map[string]any{})
	return e
}

func (e *editor) call(method string, params any, result any) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.conn.Call(ctx, method, params, result); err != nil {
		e.t.Fatalf("%s: %v", method, err)
	}
}

// diagnostics waits for the published diagnostics of uri that satisfy ok, and returns their messages.
func (e *editor) diagnostics(uri string, ok func([]string) bool) []string {
	e.t.Helper()
	check := func(n *jsonrpc.Request) ([]string, bool) {
		if n.Method != "textDocument/publishDiagnostics" {
			return nil, false
		}
		var p struct {
			URI         string `json:"uri"`
			Diagnostics []struct {
				Message string `json:"message"`
				Source  string `json:"source"`
			} `json:"diagnostics"`
		}
		json.Unmarshal(n.Params, &p)
		if p.URI != uri {
			return nil, false
		}
		var msgs []string
		for _, d := range p.Diagnostics {
			msgs = append(msgs, d.Source+": "+d.Message)
		}
		slices.Sort(msgs)
		return msgs, ok(msgs)
	}
	for i, n := range e.backlog {
		if msgs, good := check(n); good {
			e.backlog = append(e.backlog[:i], e.backlog[i+1:]...)
			return msgs
		}
	}
	timeout := time.After(20 * time.Second)
	var last []string
	for {
		select {
		case n := <-e.notes:
			msgs, good := check(n)
			if good {
				return msgs
			}
			if msgs != nil {
				last = msgs
			}
			e.backlog = append(e.backlog, n)
		case <-timeout:
			e.t.Fatalf("timed out waiting for diagnostics of %s; last: %v", uri, last)
		}
	}
}

func equal(want ...string) func([]string) bool {
	return func(got []string) bool { return slices.Equal(got, want) }
}

func TestEditor(t *testing.T) {
	root := setup(t, `
[[server]]
name = "linter"
version = "1"
settings = { message = "the project says bad" }

[[server]]
name = "formatter"
version = "1"
`, `
[[server]]
name = "linter"
version = "1"
settings = { message = "the user says bad" }

[[server]]
name = "completer"
version = "1"

[[server]]
name = "pusher"
version = "1"
`, map[string]string{"a.txt": "ok  bad\n"})
	e := startEditor(t, root)
	uri := PathToURI(filepath.Join(root, "a.txt"))

	// Diagnostics: the project's linter with the project's settings (not the user's instance of the
	// same server), and the user's own servers that the project does not declare.
	e.conn.Notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": uri, "languageId": "text", "version": 1, "text": "ok  bad\ntodo\n"}})
	e.diagnostics(uri, equal("completer: found bad", "linter: the project says bad", "pusher: found todo"))

	// Formatting: the project's formatter, with fixed options.
	var edits []TextEdit
	e.call("textDocument/formatting", map[string]any{"textDocument": map[string]any{"uri": uri},
		"options": map[string]any{"tabSize": 8, "insertSpaces": false}}, &edits)
	if out, _ := ApplyEdits("ok  bad\ntodo\n", edits); out != "ok bad\ntodo\n" {
		t.Fatalf("formatting gave %q", out)
	}

	// Fix-all: only when asked for by kind, from the project's servers.
	var actions []struct {
		Kind string `json:"kind"`
		Edit struct {
			Changes map[string][]TextEdit `json:"changes"`
		} `json:"edit"`
	}
	e.call("textDocument/codeAction", map[string]any{"textDocument": map[string]any{"uri": uri},
		"range": Range{}, "context": map[string]any{"diagnostics": []any{}}}, &actions)
	if len(actions) != 0 {
		t.Fatalf("code actions without only: %+v", actions)
	}
	e.call("textDocument/codeAction", map[string]any{"textDocument": map[string]any{"uri": uri},
		"range": Range{}, "context": map[string]any{"diagnostics": []any{}, "only": []string{"source.fixAll"}}}, &actions)
	if len(actions) != 1 || actions[0].Kind != kindFixAll {
		t.Fatalf("fix-all actions: %+v", actions)
	}
	if out, _ := ApplyEdits("ok  bad\ntodo\n", actions[0].Edit.Changes[uri]); out != "ok  good\ntodo\n" {
		t.Fatalf("fix-all gave %q", out)
	}

	// Comfort comes from the user's servers.
	var items []map[string]any
	e.call("textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": uri},
		"position": Position{}}, &items)
	if len(items) != 1 || items[0]["label"] != "hello" {
		t.Fatalf("completion: %v", items)
	}
	var resolved map[string]any
	e.call("completionItem/resolve", items[0], &resolved)
	if resolved["detail"] != "resolved" {
		t.Fatalf("resolve: %v", resolved)
	}
	var hover map[string]any
	e.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": uri}, "position": Position{}}, &hover)
	if hover["contents"] != "hover from completer" {
		t.Fatalf("hover: %v", hover)
	}

	// After an edit, the diagnostics follow the text. The servers were moved back to the document's
	// text after formatting and fixing, which the editor did not apply.
	e.conn.Notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 2},
		"contentChanges": []any{map[string]any{"text": "fine\n"}}})
	e.diagnostics(uri, equal())
}

func TestApplyEdits(t *testing.T) {
	text := "aé😀b\nline2\n"
	out, err := ApplyEdits(text, []TextEdit{
		{Range: Range{Start: Position{0, 4}, End: Position{0, 5}}, NewText: "B"},
		{Range: Range{Start: Position{1, 0}, End: Position{1, 0}}, NewText: "1"},
		{Range: Range{Start: Position{1, 0}, End: Position{1, 0}}, NewText: "2"},
	})
	if err != nil || out != "aé😀B\n12line2\n" {
		t.Fatalf("%q, %v", out, err)
	}
	if _, err := ApplyEdits(text, []TextEdit{{Range: Range{End: Position{0, 3}}}, {Range: Range{Start: Position{0, 1}, End: Position{0, 2}}}}); err == nil {
		t.Fatal("overlapping edits were accepted")
	}
	if p := EndOf("a\n😀"); p != (Position{1, 2}) {
		t.Fatalf("EndOf = %+v", p)
	}
}
