// Package fakels is a language server for tests. Tests run their own binary as the server: TestMain
// calls Main when RULEBOOK_FAKELS is set. The first argument chooses the behavior:
//
//	linter     pulls: a problem on every line containing "bad"; the message is the "message" setting
//	           (workspace/configuration), or "found bad". Fix-all replaces bad with good (an edit).
//	cmdfixer   like linter, but its fix-all is a command whose workspace/applyEdit replaces bad with fixed
//	formatter  formats by replacing runs of spaces with one space; no diagnostics
//	pusher     does not answer pulls; pushes a problem on every line containing "todo"
//	completer  completion ("hello", resolved with a detail) and hover; pulls a problem for "bad" too
package fakels

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/upnt/rulebook/internal/jsonrpc"
)

// Env is the environment variable that makes a test binary run Main.
const Env = "RULEBOOK_FAKELS"

type server struct {
	mode string
	conn *jsonrpc.Conn
	mu   sync.Mutex
	docs map[string]string
}

// Main runs the server on standard input and output.
func Main(args []string) {
	s := &server{mode: args[0], docs: map[string]string{}}
	s.conn = jsonrpc.New(os.Stdin, os.Stdout, s.handle)
	s.conn.Run(context.Background())
}

func (s *server) text(uri string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.docs[uri]
}

func lines(text, word string) []map[string]any {
	var out []map[string]any
	for i, l := range strings.Split(text, "\n") {
		if c := strings.Index(l, word); c >= 0 {
			out = append(out, map[string]any{
				"range":    map[string]any{"start": map[string]any{"line": i, "character": c}, "end": map[string]any{"line": i, "character": c + len(word)}},
				"severity": 1,
				"code":     strings.ToUpper(word),
				"message":  "found " + word,
			})
		}
	}
	return out
}

func whole(text, newText string) []map[string]any {
	n := strings.Count(text, "\n")
	last := text[strings.LastIndexByte(text, '\n')+1:]
	return []map[string]any{{"range": map[string]any{"start": map[string]any{"line": 0, "character": 0},
		"end": map[string]any{"line": n, "character": len(last)}}, "newText": newText}}
}

func (s *server) handle(ctx context.Context, req *jsonrpc.Request) (any, error) {
	var p struct {
		TextDocument struct {
			URI  string `json:"uri"`
			Text string `json:"text"`
		} `json:"textDocument"`
		ContentChanges []struct {
			Text string `json:"text"`
		} `json:"contentChanges"`
		Command string `json:"command"`
	}
	json.Unmarshal(req.Params, &p)
	uri := p.TextDocument.URI
	notFound := &jsonrpc.Error{Code: jsonrpc.MethodNotFound, Message: "no " + req.Method}
	pulls := s.mode == "linter" || s.mode == "cmdfixer" || s.mode == "completer"

	switch req.Method {
	case "initialize":
		caps := map[string]any{"textDocumentSync": 1}
		switch s.mode {
		case "completer":
			caps["completionProvider"] = map[string]any{"resolveProvider": true}
			caps["hoverProvider"] = true
		case "cmdfixer":
			caps["executeCommandProvider"] = map[string]any{"commands": []string{"fake.fix"}}
		}
		return map[string]any{"capabilities": caps}, nil
	case "shutdown":
		return nil, nil
	case "exit":
		os.Exit(0)
	case "textDocument/didOpen", "textDocument/didChange":
		text := p.TextDocument.Text
		if req.Method == "textDocument/didChange" {
			text = p.ContentChanges[len(p.ContentChanges)-1].Text
		}
		s.mu.Lock()
		s.docs[uri] = text
		s.mu.Unlock()
		if s.mode == "pusher" {
			s.conn.Notify("textDocument/publishDiagnostics", map[string]any{"uri": uri, "diagnostics": lines(text, "todo")})
		}
		return nil, nil
	case "textDocument/diagnostic":
		if !pulls {
			return nil, notFound
		}
		ds := lines(s.text(uri), "bad")
		var cfg []map[string]any
		s.conn.Call(ctx, "workspace/configuration", map[string]any{"items": []any{map[string]any{}}}, &cfg)
		if len(cfg) > 0 && cfg[0] != nil {
			if m, ok := cfg[0]["message"].(string); ok {
				for _, d := range ds {
					d["message"] = m
				}
			}
		}
		return map[string]any{"kind": "full", "items": ds}, nil
	case "textDocument/formatting":
		if s.mode != "formatter" {
			return nil, notFound
		}
		text := s.text(uri)
		out := regexp.MustCompile(` {2,}`).ReplaceAllString(text, " ")
		if out == text {
			return []any{}, nil
		}
		return whole(text, out), nil
	case "textDocument/codeAction":
		text := s.text(uri)
		switch s.mode {
		case "linter":
			if !strings.Contains(text, "bad") {
				return []any{}, nil
			}
			return []any{map[string]any{"title": "fix all", "kind": "source.fixAll.fake",
				"edit": map[string]any{"changes": map[string]any{uri: whole(text, strings.ReplaceAll(text, "bad", "good"))}}}}, nil
		case "cmdfixer":
			if !strings.Contains(text, "bad") {
				return []any{}, nil
			}
			return []any{map[string]any{"title": "fix all", "kind": "source.fixAll.fake",
				"command": map[string]any{"title": "fix", "command": "fake.fix", "arguments": []string{uri}}}}, nil
		}
		return nil, notFound
	case "workspace/executeCommand":
		if s.mode != "cmdfixer" || p.Command != "fake.fix" {
			return nil, notFound
		}
		var args struct {
			Arguments []string `json:"arguments"`
		}
		json.Unmarshal(req.Params, &args)
		target := args.Arguments[0]
		text := s.text(target)
		var res struct {
			Applied bool `json:"applied"`
		}
		err := s.conn.Call(ctx, "workspace/applyEdit", map[string]any{"edit": map[string]any{"changes": map[string]any{
			target: whole(text, strings.ReplaceAll(text, "bad", "fixed"))}}}, &res)
		if err != nil || !res.Applied {
			return nil, fmt.Errorf("edit not applied: %v", err)
		}
		return nil, nil
	case "textDocument/completion":
		if s.mode != "completer" {
			return nil, notFound
		}
		return []any{map[string]any{"label": "hello", "data": map[string]any{"id": 7}}}, nil
	case "completionItem/resolve":
		var item map[string]any
		json.Unmarshal(req.Params, &item)
		data, _ := item["data"].(map[string]any)
		if data == nil || data["id"] != float64(7) {
			return nil, fmt.Errorf("resolve got the wrong data: %v", item["data"])
		}
		item["detail"] = "resolved"
		return item, nil
	case "textDocument/hover":
		if s.mode != "completer" {
			return nil, notFound
		}
		return map[string]any{"contents": "hover from completer"}, nil
	}
	if req.IsNotification() {
		return nil, nil
	}
	return nil, notFound
}
