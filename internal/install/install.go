// Package install installs a declared version of a language server into rulebook's cache, one
// directory per server and version, and tells where its executables are.
package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/upnt/rulebook/internal/decl"
)

// Dir is the cache directory: $RULEBOOK_CACHE, or rulebook in the user's cache directory.
func Dir() (string, error) {
	if d := os.Getenv("RULEBOOK_CACHE"); d != "" {
		return d, nil
	}
	d, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "rulebook"), nil
}

var mu sync.Mutex // installs one server at a time within this process

// Ensure installs the server's version unless it is already installed, and returns the directory
// that holds its executables. Progress is written to log.
func Ensure(ctx context.Context, s *decl.Server, log io.Writer) (string, error) {
	if s.Spec.Install == (decl.Install{}) {
		// The table gives no installation method: the environment provides the server (in PATH).
		return "", nil
	}
	cache, err := Dir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "servers", s.Name, s.Version)
	bin := binDir(s.Spec.Install, dir)
	marker := filepath.Join(dir, ".installed")

	mu.Lock()
	defer mu.Unlock()
	if _, err := os.Stat(marker); err == nil {
		return bin, nil
	}
	// A directory without the marker is an interrupted installation: start over.
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	fmt.Fprintf(log, "rulebook: installing %s %s into %s\n", s.Name, s.Version, dir)
	in := s.Spec.Install
	switch {
	case in.Pypi != "":
		python, err := firstProgram("python3", "python")
		if err != nil {
			return "", fmt.Errorf("installing %s from PyPI: %w", s.Name, err)
		}
		if err := run(ctx, log, "", nil, python, "-m", "venv", dir); err != nil {
			return "", err
		}
		pip := filepath.Join(bin, "pip")
		if err := run(ctx, log, "", nil, pip, "install", "--disable-pip-version-check", "--quiet", in.Pypi+"=="+s.Version); err != nil {
			return "", err
		}
	case in.Npm != "":
		if err := run(ctx, log, "", nil, "npm", "install", "--prefix", dir, "--no-audit", "--no-fund", "--loglevel=error", in.Npm+"@"+s.Version); err != nil {
			return "", err
		}
	case in.Go != "":
		version := s.Version
		if !strings.HasPrefix(version, "v") {
			version = "v" + version
		}
		env := []string{"GOBIN=" + bin}
		if err := run(ctx, log, "", env, "go", "install", in.Go+"@"+version); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("server %q has no installation method", s.Name)
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		return "", err
	}
	return bin, nil
}

func binDir(in decl.Install, dir string) string {
	switch {
	case in.Npm != "":
		return filepath.Join(dir, "node_modules", ".bin")
	case in.Pypi != "" && runtime.GOOS == "windows":
		return filepath.Join(dir, "Scripts")
	default:
		return filepath.Join(dir, "bin")
	}
}

func firstProgram(names ...string) (string, error) {
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("none of %s is installed", strings.Join(names, ", "))
}

func run(ctx context.Context, log io.Writer, dir string, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("%s is needed to install this server but is not installed", name)
		}
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}
