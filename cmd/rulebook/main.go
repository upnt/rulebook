// Command rulebook runs the language servers a project declares in rulebook.toml, and those the user
// declares for comfort, as one language server for editors (`rulebook lsp`) and as checks for CI.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/upnt/rulebook/internal/check"
	"github.com/upnt/rulebook/internal/decl"
	"github.com/upnt/rulebook/internal/install"
	"github.com/upnt/rulebook/internal/lsp"
)

const usage = `usage: rulebook <command> [arguments]

commands:
  lsp                      serve editors on standard input and output
  check [--report text|github|json] [PATH...]
                           diagnose and format-check the files (all when no PATH) with the project's servers
  fix [PATH...]            apply the project's servers' fixes and formatting to the files
  install                  install the servers the project and the user declare
  list                     show the declared servers
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	code, err := run(ctx, os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "rulebook:", err)
	}
	os.Exit(code)
}

func run(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2, nil
	}
	cmd, args := args[0], args[1:]
	if cmd == "lsp" {
		return 0, lsp.Serve(ctx, os.Stdin, os.Stdout, os.Stderr)
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	report := fs.String("report", "text", "report format: text, github or json (check)")
	if err := fs.Parse(args); err != nil {
		return 2, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return 2, err
	}
	table, err := decl.Table()
	if err != nil {
		return 2, err
	}
	root, ok := decl.FindRoot(cwd)
	var project *decl.Project
	if ok {
		if project, err = decl.LoadProject(root, table); err != nil {
			return 2, err
		}
	}

	switch cmd {
	case "list", "install":
		user, err := decl.LoadUser(decl.UserPath(), table)
		if err != nil {
			return 2, err
		}
		var all []decl.Server
		if project != nil {
			fmt.Printf("project %s\n", project.Root)
			for _, s := range project.Servers {
				fmt.Printf("  %-24s %s\n", s.Name, s.Version)
			}
			all = append(all, project.Servers...)
		}
		fmt.Printf("user %s\n", user.Path)
		for _, s := range user.Servers {
			fmt.Printf("  %-24s %s\n", s.Name, s.Version)
		}
		all = append(all, user.Servers...)
		if cmd == "install" {
			for i := range all {
				if _, err := install.Ensure(ctx, &all[i], os.Stderr); err != nil {
					return 1, err
				}
			}
		}
		return 0, nil
	case "check", "fix":
	default:
		fmt.Fprint(os.Stderr, usage)
		return 2, fmt.Errorf("unknown command %q", cmd)
	}

	if project == nil {
		return 2, fmt.Errorf("%s not found in %s or any parent directory", decl.ProjectFile, cwd)
	}
	var paths []string
	for _, p := range fs.Args() {
		abs := p
		if !filepath.IsAbs(p) {
			abs = filepath.Join(cwd, p)
		}
		rel, err := filepath.Rel(project.Root, abs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return 2, fmt.Errorf("%s is outside the project %s", p, project.Root)
		}
		paths = append(paths, filepath.ToSlash(rel))
	}
	files, err := check.Files(project, paths)
	if err != nil {
		return 2, err
	}
	log := io.Writer(os.Stderr)

	if cmd == "fix" {
		changed, err := check.Fix(ctx, project, files, log)
		for _, f := range changed {
			fmt.Println("fixed", f)
		}
		if err != nil {
			return 1, err
		}
		return 0, nil
	}
	res, err := check.Check(ctx, project, files, log)
	if err != nil {
		return 2, err
	}
	if err := check.Write(os.Stdout, *report, res); err != nil {
		return 2, err
	}
	if res.Failed > 0 {
		return 1, nil
	}
	return 0, nil
}
