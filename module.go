package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

type goPackage struct {
	Dir, ImportPath, Name                       string
	GoFiles, CgoFiles, IgnoredGoFiles           []string
	TestGoFiles, XTestGoFiles                   []string
	EmbedFiles, TestEmbedFiles, XTestEmbedFiles []string
	Imports, TestImports, XTestImports          []string
	Error                                       *struct{ Err string }

	rel string // module-relative directory, slash-separated ("." for the root)
}

// module is the Go module gotia works on. Paths it hands around are relative
// to root and slash-separated, so a map recorded in one checkout applies to
// another.
type module struct {
	root, path string
	packages   []*goPackage
	byPath     map[string]*goPackage
	byDir      map[string]*goPackage // by rel
	config     projectConfig
}

// loadModule lists the module's packages as a build with buildFlags (such as
// -tags) sees them.
func loadModule(dir string, buildFlags []string) (*module, error) {
	gomod, err := output(dir, "go", "env", "GOMOD")
	if err != nil {
		return nil, err
	}
	if gomod == "" || gomod == os.DevNull {
		return nil, errors.New("not inside a Go module")
	}
	m := &module{root: filepath.Dir(gomod), byPath: map[string]*goPackage{}, byDir: map[string]*goPackage{}}
	if m.config, err = readConfig(m.root); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(gomod)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			m.path = strings.Trim(strings.TrimSpace(rest), `"`)
			break
		}
	}
	args := []string{"list", "-json"}
	if len(m.config.Prepare) > 0 {
		// Generated embed files may be absent until the selected preparation runs.
		args = append(args, "-e")
	}
	cmd := exec.Command("go", append(append(args, buildFlags...), "./...")...)
	cmd.Dir = m.root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %v\n%s", err, stderr.String())
	}
	decoder := json.NewDecoder(bytes.NewReader(out))
	for {
		pkg := &goPackage{}
		if err := decoder.Decode(pkg); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(m.root, pkg.Dir)
		if err != nil {
			return nil, err
		}
		pkg.rel = filepath.ToSlash(rel)
		if pkg.Error != nil {
			prepared := false
			for _, rule := range m.config.Prepare {
				prepared = prepared || rule.Package == pkg.rel
			}
			if !prepared || !strings.HasPrefix(pkg.Error.Err, "pattern ") ||
				!strings.HasSuffix(pkg.Error.Err, ": no matching files found") {
				return nil, fmt.Errorf("go list: %s: %s", pkg.ImportPath, pkg.Error.Err)
			}
		}
		m.packages = append(m.packages, pkg)
		m.byPath[pkg.ImportPath] = pkg
		m.byDir[pkg.rel] = pkg
	}
	return m, nil
}

// short names a package for people and agents: its path inside the module.
func (m *module) short(importPath string) string {
	if pkg := m.byPath[importPath]; pkg != nil && pkg.rel != "." {
		return pkg.rel
	}
	return importPath
}

// buildEnvKeys are the go env settings that decide what a test binary
// contains; a coverage map applies only where they are the same.
var buildEnvKeys = []string{"GOOS", "GOARCH", "GOVERSION", "GOFLAGS", "CGO_ENABLED", "GOEXPERIMENT"}

func (m *module) buildEnv() (map[string]string, error) {
	out, err := output(m.root, "go", append([]string{"env", "-json"}, buildEnvKeys...)...)
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	return env, json.Unmarshal([]byte(out), &env)
}

// changedFiles lists module-relative files that differ from base, including
// untracked ones. It also lists the changed files of what the build reads
// outside the module (see outside) as "../" paths, and returns as unseen
// those outside the repository, whose changes git cannot show.
func (m *module) changedFiles(base string) (files, unseen []string, err error) {
	list := func(modDir string, args ...string) error {
		out, err := output(m.root, "git", args...)
		if err != nil {
			return fmt.Errorf("read changes (or pass paths): %w", err)
		}
		for _, name := range strings.Split(out, "\x00") {
			if name == "" {
				continue
			}
			if modDir != "" { // name is repository-relative
				rel, err := filepath.Rel(filepath.FromSlash(modDir), filepath.FromSlash(name))
				if err != nil {
					return err
				}
				name = filepath.ToSlash(rel)
			}
			files = append(files, name)
		}
		return nil
	}
	if err := list("", "diff", "--name-only", "--no-renames", "--relative", "-z", base); err != nil {
		return nil, nil, err
	}
	if err := list("", "ls-files", "--others", "--exclude-standard", "-z"); err != nil {
		return nil, nil, err
	}
	outside, err := m.outside()
	if err != nil || len(outside) == 0 {
		return files, nil, err
	}
	prefix, err := output(m.root, "git", "rev-parse", "--show-prefix")
	if err != nil {
		return nil, nil, err
	}
	modDir := path.Clean("./" + prefix)
	for _, rel := range outside {
		top := path.Join(modDir, rel)
		if top == ".." || strings.HasPrefix(top, "../") {
			unseen = append(unseen, rel)
			continue
		}
		if err := list(modDir, "diff", "--name-only", "--no-renames", "-z", base, "--", ":(top)"+top); err != nil {
			return nil, nil, err
		}
		if err := list(modDir, "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--", ":(top)"+top); err != nil {
			return nil, nil, err
		}
	}
	return files, unseen, nil
}

// outside lists, as module-relative "../" paths, what the module's build
// reads outside its directory: the go.work file in use and its modules, and
// the directories of local replace directives.
func (m *module) outside() ([]string, error) {
	type replaces struct {
		Replace []struct {
			New struct{ Path, Version string }
		}
	}
	root := realPath(m.root)
	var paths []string
	add := func(dir, p string) {
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		rel, err := filepath.Rel(root, realPath(p))
		if err != nil {
			rel = ".." // another volume
		}
		if rel = filepath.ToSlash(rel); rel == ".." || strings.HasPrefix(rel, "../") {
			paths = append(paths, rel)
		}
	}
	addReplaces := func(dir string, args ...string) error {
		out, err := output(m.root, "go", args...)
		if err != nil {
			return err
		}
		var r replaces
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			return err
		}
		for _, rep := range r.Replace {
			if rep.New.Version == "" { // a directory, not a module version
				add(dir, rep.New.Path)
			}
		}
		return nil
	}
	if err := addReplaces(m.root, "mod", "edit", "-json"); err != nil {
		return nil, err
	}
	work, err := output(m.root, "go", "env", "GOWORK")
	if err != nil || work == "" || work == "off" {
		return paths, err
	}
	dir := filepath.Dir(work)
	add(dir, work)
	add(dir, work+".sum")
	out, err := output(m.root, "go", "work", "edit", "-json", work)
	if err != nil {
		return nil, err
	}
	var w struct{ Use []struct{ DiskPath string } }
	if err := json.Unmarshal([]byte(out), &w); err != nil {
		return nil, err
	}
	for _, u := range w.Use {
		add(dir, u.DiskPath)
	}
	return paths, addReplaces(dir, "work", "edit", "-json", work)
}

// realPath resolves symbolic links in p, or in its directory when p does
// not exist, so paths from git and the go command compare.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if r, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(r, filepath.Base(p))
	}
	return p
}

// fileAt reads a module-relative file at a commit; nil when it did not exist.
func (m *module) fileAt(commit, rel string) []byte {
	cmd := exec.Command("git", "show", commit+":./"+rel)
	cmd.Dir = m.root
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return out
}

// relPath turns a path given on the command line into a module-relative one.
func (m *module) relPath(name string) (string, bool) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(m.root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// dependents returns roots, every package that imports one of them directly or
// transitively, and every package whose tests import one of those.
func (m *module) dependents(roots map[string]bool) map[string]bool {
	prod := map[string]bool{}
	for r := range roots {
		prod[r] = true
	}
	for changed := true; changed; {
		changed = false
		for _, pkg := range m.packages {
			if prod[pkg.ImportPath] {
				continue
			}
			for _, dep := range pkg.Imports {
				if prod[dep] {
					prod[pkg.ImportPath], changed = true, true
					break
				}
			}
		}
	}
	out := map[string]bool{}
	for p := range prod {
		out[p] = true
	}
	for _, pkg := range m.packages {
		for _, dep := range append(append([]string(nil), pkg.TestImports...), pkg.XTestImports...) {
			if prod[dep] {
				out[pkg.ImportPath] = true
			}
		}
	}
	return out
}

// owner finds the package directory a non-Go file belongs to through an
// embed pattern or a testdata directory.
func (m *module) owner(rel string) (pkg *goPackage, embedded, testOnly bool) {
	for _, p := range m.packages {
		for _, f := range p.EmbedFiles {
			if path.Join(p.rel, f) == rel {
				return p, true, false
			}
		}
		for _, f := range append(append([]string(nil), p.TestEmbedFiles...), p.XTestEmbedFiles...) {
			if path.Join(p.rel, f) == rel {
				return p, true, true
			}
		}
	}
	if p := m.testdataOwner(rel, false); p != nil {
		return p, false, true
	}
	return nil, false, false
}

// testdataOwner finds the package that owns a file inside a testdata
// directory, or (when includeSelf is true) a testdata directory itself.
func (m *module) testdataOwner(rel string, includeSelf bool) *goPackage {
	parts := strings.Split(rel, "/")
	start := len(parts) - 2
	if includeSelf {
		start = len(parts) - 1
	}
	for i := start; i >= 0; i-- {
		if parts[i] == "testdata" {
			if p := m.byDir[path.Join(append([]string{"."}, parts[:i]...)...)]; p != nil {
				return p
			}
		}
	}
	return nil
}

// readLines reads a small text file into lines; missing files read as none.
func readLines(name string) []string {
	f, err := os.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	var lines []string
	s := bufio.NewScanner(f)
	for s.Scan() {
		lines = append(lines, s.Text())
	}
	return lines
}
