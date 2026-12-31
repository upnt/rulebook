package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/upnt/rulebook/internal/decl"
	"github.com/upnt/rulebook/internal/jsonrpc"
)

// forwarded are the requests answered by the user's servers, with the capability that announces them.
var forwarded = map[string]string{
	"textDocument/completion":           "completionProvider",
	"textDocument/hover":                "hoverProvider",
	"textDocument/signatureHelp":        "signatureHelpProvider",
	"textDocument/definition":           "definitionProvider",
	"textDocument/declaration":          "declarationProvider",
	"textDocument/typeDefinition":       "typeDefinitionProvider",
	"textDocument/implementation":       "implementationProvider",
	"textDocument/references":           "referencesProvider",
	"textDocument/documentHighlight":    "documentHighlightProvider",
	"textDocument/documentSymbol":       "documentSymbolProvider",
	"textDocument/rename":               "renameProvider",
	"textDocument/prepareRename":        "renameProvider",
	"textDocument/inlayHint":            "inlayHintProvider",
	"textDocument/foldingRange":         "foldingRangeProvider",
	"textDocument/selectionRange":       "selectionRangeProvider",
	"textDocument/semanticTokens/full":  "semanticTokensProvider",
	"textDocument/semanticTokens/range": "semanticTokensProvider",
	"textDocument/documentLink":         "documentLinkProvider",
	"workspace/symbol":                  "workspaceSymbolProvider",
}

const (
	kindFixAll  = "source.fixAll.rulebook"
	changeDelay = 300 * time.Millisecond
)

type document struct {
	text string
	gen  int
}

type proxy struct {
	ctx    context.Context
	cancel context.CancelFunc
	editor *jsonrpc.Conn
	log    io.Writer
	sess   *Session

	// provider is the user server whose capability was announced to the editor, per capability.
	provider map[string]*Child

	mu     sync.Mutex
	docs   map[string]*document
	timers map[string]*time.Timer
}

// Serve runs rulebook as a language server for an editor on in and out until the editor exits.
func Serve(ctx context.Context, in io.Reader, out io.Writer, log io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p := &proxy{ctx: ctx, cancel: cancel, log: log, provider: map[string]*Child{},
		docs: map[string]*document{}, timers: map[string]*time.Timer{}}
	p.editor = jsonrpc.New(in, out, p.handle)
	if trace := os.Getenv("RULEBOOK_LSP_TRACE"); trace != "" {
		p.editor.Trace = tracer(trace, "editor")
	}
	err := p.editor.Run(ctx)
	if p.sess != nil {
		p.sess.Shutdown(context.Background())
	}
	return err
}

func (p *proxy) message(typ int, msg string) {
	p.editor.Notify("window/showMessage", map[string]any{"type": typ, "message": "rulebook: " + msg})
}

func (p *proxy) handle(ctx context.Context, req *jsonrpc.Request) (any, error) {
	var params struct {
		TextDocument struct {
			URI  string `json:"uri"`
			Text string `json:"text"`
		} `json:"textDocument"`
		ContentChanges []struct {
			Text string `json:"text"`
		} `json:"contentChanges"`
		Context struct {
			Only []string `json:"only"`
		} `json:"context"`
		Command string `json:"command"`
	}
	if len(req.Params) > 0 {
		json.Unmarshal(req.Params, &params)
	}
	uri := params.TextDocument.URI

	switch req.Method {
	case "initialize":
		return p.initialize(req.Params)
	case "initialized", "workspace/didChangeConfiguration", "$/cancelRequest", "$/setTrace",
		"workspace/didChangeWatchedFiles", "workspace/didChangeWorkspaceFolders":
		return nil, nil
	case "shutdown":
		if p.sess != nil {
			p.sess.Shutdown(ctx)
		}
		return nil, nil
	case "exit":
		p.cancel()
		return nil, nil
	}
	if p.sess == nil {
		return nil, &jsonrpc.Error{Code: -32002, Message: "not initialized"}
	}

	switch req.Method {
	case "textDocument/didOpen":
		p.mu.Lock()
		p.docs[uri] = &document{text: params.TextDocument.Text}
		p.mu.Unlock()
		p.sess.Lock()
		p.sess.Sync(uri, params.TextDocument.Text)
		p.sess.Unlock()
		p.schedule(uri, 0)
		return nil, nil
	case "textDocument/didChange":
		if n := len(params.ContentChanges); n > 0 {
			text := params.ContentChanges[n-1].Text
			p.mu.Lock()
			if d := p.docs[uri]; d != nil {
				d.text = text
			}
			p.mu.Unlock()
			p.sess.Lock()
			p.sess.Sync(uri, text)
			p.sess.Unlock()
			p.schedule(uri, changeDelay)
		}
		return nil, nil
	case "textDocument/didSave":
		p.sess.Saved(uri)
		p.schedule(uri, 0)
		return nil, nil
	case "textDocument/didClose":
		p.mu.Lock()
		delete(p.docs, uri)
		if t := p.timers[uri]; t != nil {
			t.Stop()
			delete(p.timers, uri)
		}
		p.mu.Unlock()
		p.sess.Close(uri)
		p.editor.Notify("textDocument/publishDiagnostics", map[string]any{"uri": uri, "diagnostics": []any{}})
		return nil, nil
	case "textDocument/formatting":
		return p.transform(ctx, uri, p.sess.Format)
	case "textDocument/codeAction":
		return p.codeActions(ctx, uri, params.Context.Only, req.Params)
	case "codeAction/resolve", "completionItem/resolve":
		return p.resolve(ctx, req.Method, req.Params)
	case "workspace/executeCommand":
		for _, c := range p.userChildren() {
			if slices.Contains(commandsOf(c), params.Command) {
				var result json.RawMessage
				err := c.Call(ctx, req.Method, json.RawMessage(req.Params), &result)
				return result, err
			}
		}
		return nil, &jsonrpc.Error{Code: jsonrpc.InvalidParams, Message: "no server provides command " + params.Command}
	}
	if capKey, ok := forwarded[req.Method]; ok {
		return p.forward(ctx, req, uri, capKey)
	}
	if req.IsNotification() {
		return nil, nil
	}
	return nil, &jsonrpc.Error{Code: jsonrpc.MethodNotFound, Message: "rulebook does not handle " + req.Method}
}

func (p *proxy) initialize(raw json.RawMessage) (any, error) {
	var ip struct {
		RootURI          string `json:"rootUri"`
		RootPath         string `json:"rootPath"`
		WorkspaceFolders []struct {
			URI string `json:"uri"`
		} `json:"workspaceFolders"`
	}
	json.Unmarshal(raw, &ip)
	root := ""
	switch {
	case len(ip.WorkspaceFolders) > 0:
		root, _ = URIToPath(ip.WorkspaceFolders[0].URI)
	case ip.RootURI != "":
		root, _ = URIToPath(ip.RootURI)
	case ip.RootPath != "":
		root = ip.RootPath
	}
	if root == "" {
		root, _ = os.Getwd()
	}

	table, err := decl.Table()
	if err != nil {
		return nil, err
	}
	user, err := decl.LoadUser(decl.UserPath(), table)
	if err != nil {
		p.message(1, err.Error())
		user = nil
	}
	var project *decl.Project
	if projectRoot, ok := decl.FindRoot(root); ok {
		if project, err = decl.LoadProject(projectRoot, table); err != nil {
			p.message(1, err.Error())
			project = nil
		}
	}
	sess, errs := StartSession(p.ctx, project, user, root, p.log)
	for _, err := range errs {
		p.message(1, err.Error())
	}
	sess.OnPushed = func(uri string) { p.publish(uri) }
	sess.OnRefresh = func() {
		p.mu.Lock()
		var uris []string
		for uri := range p.docs {
			uris = append(uris, uri)
		}
		p.mu.Unlock()
		for _, uri := range uris {
			p.schedule(uri, 0)
		}
	}
	sess.ForwardApplyEdit = func(ctx context.Context, params json.RawMessage) (any, error) {
		var result json.RawMessage
		err := p.editor.Call(ctx, "workspace/applyEdit", params, &result)
		return result, err
	}
	sess.OnMessage = func(c *Child, method string, params json.RawMessage) {
		var m struct {
			Type    int    `json:"type"`
			Message string `json:"message"`
		}
		json.Unmarshal(params, &m)
		p.editor.Notify(method, map[string]any{"type": m.Type, "message": c.Server.Name + ": " + m.Message})
	}
	p.sess = sess

	caps := map[string]any{
		"textDocumentSync":           map[string]any{"openClose": true, "change": 1, "save": map[string]any{"includeText": false}},
		"documentFormattingProvider": true,
	}
	actionKinds := []string{kindFixAll}
	actionResolve := false
	var commands []string
	for _, c := range p.userChildren() {
		var ca struct {
			CodeActionKinds []string `json:"codeActionKinds"`
			ResolveProvider bool     `json:"resolveProvider"`
		}
		if raw := c.Capability("codeActionProvider"); raw != nil {
			json.Unmarshal(raw, &ca)
			for _, k := range ca.CodeActionKinds {
				if !slices.Contains(actionKinds, k) {
					actionKinds = append(actionKinds, k)
				}
			}
			actionResolve = actionResolve || ca.ResolveProvider
		}
		for _, cmd := range commandsOf(c) {
			if !slices.Contains(commands, cmd) {
				commands = append(commands, cmd)
			}
		}
	}
	caps["codeActionProvider"] = map[string]any{"codeActionKinds": actionKinds, "resolveProvider": actionResolve}
	if len(commands) > 0 {
		caps["executeCommandProvider"] = map[string]any{"commands": commands}
	}
	for _, capKey := range forwarded {
		if _, done := caps[capKey]; done {
			continue
		}
		for _, c := range p.userChildren() {
			if raw := c.Capability(capKey); raw != nil {
				caps[capKey] = raw
				p.provider[capKey] = c
				break
			}
		}
	}
	return map[string]any{"capabilities": caps, "serverInfo": map[string]any{"name": "rulebook"}}, nil
}

func (p *proxy) userChildren() []*Child {
	var out []*Child
	for _, c := range p.sess.Children {
		if c.Role == RoleUser {
			out = append(out, c)
		}
	}
	return out
}

func commandsOf(c *Child) []string {
	var ec struct {
		Commands []string `json:"commands"`
	}
	if raw := c.Capability("executeCommandProvider"); raw != nil {
		json.Unmarshal(raw, &ec)
	}
	return ec.Commands
}

// schedule diagnoses uri after delay; a later call for the same uri replaces an earlier one.
func (p *proxy) schedule(uri string, delay time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t := p.timers[uri]; t != nil {
		t.Stop()
	}
	d := p.docs[uri]
	if d == nil {
		return
	}
	d.gen++
	gen := d.gen
	p.timers[uri] = time.AfterFunc(delay, func() { p.diagnose(uri, gen) })
}

func (p *proxy) diagnose(uri string, gen int) {
	p.mu.Lock()
	d := p.docs[uri]
	if d == nil || d.gen != gen {
		p.mu.Unlock()
		return
	}
	text := d.text
	p.mu.Unlock()

	p.sess.Lock()
	_, err := p.sess.Diagnose(p.ctx, uri, text)
	p.sess.Unlock()
	if err != nil {
		fmt.Fprintf(p.log, "rulebook: diagnostics for %s: %v\n", uri, err)
	}
	p.mu.Lock()
	current := p.docs[uri] != nil && p.docs[uri].gen == gen
	p.mu.Unlock()
	if current {
		p.publish(uri)
	}
}

func (p *proxy) publish(uri string) {
	all := []json.RawMessage{}
	for _, d := range p.sess.Diagnostics(uri) {
		all = append(all, withSource(d))
	}
	p.editor.Notify("textDocument/publishDiagnostics", map[string]any{"uri": uri, "diagnostics": all})
}

// withSource names the server in the diagnostic's source when the server left it empty.
func withSource(d Diagnostic) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(d.Raw, &m) != nil {
		return d.Raw
	}
	if s, ok := m["source"]; !ok || string(s) == `""` || string(s) == "null" {
		m["source"], _ = json.Marshal(d.Server)
		out, _ := json.Marshal(m)
		return out
	}
	return d.Raw
}

// transform runs a formatting or fix chain on the document's text and returns one edit with the
// result. The servers are moved back to the document's text afterwards: the editor has not applied
// the result yet, and it sends the new text when it does.
func (p *proxy) transform(ctx context.Context, uri string, op func(context.Context, string, string) (string, error)) ([]any, error) {
	p.mu.Lock()
	d := p.docs[uri]
	p.mu.Unlock()
	if d == nil {
		return []any{}, nil
	}
	p.sess.Lock()
	p.mu.Lock()
	text := p.docs[uri].text
	p.mu.Unlock()
	out, err := op(ctx, uri, text)
	p.sess.Sync(uri, text)
	p.sess.Unlock()
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.RequestFailed, Message: err.Error()}
	}
	if out == text {
		return []any{}, nil
	}
	return []any{ReplaceAll(text, out)}, nil
}

func wants(only []string, kind string) bool {
	for _, k := range only {
		if k == kind || strings.HasPrefix(kind, k+".") {
			return true
		}
	}
	return false
}

func (p *proxy) codeActions(ctx context.Context, uri string, only []string, raw json.RawMessage) (any, error) {
	out := []any{}
	// Fixing runs the servers, so it is offered only when asked for by kind (source.fixAll), as
	// editors do for fix-on-save, not on every request for code actions.
	if len(only) > 0 && wants(only, kindFixAll) {
		edits, err := p.transform(ctx, uri, p.sess.FixAll)
		if err != nil {
			return nil, err
		}
		if len(edits) > 0 {
			out = append(out, map[string]any{
				"title": "Fix all (rulebook)",
				"kind":  kindFixAll,
				"edit":  map[string]any{"changes": map[string]any{uri: edits}},
			})
		}
	}
	judged := len(p.sess.judges(uri)) > 0 && p.sess.judges(uri)[0].Role == RoleProject
	for i, c := range p.sess.Children {
		if c.Role != RoleUser || !c.Handles(uri) || c.Capability("codeActionProvider") == nil {
			continue
		}
		var actions []json.RawMessage
		if err := c.Call(ctx, "textDocument/codeAction", raw, &actions); err != nil {
			continue
		}
		for _, a := range actions {
			var probe struct {
				Kind string `json:"kind"`
			}
			json.Unmarshal(a, &probe)
			// Fixes of files the project judges come from the project's servers only.
			if judged && (probe.Kind == "source.fixAll" || strings.HasPrefix(probe.Kind, "source.fixAll.")) {
				continue
			}
			out = append(out, wrapData(a, i))
		}
	}
	return out, nil
}

// forward sends a request to the user server that answers it for the document.
func (p *proxy) forward(ctx context.Context, req *jsonrpc.Request, uri, capKey string) (any, error) {
	var target *Child
	if c := p.provider[capKey]; c != nil && (uri == "" || c.Handles(uri)) {
		target = c
	} else if capKey != "semanticTokensProvider" { // the announced legend is the provider's
		for _, c := range p.userChildren() {
			if (uri == "" || c.Handles(uri)) && c.Capability(capKey) != nil {
				target = c
				break
			}
		}
	}
	if target == nil {
		return nil, nil
	}
	var result json.RawMessage
	if err := target.Call(ctx, req.Method, json.RawMessage(req.Params), &result); err != nil {
		return nil, err
	}
	if req.Method == "textDocument/completion" {
		return wrapCompletion(result, slices.Index(p.sess.Children, target)), nil
	}
	return result, nil
}

// Items resolved later carry the index of the server that made them in their data.
const dataKey = "rulebook"

func wrapData(raw json.RawMessage, index int) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return raw
	}
	inner := m["data"]
	if len(inner) == 0 {
		inner = json.RawMessage("null")
	}
	m["data"], _ = json.Marshal(map[string]json.RawMessage{dataKey: json.RawMessage(fmt.Sprint(index)), "data": inner})
	out, _ := json.Marshal(m)
	return out
}

func unwrapData(raw json.RawMessage) (json.RawMessage, int, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return raw, 0, false
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(m["data"], &data) != nil || data[dataKey] == nil {
		return raw, 0, false
	}
	var index int
	json.Unmarshal(data[dataKey], &index)
	if string(data["data"]) == "null" {
		delete(m, "data")
	} else {
		m["data"] = data["data"]
	}
	out, _ := json.Marshal(m)
	return out, index, true
}

func wrapCompletion(result json.RawMessage, index int) json.RawMessage {
	var list struct {
		IsIncomplete bool              `json:"isIncomplete"`
		Items        []json.RawMessage `json:"items"`
	}
	var items []json.RawMessage
	isList := json.Unmarshal(result, &items) == nil
	if !isList {
		if json.Unmarshal(result, &list) != nil {
			return result
		}
		items = list.Items
	}
	for i := range items {
		items[i] = wrapData(items[i], index)
	}
	if isList {
		out, _ := json.Marshal(items)
		return out
	}
	var m map[string]json.RawMessage
	json.Unmarshal(result, &m)
	m["items"], _ = json.Marshal(items)
	out, _ := json.Marshal(m)
	return out
}

func (p *proxy) resolve(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	item, index, ok := unwrapData(raw)
	if !ok || index < 0 || index >= len(p.sess.Children) {
		return raw, nil
	}
	c := p.sess.Children[index]
	var result json.RawMessage
	if err := c.Call(ctx, method, item, &result); err != nil {
		return nil, err
	}
	return wrapData(result, index), nil
}
