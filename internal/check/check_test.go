package check

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/upnt/rulebook/internal/decl"
	"github.com/upnt/rulebook/internal/fakels"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakels.Env) == "1" {
		fakels.Main(os.Args[1:])
		return
	}
	os.Exit(m.Run())
}

func project(t *testing.T, rulebook string, files map[string]string) *decl.Project {
	t.Helper()
	t.Setenv(fakels.Env, "1")
	dir := t.TempDir()
	var table strings.Builder
	for _, mode := range []string{"linter", "cmdfixer", "formatter", "pusher"} {
		pattern := "*.txt"
		if mode == "cmdfixer" {
			pattern = "*.cmd"
		}
		fmt.Fprintf(&table, "[%s]\ncommand = [%q, %q]\nfiles = [%q]\n\n", mode, os.Args[0], mode, pattern)
	}
	os.WriteFile(filepath.Join(dir, "table.toml"), []byte(table.String()), 0o644)
	t.Setenv("RULEBOOK_TABLE", filepath.Join(dir, "table.toml"))
	root := filepath.Join(dir, "project")
	files["rulebook.toml"] = rulebook
	for name, content := range files {
		os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755)
		os.WriteFile(filepath.Join(root, name), []byte(content), 0o644)
	}
	tbl, err := decl.Table()
	if err != nil {
		t.Fatal(err)
	}
	p, err := decl.LoadProject(root, tbl)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCheckAndFix(t *testing.T) {
	p := project(t, `
[[server]]
name = "linter"
version = "1"

[[server]]
name = "cmdfixer"
version = "1"

[[server]]
name = "formatter"
version = "1"
`, map[string]string{"a.txt": "so  bad\n", "b.txt": "fine\n", "c.cmd": "bad\n", "d.md": "bad\n"})
	ctx := context.Background()
	files, err := Files(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(files, ",") != "a.txt,b.txt,c.cmd" {
		t.Fatalf("files = %v", files)
	}

	res, err := Check(ctx, p, files, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, pr := range res.Problems {
		got = append(got, fmt.Sprintf("%s:%d %s %s", pr.Path, pr.Line, pr.Server, pr.Code))
	}
	want := "a.txt:1 linter BAD,a.txt:0 rulebook format,c.cmd:1 cmdfixer BAD"
	if strings.Join(got, ",") != want || res.Failed != 3 || strings.Join(res.NoDiagnostics, ",") != "formatter" {
		t.Fatalf("problems = %v (failed %d), want %s", got, res.Failed, want)
	}

	changed, err := Fix(ctx, p, files, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(changed, ",") != "a.txt,c.cmd" {
		t.Fatalf("changed = %v", changed)
	}
	for name, want := range map[string]string{"a.txt": "so good\n", "c.cmd": "fixed\n", "d.md": "bad\n"} {
		if data, _ := os.ReadFile(filepath.Join(p.Root, name)); string(data) != want {
			t.Errorf("%s = %q, want %q", name, data, want)
		}
	}
	if res, err := Check(ctx, p, files, io.Discard); err != nil || res.Failed != 0 {
		t.Fatalf("after fix: %+v, %v", res, err)
	}
}

func TestServerWithoutPullGivesNoDiagnostics(t *testing.T) {
	p := project(t, `
[[server]]
name = "pusher"
version = "1"
`, map[string]string{"a.txt": "todo\n"})
	files, _ := Files(p, nil)
	res, err := Check(context.Background(), p, files, io.Discard)
	if err != nil || len(res.Problems) != 0 || strings.Join(res.NoDiagnostics, ",") != "pusher" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestFailOn(t *testing.T) {
	p := project(t, "fail_on = \"warning\"\n[[server]]\nname = \"linter\"\nversion = \"1\"\n", map[string]string{"a.txt": "ok\n"})
	if p.FailOn != 2 {
		t.Fatalf("fail_on = %d", p.FailOn)
	}
}
