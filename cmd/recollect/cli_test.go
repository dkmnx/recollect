package main

// audit: behavior - version, OpenCode setup, doctor, and the captured-on
// repair produce a usable installer and maintenance surface.
// audit: regression - the binary served stdio only, so a user had no way to
// discover, configure, or repair it, and a split store went unreported.
// audit: coverage gap - no test drove the CLI subcommands.
// audit: seam - run with injected directories and an in-process engine probe.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dkmnx/recollect/internal/bindings"
)

func TestVersionText(t *testing.T) {
	got := versionText("v0.1.0", "abc123", "2026-11-20")
	if !strings.Contains(got, "recollect v0.1.0") || !strings.Contains(got, "abc123") {
		t.Fatalf("version = %q", got)
	}
	if fallback := versionText("", "", ""); !strings.Contains(fallback, "devel") {
		t.Fatalf("fallback = %q", fallback)
	}
}

func TestOpenCodeConfig(t *testing.T) {
	raw, err := openCodeConfig("/repo/recollect", "/repo/adapters/opencode", "/home/u/.recollect")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Plugins []struct {
			Package string `json:"package"`
			Options struct {
				BinaryPath string `json:"binaryPath"`
				UserDir    string `json:"userDir"`
			} `json:"options"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Plugins) != 1 {
		t.Fatalf("plugins = %+v", cfg.Plugins)
	}
	entry := cfg.Plugins[0]
	if entry.Package != "file:///repo/adapters/opencode" {
		t.Fatalf("package = %q", entry.Package)
	}
	if entry.Options.BinaryPath != "/repo/recollect" || entry.Options.UserDir != "/home/u/.recollect" {
		t.Fatalf("options = %+v", entry.Options)
	}
}

func TestResolveAdapterDir(t *testing.T) {
	repo := t.TempDir()
	adapter := filepath.Join(repo, "adapters", "opencode")
	if err := os.MkdirAll(adapter, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(repo, "recollect")
	if got := resolveAdapterDir(exe, t.TempDir(), nil); got != adapter {
		t.Fatalf("adapter = %q, want %q", got, adapter)
	}
	if got := resolveAdapterDir(exe, t.TempDir(), map[string]string{"RECOLLECT_ADAPTER_DIR": adapter}); got != adapter {
		t.Fatalf("env adapter = %q", got)
	}
}

func TestWriteOpenCodeConfigCreatesJSON(t *testing.T) {
	dir := t.TempDir()
	path, err := writeOpenCodeConfig(dir, "/repo/recollect", "/repo/adapters/opencode", "/home/u/.recollect")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "adapters/opencode") {
		t.Fatalf("config = %s", raw)
	}
}

func TestWriteOpenCodeConfigRefusesJSONC(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "opencode.jsonc"), []byte("{ // comment\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := writeOpenCodeConfig(dir, "/repo/recollect", "/repo/adapters/opencode", "/home/u/.recollect"); err == nil {
		t.Fatal("jsonc config was overwritten")
	}
}

func TestRunResolve(t *testing.T) {
	dir := t.TempDir()
	var out, errOut strings.Builder
	if code := run([]string{"resolve", "--root", dir, "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut.String())
	}
	var got struct {
		ProjectRoot string `json:"projectRoot"`
		ProjectDir  string `json:"projectDir"`
		UserDir     string `json:"userDir"`
	}
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, out.String())
	}
	wantRoot, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProjectRoot != wantRoot {
		t.Fatalf("projectRoot = %q, want %q", got.ProjectRoot, wantRoot)
	}
	if wantDir := filepath.Join(got.UserDir, "projects", bindings.ProjectID(wantRoot)); got.ProjectDir != wantDir {
		t.Fatalf("projectDir = %q, want %q", got.ProjectDir, wantDir)
	}
	if code := run([]string{"resolve", "extra"}, &out, &errOut); code != 2 {
		t.Fatalf("positional arg exit = %d, want 2", code)
	}
}

func TestRunDoctor(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	var out, errOut strings.Builder
	if code := runDoctor(nil, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "engine ok") || !strings.Contains(out.String(), "search.backend: lexical") {
		t.Fatalf("doctor = %q", out.String())
	}

	custom := t.TempDir()
	if err := os.WriteFile(filepath.Join(custom, "config.json"), []byte(`{"search":{"backend":"sqlite"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var customOut, customErr strings.Builder
	if code := runDoctor([]string{"--user-dir", custom}, &customOut, &customErr); code != 0 {
		t.Fatalf("custom exit = %d, stderr = %q", code, customErr.String())
	}
	if !strings.Contains(customOut.String(), "search.backend: sqlite") {
		t.Fatalf("custom doctor = %q", customOut.String())
	}
}

func TestRunRepairPlansThenApplies(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	root := t.TempDir()
	resolved, err := bindings.Resolve(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(resolved.ProjectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	factPath := filepath.Join(resolved.ProjectDir, "old-fact.md")
	fact := "---\nname: old-fact\ndescription: old fact\ncapturedOn: 1970-01-01\nmetadata:\n  type: project\n  node_type: memory\n---\n\nbody\n"
	if err := os.WriteFile(factPath, []byte(fact), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errOut strings.Builder
	if code := runRepair([]string{"--root", root}, &out, &errOut); code != 0 {
		t.Fatalf("dry run exit = %d, stderr = %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "old-fact: 1970-01-01 ->") || !strings.Contains(out.String(), "would change") {
		t.Fatalf("dry run = %q", out.String())
	}
	if raw, err := os.ReadFile(factPath); err != nil || !strings.Contains(string(raw), "1970-01-01") {
		t.Fatalf("dry run changed the fact: %q (%v)", raw, err)
	}

	out.Reset()
	if code := runRepair([]string{"--root", root, "--apply"}, &out, &errOut); code != 0 {
		t.Fatalf("apply exit = %d, stderr = %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "repaired 1 of 1") {
		t.Fatalf("apply = %q", out.String())
	}
	raw, err := os.ReadFile(factPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "1970-01-01") {
		t.Fatalf("fact still carries the epoch date: %q", raw)
	}

	out.Reset()
	if code := runRepair([]string{"--root", root}, &out, &errOut); code != 0 {
		t.Fatalf("second run exit = %d", code)
	}
	if !strings.Contains(out.String(), "no facts need a captured-on repair") {
		t.Fatalf("second run = %q", out.String())
	}
}

// setUserRoot points the host user dir at a fresh temp base and returns the
// resolved memory root, so a test follows the platform's layout: LOCALAPPDATA
// on Windows, HOME elsewhere.
func setUserRoot(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("LOCALAPPDATA", base)
	return defaultUserDir()
}

func TestRunDoctorReportsSplitRoots(t *testing.T) {
	userDir := setUserRoot(t)
	root := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"key-a", "key-b"} {
		dir := filepath.Join(userDir, "projects", key)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		raw := fmt.Sprintf(`{"root":%q,"name":"workspace","slug":"workspace"}`, root)
		if err := os.WriteFile(filepath.Join(dir, "project.json"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var out, errOut strings.Builder
	if code := runDoctor(nil, &out, &errOut); code != 1 {
		t.Fatalf("exit = %d, want 1 for a split store (stderr %q)", code, errOut.String())
	}
	if !strings.Contains(out.String(), "split: "+root) {
		t.Fatalf("doctor output = %q", out.String())
	}
	if !strings.Contains(errOut.String(), "more than one store directory") {
		t.Fatalf("doctor stderr = %q", errOut.String())
	}
}

func TestRunRepairAllRepairsEveryStore(t *testing.T) {
	userDir := setUserRoot(t)
	projects := filepath.Join(userDir, "projects")
	roots := []string{filepath.Join(t.TempDir(), "one"), filepath.Join(t.TempDir(), "two")}
	fact := "---\nname: old-fact\ndescription: old fact\ncapturedOn: 1970-01-01\nmetadata:\n  type: project\n  node_type: memory\n---\n\nbody\n"
	dirs := make([]string, 0, len(roots))
	for i, root := range roots {
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(projects, fmt.Sprintf("key-%d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		raw := fmt.Sprintf(`{"root":%q,"name":"p","slug":"p"}`, root)
		if err := os.WriteFile(filepath.Join(dir, "project.json"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "old-fact.md"), []byte(fact), 0o644); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, dir)
	}

	var out, errOut strings.Builder
	if code := runRepair([]string{"--all"}, &out, &errOut); code != 0 {
		t.Fatalf("all dry run exit = %d, stderr = %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "2 facts in 2 project stores would change") {
		t.Fatalf("all dry run = %q", out.String())
	}
	for _, root := range roots {
		if !strings.Contains(out.String(), root) {
			t.Fatalf("output does not name %q: %q", root, out.String())
		}
	}
	for _, dir := range dirs {
		raw, err := os.ReadFile(filepath.Join(dir, "old-fact.md"))
		if err != nil || !strings.Contains(string(raw), "1970-01-01") {
			t.Fatalf("dry run changed %s: %q (%v)", dir, raw, err)
		}
	}

	out.Reset()
	if code := runRepair([]string{"--all", "--apply"}, &out, &errOut); code != 0 {
		t.Fatalf("all apply exit = %d, stderr = %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "repaired 2 facts in 2 project stores") {
		t.Fatalf("all apply = %q", out.String())
	}
	for _, dir := range dirs {
		raw, err := os.ReadFile(filepath.Join(dir, "old-fact.md"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "1970-01-01") {
			t.Fatalf("fact still carries the epoch date: %q", raw)
		}
	}

	out.Reset()
	if code := runRepair([]string{"--all", "--root", roots[0]}, &out, &errOut); code != 2 {
		t.Fatalf("exclusive flags exit = %d, want 2", code)
	}

	broken := filepath.Join(projects, "key-broken")
	if err := os.MkdirAll(broken, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "project.json"), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := runRepair([]string{"--all"}, &out, &errOut); code != 1 {
		t.Fatalf("corrupt meta exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "key-broken") {
		t.Fatalf("corrupt meta stderr = %q", errOut.String())
	}

	setUserRoot(t)
	out.Reset()
	errOut.Reset()
	if code := runRepair([]string{"--all"}, &out, &errOut); code != 0 {
		t.Fatalf("empty exit = %d", code)
	}
	if !strings.Contains(out.String(), "no project stores under") {
		t.Fatalf("empty output = %q", out.String())
	}
}

func TestRunRepairAllReportsFailedStoresAndContinues(t *testing.T) {
	projects := filepath.Join(setUserRoot(t), "projects")
	fact := "---\nname: old-fact\ndescription: old fact\ncapturedOn: 1970-01-01\nmetadata:\n  type: project\n  node_type: memory\n---\n\nbody\n"

	// A store whose repair state cannot be created fails after the lock.
	brokenDir := filepath.Join(projects, "key-a")
	if err := os.MkdirAll(filepath.Join(brokenDir, ".engine"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, "project.json"), []byte(fmt.Sprintf(`{"root":%q,"name":"a","slug":"a"}`, filepath.Join(t.TempDir(), "a"))), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, "old-fact.md"), []byte(fact), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, ".engine", "repair"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A store with no recorded root is reported, not skipped.
	rootlessDir := filepath.Join(projects, "key-c")
	if err := os.MkdirAll(rootlessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootlessDir, "project.json"), []byte(`{"root":""}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// A healthy store keeps the run going and is repaired.
	healthyDir := filepath.Join(projects, "key-b")
	if err := os.MkdirAll(healthyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	healthyRoot := filepath.Join(t.TempDir(), "b")
	if err := os.WriteFile(filepath.Join(healthyDir, "project.json"), []byte(fmt.Sprintf(`{"root":%q,"name":"b","slug":"b"}`, healthyRoot)), 0o644); err != nil {
		t.Fatal(err)
	}
	healthyFact := filepath.Join(healthyDir, "old-fact.md")
	if err := os.WriteFile(healthyFact, []byte(fact), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errOut strings.Builder
	if code := runRepair([]string{"--all", "--apply"}, &out, &errOut); code != 1 {
		t.Fatalf("exit = %d, want 1 (stderr %q)", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), brokenDir) || !strings.Contains(errOut.String(), rootlessDir) {
		t.Fatalf("stderr does not name both failures: %q", errOut.String())
	}
	if !strings.Contains(errOut.String(), "2 project stores could not be repaired") {
		t.Fatalf("stderr = %q", errOut.String())
	}
	if !strings.Contains(out.String(), "repaired 1 facts in 1 project stores") {
		t.Fatalf("stdout summary = %q", out.String())
	}
	raw, err := os.ReadFile(healthyFact)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "1970-01-01") {
		t.Fatalf("healthy store was not repaired: %q", raw)
	}
}

// audit: behavior - upgrade rejects malformed flags and tags with exit 2 before any network use.
// audit: regression - an empty or whitespace --version would have been treated as omitted.
// audit: coverage gap - the upgrade command had no flag validation or usage entry.
// audit: seam - run with the real flag set and an unroutable base URL.
func TestRunUpgradeRejectsInvalidUsage(t *testing.T) {
	t.Setenv("RECOLLECT_BASE_URL", "http://127.0.0.1:1")
	cases := [][]string{
		{"upgrade", "--bogus"},
		{"upgrade", "extra"},
		{"upgrade", "--version", "not-a-version"},
		{"upgrade", "--version", "v1.2"},
		{"upgrade", "--version", ""},
		{"upgrade", "--version", "   "},
		{"upgrade", "--check", "--force"},
	}
	for _, args := range cases {
		var out, errOut strings.Builder
		if code := run(args, &out, &errOut); code != 2 {
			t.Fatalf("%v exit = %d, want 2 (stderr %q)", args, code, errOut.String())
		}
		if !strings.Contains(errOut.String(), "usage: recollect upgrade") {
			t.Fatalf("%v stderr = %q", args, errOut.String())
		}
		if out.String() != "" {
			t.Fatalf("%v printed to stdout: %q", args, out.String())
		}
	}
}

// audit: behavior - usage lists the upgrade command and its flags.
// audit: regression - users would have no way to discover the command.
// audit: coverage gap - usage was not asserted after adding a subcommand.
// audit: seam - the usage writer.
func TestUsageMentionsUpgrade(t *testing.T) {
	var out strings.Builder
	usage(&out)
	text := out.String()
	for _, want := range []string{"upgrade", "--check", "--version TAG", "--force"} {
		if !strings.Contains(text, want) {
			t.Fatalf("usage does not mention %q:\n%s", want, text)
		}
	}
}

// audit: behavior - upgrade help prints the usage line and exits 0.
// audit: regression - -h would be reported as an invalid flag with exit 2.
// audit: coverage gap - the help path was not tested.
// audit: seam - run with the real flag set.
func TestRunUpgradeHelp(t *testing.T) {
	var out, errOut strings.Builder
	if code := run([]string{"upgrade", "-h"}, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "usage: recollect upgrade") {
		t.Fatalf("stdout = %q", out.String())
	}
}
