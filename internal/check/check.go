// Package check runs a project's declared servers over its files, for CI (`rulebook check`) and for
// fixing files (`rulebook fix`). It uses the same Session as the editor, so it asks the same servers
// the same questions.
package check

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/upnt/rulebook/internal/decl"
	"github.com/upnt/rulebook/internal/glob"
	"github.com/upnt/rulebook/internal/lsp"
)

// Problem is something that makes a file incorrect.
type Problem struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`   // 1-based, 0 for the whole file
	Column   int    `json:"column"` // 1-based, 0 when unknown
	Severity int    `json:"severity"`
	Server   string `json:"server"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message"`
}

// Result is what a check found.
type Result struct {
	Files    int       `json:"files"`
	Problems []Problem `json:"problems"`
	// Failed counts the problems at least as severe as the project's fail_on.
	Failed int `json:"failed"`
	// NoDiagnostics names the servers that do not answer textDocument/diagnostic: they contribute
	// formatting and fixes but no diagnostics, here and in editors.
	NoDiagnostics []string `json:"noDiagnostics,omitempty"`
}

// Files returns the project's files that some declared server works on, among paths (all files
// when paths is empty). Paths are relative to the root.
func Files(project *decl.Project, paths []string) ([]string, error) {
	all, err := glob.ProjectFiles(project.Root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range all {
		if len(paths) > 0 && !under(f, paths) {
			continue
		}
		for _, s := range project.Servers {
			if s.Handles(f) {
				out = append(out, f)
				break
			}
		}
	}
	return out, nil
}

func under(f string, paths []string) bool {
	for _, p := range paths {
		if p == "." || f == p || strings.HasPrefix(f, p+"/") {
			return true
		}
	}
	return false
}

func start(ctx context.Context, project *decl.Project, log io.Writer) (*lsp.Session, error) {
	sess, errs := lsp.StartSession(ctx, project, nil, project.Root, log)
	if len(errs) > 0 {
		sess.Shutdown(ctx)
		return nil, errors.Join(errs...)
	}
	return sess, nil
}

// Check diagnoses and format-checks the files. Diagnostics are pulled from every server; see
// lsp.Session.Diagnostics for servers that do not answer pulls.
func Check(ctx context.Context, project *decl.Project, files []string, log io.Writer) (*Result, error) {
	sess, err := start(ctx, project, log)
	if err != nil {
		return nil, err
	}
	defer sess.Shutdown(ctx)
	res := &Result{Files: len(files)}
	sess.Lock()
	defer sess.Unlock()
	for _, rel := range files {
		path := filepath.Join(project.Root, filepath.FromSlash(rel))
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		uri, text := lsp.PathToURI(path), string(data)
		pushOnly, err := sess.Diagnose(ctx, uri, text)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		for _, c := range pushOnly {
			if !slices.Contains(res.NoDiagnostics, c.Server.Name) {
				res.NoDiagnostics = append(res.NoDiagnostics, c.Server.Name)
			}
		}
		for _, d := range sess.Diagnostics(uri) {
			res.add(project, toProblem(rel, d))
		}
		formatted, err := sess.Format(ctx, uri, text)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		if formatted != text {
			res.add(project, Problem{Path: rel, Severity: 1, Server: "rulebook", Code: "format",
				Message: "not formatted (run `rulebook fix`)"})
		}
		sess.Close(uri)
	}
	return res, nil
}

func (r *Result) add(project *decl.Project, p Problem) {
	r.Problems = append(r.Problems, p)
	if p.Severity <= project.FailOn {
		r.Failed++
	}
}

func toProblem(rel string, d lsp.Diagnostic) Problem {
	var diag struct {
		Range    lsp.Range       `json:"range"`
		Severity int             `json:"severity"`
		Code     json.RawMessage `json:"code"`
		Message  string          `json:"message"`
	}
	json.Unmarshal(d.Raw, &diag)
	p := Problem{
		Path:     rel,
		Line:     diag.Range.Start.Line + 1,
		Column:   diag.Range.Start.Character + 1,
		Severity: diag.Severity,
		Server:   d.Server,
		Message:  diag.Message,
	}
	if p.Severity == 0 {
		p.Severity = 1 // an unspecified severity counts as an error
	}
	if len(diag.Code) > 0 && string(diag.Code) != "null" {
		var s string
		if json.Unmarshal(diag.Code, &s) != nil {
			s = string(diag.Code)
		}
		p.Code = s
	}
	return p
}

// Fix applies the servers' fixes and formatting to the files and writes the files that change. It
// returns the files it changed.
func Fix(ctx context.Context, project *decl.Project, files []string, log io.Writer) ([]string, error) {
	sess, err := start(ctx, project, log)
	if err != nil {
		return nil, err
	}
	defer sess.Shutdown(ctx)
	sess.Lock()
	defer sess.Unlock()
	var changed []string
	for _, rel := range files {
		path := filepath.Join(project.Root, filepath.FromSlash(rel))
		info, err := os.Stat(path)
		if err != nil {
			return changed, err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return changed, err
		}
		uri, text := lsp.PathToURI(path), string(data)
		sess.Sync(uri, text)
		out, err := sess.FixAll(ctx, uri, text)
		if err == nil {
			out, err = sess.Format(ctx, uri, out)
		}
		sess.Close(uri)
		if err != nil {
			return changed, fmt.Errorf("%s: %w", rel, err)
		}
		if out != text {
			if err := os.WriteFile(path, []byte(out), info.Mode().Perm()); err != nil {
				return changed, err
			}
			changed = append(changed, rel)
		}
	}
	return changed, nil
}

// Write reports the result: "text" for people, "github" for GitHub Actions annotations, or "json".
func Write(w io.Writer, format string, res *Result) error {
	switch format {
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	case "text", "github":
		names := map[int]string{1: "error", 2: "warning", 3: "info", 4: "hint"}
		for _, p := range res.Problems {
			loc := p.Path
			if p.Line > 0 {
				loc = fmt.Sprintf("%s:%d:%d", p.Path, p.Line, p.Column)
			}
			code := ""
			if p.Code != "" {
				code = " " + p.Code
			}
			fmt.Fprintf(w, "%s: %s: [%s%s] %s\n", loc, names[p.Severity], p.Server, code, p.Message)
			if format == "github" {
				level := map[int]string{1: "error", 2: "warning"}[p.Severity]
				if level == "" {
					level = "notice"
				}
				fmt.Fprintf(w, "::%s file=%s,line=%d,col=%d,title=%s::%s\n", level, escape(p.Path, true),
					max(p.Line, 1), max(p.Column, 1), escape(p.Server+code, true), escape(p.Message, false))
			}
		}
		for _, name := range res.NoDiagnostics {
			fmt.Fprintf(w, "note: %s does not answer textDocument/diagnostic; it is used for formatting and fixes only\n", name)
		}
		fmt.Fprintf(w, "%d files, %d problems, %d failing\n", res.Files, len(res.Problems), res.Failed)
		return nil
	}
	return fmt.Errorf("unknown report format %q", format)
}

func escape(s string, property bool) string {
	r := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	s = r.Replace(s)
	if property {
		s = strings.NewReplacer(":", "%3A", ",", "%2C").Replace(s)
	}
	return s
}
