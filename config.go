package main

import (
	"bytes"
	"crypto/sha256"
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

const configFile = ".gotia.json"

type projectConfig struct {
	Ignore  []string      `json:"ignore"`
	Inputs  []inputRule   `json:"inputs"`
	Prepare []prepareRule `json:"prepare"`
}

type inputRule struct {
	Path    string `json:"path"`
	Package string `json:"package"`
	Kind    string `json:"kind"`
}

type prepareRule struct {
	Package string   `json:"package"`
	Command []string `json:"command"`
}

func readConfig(root string) (projectConfig, error) {
	var config projectConfig
	data, err := os.ReadFile(filepath.Join(root, configFile))
	if errors.Is(err, os.ErrNotExist) {
		return config, nil
	}
	if err != nil {
		return config, err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&config); err != nil {
		return config, fmt.Errorf("%s: %w", configFile, err)
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return config, fmt.Errorf("%s: expected a single JSON object", configFile)
	}
	for _, rule := range config.Inputs {
		root, _ := strings.CutSuffix(rule.Path, "/**")
		if root == "." || !validConfigPath(root) || !validConfigPath(rule.Package) ||
			(rule.Kind != "build" && rule.Kind != "test") {
			return config, fmt.Errorf("%s: invalid input rule for %q: use a relative path, package directory and kind \"build\" or \"test\"", configFile, rule.Path)
		}
	}
	for _, rule := range config.Prepare {
		if !validConfigPath(rule.Package) || len(rule.Command) == 0 || strings.TrimSpace(rule.Command[0]) == "" {
			return config, fmt.Errorf("%s: invalid preparation for package %q: expected a package directory and command arguments", configFile, rule.Package)
		}
	}
	return config, nil
}

func validConfigPath(name string) bool {
	return name != "" && name == path.Clean(name) && !path.IsAbs(name) &&
		name != ".." && !strings.HasPrefix(name, "../") && !strings.ContainsAny(name, "\\:*?[]")
}

func (rule inputRule) matches(rel string, dir bool) bool {
	root, recursive := strings.CutSuffix(rule.Path, "/**")
	return rel == root || recursive && strings.HasPrefix(rel, root+"/") ||
		dir && (rel == "." || strings.HasPrefix(root, rel+"/"))
}

// preparations selects commands in configuration order. A Go test can need a
// generated input while compiling an imported package, including a test import.
func (m *module) preparations(selected func(*goPackage) bool) [][]string {
	var commands [][]string
	for _, rule := range m.config.Prepare {
		pkg := m.byDir[rule.Package]
		if pkg == nil {
			continue
		}
		for ip := range m.dependents(map[string]bool{pkg.ImportPath: true}) {
			if selected(m.byPath[ip]) {
				commands = append(commands, rule.Command)
				break
			}
		}
	}
	return commands
}

func (m *module) prepare(commands [][]string) error {
	for _, args := range commands {
		note("preparing test inputs: %s", strings.Join(quote(args), " "))
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = m.root
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("prepare test inputs with %q: %w", args[0], err)
		}
	}
	return nil
}

// Hold the lock through the tests so another run cannot rewrite their inputs.
func (m *module) lockPreparedInputs() (func(), error) {
	root, err := filepath.EvalSymlinks(m.root)
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("gotia-prepare-%x.lock", sha256.Sum256([]byte(root)))
	return lockAt(filepath.Join(os.TempDir(), name), true)
}
