package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"github.com/dkmnx/recollect/internal/bindings"
	"github.com/dkmnx/recollect/internal/config"
	"github.com/dkmnx/recollect/internal/engine"
	"github.com/dkmnx/recollect/internal/jobs"
	"github.com/dkmnx/recollect/internal/mcp"
	"github.com/dkmnx/recollect/internal/oslock"
	"github.com/dkmnx/recollect/internal/rpc"
	"github.com/dkmnx/recollect/internal/upgrade"
	"github.com/dkmnx/recollect/memory"
)

// injected by GoReleaser.
var (
	version string
	commit  string
	date    string
)

func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "devel"
}

func versionText(v, c, d string) string {
	if v == "" {
		v = "devel"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "recollect %s", v)
	if c != "" {
		fmt.Fprintf(&b, "\ncommit: %s", c)
	}
	if d != "" {
		fmt.Fprintf(&b, "\nbuilt: %s", d)
	}
	return b.String()
}

func fileURL(path string) string {
	slashed := filepath.ToSlash(path)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return "file://" + slashed
}

func openCodeConfig(exePath, adapterDir, userDir string) ([]byte, error) {
	config := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"plugins": []any{map[string]any{
			"package": fileURL(adapterDir),
			"options": map[string]any{
				"binaryPath":       exePath,
				"userDir":          userDir,
				"generationPolicy": "host",
			},
		}},
	}
	return json.MarshalIndent(config, "", "  ")
}

func resolveAdapterDir(exePath, cwd string, env map[string]string) string {
	if dir := strings.TrimSpace(env["RECOLLECT_ADAPTER_DIR"]); dir != "" && isDir(dir) {
		return dir
	}
	for _, candidate := range []string{
		filepath.Join(filepath.Dir(exePath), "adapters", "opencode"),
		filepath.Join(cwd, "adapters", "opencode"),
	} {
		if isDir(candidate) {
			return candidate
		}
	}
	return ""
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func defaultUserDir() string {
	return bindings.DefaultUserDir(runtime.GOOS, os.LookupEnv)
}

func openCodeConfigDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "opencode"), nil
}

// writeOpenCodeConfig writes a plain JSON config. A jsonc file is never
// rewritten because a JSON encoder would drop its comments.
func writeOpenCodeConfig(dir, exePath, adapterDir, userDir string) (string, error) {
	jsonc := filepath.Join(dir, "opencode.jsonc")
	if _, err := os.Lstat(jsonc); err == nil {
		return "", fmt.Errorf("%s exists; add the printed block by hand", jsonc)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "opencode.json")
	config := map[string]any{"$schema": "https://opencode.ai/config.json"}
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &config); err != nil {
			return "", fmt.Errorf("parse %s: %w", path, err)
		}
	}
	entry := map[string]any{
		"package": fileURL(adapterDir),
		"options": map[string]any{
			"binaryPath":       exePath,
			"userDir":          userDir,
			"generationPolicy": "host",
		},
	}
	var plugins []any
	if existing, ok := config["plugins"]; ok {
		list, isList := existing.([]any)
		if !isList {
			return "", errors.New("plugins in " + path + " is not an array")
		}
		plugins = list
	}
	replaced := false
	for i, item := range plugins {
		if existing, ok := item.(map[string]any); ok && existing["package"] == entry["package"] {
			plugins[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		plugins = append(plugins, entry)
	}
	config["plugins"] = plugins
	raw, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return "", err
	}
	return path, os.WriteFile(path, append(raw, '\n'), 0o600)
}

// repairTarget is one store the repair command inspects.
type repairTarget struct {
	ProjectDir string
	Meta       memory.ProjectMeta
}

// repairTargets resolves either one project from root or every written
// project store under the user dir. The second result names directories that
// could not be read, so the caller reports them instead of skipping them.
func repairTargets(all bool, root, userDir string) ([]repairTarget, []string, string, error) {
	if !all {
		resolved, err := bindings.Resolve(root, userDir)
		if err != nil {
			return nil, nil, "", err
		}
		return []repairTarget{{
			ProjectDir: resolved.ProjectDir,
			Meta:       memory.ProjectMetaFor(resolved.ProjectRoot),
		}}, nil, resolved.UserDir, nil
	}
	dir := strings.TrimSpace(userDir)
	if dir == "" {
		dir = defaultUserDir()
	}
	projects := filepath.Join(dir, "projects")
	entries, err := os.ReadDir(projects)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, dir, nil
	}
	if err != nil {
		return nil, nil, dir, err
	}
	var targets []repairTarget
	var failures []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		projectDir := filepath.Join(projects, entry.Name())
		meta, ok, readErr := memory.ReadProjectMetaFile(projectDir)
		if readErr != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", projectDir, readErr))
			continue
		}
		if !ok {
			continue
		}
		if meta.Root == "" {
			failures = append(failures, projectDir+": project.json records no root")
			continue
		}
		targets = append(targets, repairTarget{ProjectDir: projectDir, Meta: meta})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].ProjectDir < targets[j].ProjectDir })
	sort.Strings(failures)
	return targets, failures, dir, nil
}

// repairStore plans one store and applies the plan when asked.
func repairStore(target repairTarget, userDir string, apply bool) ([]memory.ObservationRepair, int, error) {
	store := memory.NewStore(memory.Options{
		ProjectDir:    target.ProjectDir,
		UserDir:       userDir,
		Meta:          target.Meta,
		SkipMigration: true,
	})
	plan, err := store.PlanObservationRepairs()
	if err != nil || !apply || len(plan) == 0 {
		return plan, 0, err
	}
	applied, err := store.ApplyObservationRepairs(plan)
	return plan, applied, err
}

func runRepair(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("repair", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "", "project directory to repair (default: current directory)")
	userDir := fs.String("user-dir", "", "user dir holding projects (default: host default)")
	apply := fs.Bool("apply", false, "write the repairs; without it the plan is only listed")
	all := fs.Bool("all", false, "repair every project store under the user dir")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || (*all && *root != "") {
		fmt.Fprintln(stderr, "usage: recollect repair [--root DIR | --all] [--user-dir DIR] [--apply]")
		return 2
	}
	targets, targetFailures, resolvedUserDir, err := repairTargets(*all, *root, *userDir)
	if err != nil {
		fmt.Fprintln(stderr, "recollect:", err)
		return 1
	}
	if *all {
		if len(targets) == 0 && len(targetFailures) == 0 {
			fmt.Fprintf(stdout, "no project stores under %s\n", filepath.Join(resolvedUserDir, "projects"))
			return 0
		}
		fmt.Fprintf(stdout, "project stores under %s\n", filepath.Join(resolvedUserDir, "projects"))
	}
	failures := len(targetFailures)
	for _, message := range targetFailures {
		fmt.Fprintf(stderr, "recollect: %s\n", message)
	}

	planned, applied, repairedStores := 0, 0, 0
	for _, target := range targets {
		release := func() {}
		if *apply {
			var lockErr error
			release, lockErr = oslock.Lock(engine.ProjectLockPath(target.ProjectDir), 10*time.Second)
			if lockErr != nil {
				fmt.Fprintf(stderr, "recollect: %s: %v\n", target.ProjectDir, lockErr)
				failures++
				continue
			}
		}
		plan, appliedCount, repairErr := repairStore(target, resolvedUserDir, *apply)
		release()
		if len(plan) > 0 {
			planned += len(plan)
			applied += appliedCount
			if appliedCount > 0 || !*apply {
				repairedStores++
			}
		}
		if repairErr != nil {
			fmt.Fprintf(stderr, "recollect: %s: %v\n", target.ProjectDir, repairErr)
			if !*all && appliedCount > 0 {
				fmt.Fprintf(stdout, "repaired %d of %d planned facts before the error; originals are under .engine/repair\n", appliedCount, len(plan))
			}
			failures++
			continue
		}
		if len(plan) == 0 {
			if *all {
				fmt.Fprintf(stdout, "%s: no facts need a captured-on repair\n", target.Meta.Root)
			}
			continue
		}
		if *all {
			fmt.Fprintf(stdout, "\n%s\n", target.Meta.Root)
		}
		for _, repair := range plan {
			label := repair.Key
			if label == "" {
				label = repair.Path
			}
			prefix := ""
			if *all {
				prefix = "  "
			}
			fmt.Fprintf(stdout, "%s%s: %s -> %s (%s)\n", prefix, label, repair.Old, repair.New, repair.Source)
		}
		if *all {
			if *apply {
				fmt.Fprintf(stdout, "  repaired %d of %d planned facts\n", appliedCount, len(plan))
			} else {
				fmt.Fprintf(stdout, "  %d facts would change\n", len(plan))
			}
		}
	}
	if !*all {
		switch {
		case failures > 0:
			// The failure line above already explains the store.
		case planned == 0:
			fmt.Fprintln(stdout, "no facts need a captured-on repair")
		case !*apply:
			fmt.Fprintf(stdout, "%d facts would change; pass --apply to write them\n", planned)
		default:
			fmt.Fprintf(stdout, "repaired %d of %d planned facts; originals are under .engine/repair\n", applied, planned)
		}
	} else {
		if *apply {
			fmt.Fprintf(stdout, "repaired %d facts in %d project stores; originals are under .engine/repair\n", applied, repairedStores)
		} else {
			fmt.Fprintf(stdout, "%d facts in %d project stores would change; pass --apply to write them\n", planned, repairedStores)
		}
	}
	if failures == 1 {
		fmt.Fprintln(stderr, "recollect: 1 project store could not be repaired")
	} else if failures > 1 {
		fmt.Fprintf(stderr, "recollect: %d project stores could not be repaired\n", failures)
	}
	if failures > 0 {
		return 1
	}
	return 0
}

const upgradeUsage = "usage: recollect upgrade [--check] [--version TAG] [--force]"

func runUpgrade(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	check := fs.Bool("check", false, "report whether a newer release is available")
	versionFlag := fs.String("version", "", "release tag to install (default: latest)")
	force := fs.Bool("force", false, "reinstall the current version, replace an unknown build, or downgrade to the latest release")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(stdout, upgradeUsage)
			return 0
		}
		fmt.Fprintln(stderr, upgradeUsage)
		return 2
	}
	if fs.NArg() != 0 || (*check && *force) {
		fmt.Fprintln(stderr, upgradeUsage)
		return 2
	}
	pinned := ""
	explicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "version" {
			explicit = true
		}
	})
	if explicit {
		if strings.TrimSpace(*versionFlag) == "" {
			fmt.Fprintln(stderr, upgradeUsage)
			return 2
		}
		if _, err := upgrade.ParseTag(*versionFlag); err != nil {
			fmt.Fprintf(stderr, "recollect: %v\n", err)
			fmt.Fprintln(stderr, upgradeUsage)
			return 2
		}
		pinned = *versionFlag
	}
	result, err := upgrade.Run(upgrade.Options{
		CurrentVersion: buildVersion(),
		GOOS:           runtime.GOOS,
		GOARCH:         runtime.GOARCH,
		BaseURL:        os.Getenv("RECOLLECT_BASE_URL"),
		Check:          *check,
		Version:        pinned,
		Force:          *force,
	})
	if err != nil {
		fmt.Fprintln(stderr, "recollect:", err)
		return 1
	}
	fmt.Fprintln(stdout, upgradeMessage(result))
	return 0
}

func upgradeMessage(result upgrade.Result) string {
	switch result.Outcome {
	case upgrade.UpToDate:
		return fmt.Sprintf("recollect %s is up to date", result.Current)
	case upgrade.Upgraded:
		return fmt.Sprintf("upgraded recollect %s -> %s (%s)", result.Current, result.Target, result.Path)
	case upgrade.Downgraded:
		return fmt.Sprintf("downgraded recollect %s -> %s (%s)", result.Current, result.Target, result.Path)
	case upgrade.Reinstalled:
		return fmt.Sprintf("reinstalled recollect %s (%s)", result.Current, result.Path)
	case upgrade.Replaced:
		return fmt.Sprintf("replaced recollect %s with %s (%s)", result.Current, result.Target, result.Path)
	case upgrade.CheckNewer:
		return fmt.Sprintf("recollect %s is available (running %s)", result.Target, result.Current)
	case upgrade.CheckUpToDate:
		return fmt.Sprintf("recollect %s is up to date (latest %s)", result.Current, result.Target)
	case upgrade.CheckUnknownLatest:
		return fmt.Sprintf("recollect %s; latest release is %s", result.Current, result.Target)
	case upgrade.CheckPinnedDiffers:
		return fmt.Sprintf("target %s differs from running %s", result.Target, result.Current)
	case upgrade.CheckPinnedMatch:
		return fmt.Sprintf("recollect %s matches target %s", result.Current, result.Target)
	case upgrade.CheckPinnedUnknown:
		return fmt.Sprintf("recollect %s; target %s", result.Current, result.Target)
	default:
		return fmt.Sprintf("recollect %s", result.Current)
	}
}

func runSetup(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "opencode" {
		fmt.Fprintln(stderr, "usage: recollect setup opencode [--write] [--adapter DIR]")
		return 2
	}
	fs := flag.NewFlagSet("setup opencode", flag.ContinueOnError)
	fs.SetOutput(stderr)
	write := fs.Bool("write", false, "merge the plugin entry into the global OpenCode config")
	adapter := fs.String("adapter", "", "path to adapters/opencode")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, "recollect:", err)
		return 1
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	cwd, _ := os.Getwd()
	adapterDir := strings.TrimSpace(*adapter)
	if adapterDir == "" {
		env := map[string]string{"RECOLLECT_ADAPTER_DIR": os.Getenv("RECOLLECT_ADAPTER_DIR")}
		adapterDir = resolveAdapterDir(exe, cwd, env)
	}
	if adapterDir == "" {
		fmt.Fprintln(stderr, "recollect: cannot find adapters/opencode; pass --adapter DIR")
		return 1
	}
	userDir := defaultUserDir()
	block, err := openCodeConfig(exe, adapterDir, userDir)
	if err != nil {
		fmt.Fprintln(stderr, "recollect:", err)
		return 1
	}
	if *write {
		dir, err := openCodeConfigDir()
		if err != nil {
			fmt.Fprintln(stderr, "recollect:", err)
			return 1
		}
		path, err := writeOpenCodeConfig(dir, exe, adapterDir, userDir)
		if err != nil {
			fmt.Fprintln(stderr, "recollect:", err)
			fmt.Fprintf(stderr, "Add this block by hand:\n\n%s\n", block)
			return 1
		}
		fmt.Fprintf(stdout, "Wrote %s\n\n", path)
	} else {
		fmt.Fprintf(stdout, "Add this to your OpenCode config:\n\n%s\n\n", block)
	}
	fmt.Fprintln(stdout, "Restart OpenCode, then run /recollect-status.")
	return 0
}

func runResolve(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("resolve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "", "project directory to resolve (default: current directory)")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: recollect resolve [--root DIR] [--json]")
		return 2
	}
	resolved, err := bindings.Resolve(*root, "")
	if err != nil {
		fmt.Fprintln(stderr, "recollect:", err)
		return 1
	}
	if *asJSON {
		raw, err := json.MarshalIndent(resolved, "", "  ")
		if err != nil {
			fmt.Fprintln(stderr, "recollect:", err)
			return 1
		}
		fmt.Fprintln(stdout, string(raw))
		return 0
	}
	fmt.Fprintf(stdout, "projectRoot: %s\nprojectDir: %s\nuserDir: %s\n",
		resolved.ProjectRoot, resolved.ProjectDir, resolved.UserDir)
	return 0
}

func runMCP(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	project := fs.String("project", "", "project directory (default: current directory)")
	harness := fs.String("harness", "mcp", "harness identifier")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: recollect mcp [--project DIR] [--harness NAME]")
		return 2
	}
	opts := mcp.Options{
		ProjectHint:  *project,
		ProjectFixed: strings.TrimSpace(*project) != "",
		Harness:      *harness,
		Version:      buildVersion(),
		Open: func(dir string) (mcp.Opened, error) {
			resolved, err := bindings.Resolve(dir, "")
			if err != nil {
				return mcp.Opened{}, err
			}
			cfg, err := config.LoadUserDir(resolved.UserDir)
			if err != nil {
				return mcp.Opened{}, err
			}
			deps, err := openDeps(rpc.Bindings{
				ProjectDir:   resolved.ProjectDir,
				ProjectRoot:  resolved.ProjectRoot,
				UserDir:      resolved.UserDir,
				HarnessID:    *harness,
				Capabilities: []string{"generation", "events", "context"},
				Protocol:     rpc.Protocol{Major: 1},
			}, cfg, stderr)
			if err != nil {
				return mcp.Opened{}, err
			}
			generator, err := buildGenerator(cfg.Generation, stderr)
			if err != nil {
				deps.Store.Close()
				return mcp.Opened{}, err
			}
			if configured := time.Duration(cfg.Generation.TimeoutSeconds) * time.Second; configured > jobs.MaxGenerationTimeout {
				fmt.Fprintf(stderr, "recollect: generation timeout capped at %s to stay within the job lease\n", jobs.MaxGenerationTimeout)
			}
			return mcp.Opened{
				Deps: deps, Root: resolved.ProjectRoot, Generate: generator,
				Timeout: time.Duration(cfg.Generation.TimeoutSeconds) * time.Second,
			}, nil
		},
		Start: func(opened mcp.Opened) func() {
			ctx, cancel := context.WithCancel(context.Background())
			runner := &jobs.Runner{
				Queue: opened.Deps.Jobs, Harness: *harness, Generation: opened.Generate != nil,
				Timeout: opened.Timeout, Generate: opened.Generate,
				Log: func(err error) { fmt.Fprintln(stderr, "recollect:", err) },
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				runner.Run(ctx)
			}()
			return func() {
				cancel()
				<-done
			}
		},
	}
	if err := mcp.Serve(os.Stdin, stdout, opts); err != nil {
		fmt.Fprintln(stderr, "recollect:", err)
		return 1
	}
	return 0
}

func runDoctor(args []string, out, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	userDir := fs.String("user-dir", "", "user dir holding config.json (default: host default)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: recollect doctor [--user-dir DIR]")
		return 2
	}
	dir := strings.TrimSpace(*userDir)
	if dir == "" {
		dir = defaultUserDir()
	}
	if err := doctor(dir, out); err != nil {
		fmt.Fprintln(stderr, "recollect:", err)
		return 1
	}
	return 0
}

func doctor(userDir string, out io.Writer) error {
	cfg, err := config.LoadUserDir(userDir)
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp("", "recollect-doctor-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	projectDir := filepath.Join(root, "project")
	probeUser := filepath.Join(root, "user")
	for _, dir := range []string{projectDir, probeUser} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	meta := memory.ProjectMetaFor(projectDir)
	store := memory.NewStore(memory.Options{ProjectDir: projectDir, UserDir: probeUser, Meta: meta})
	defer store.Close()
	if _, err := store.EnsureProject(meta); err != nil {
		return err
	}
	if _, err := store.AppendFact(memory.Fact{
		Name: "doctor-probe", Description: "doctor probe", Type: memory.FactTypeProject,
		Body: "engine probe",
	}); err != nil {
		return err
	}
	matches, err := store.SearchFacts("doctor", "", 5)
	if err != nil {
		return err
	}
	if len(matches) == 0 {
		return errors.New("search returned no probe fact")
	}
	fmt.Fprintf(out, "engine ok\nversion: %s\n", buildVersion())
	fmt.Fprintf(out, "config: %s\n", filepath.Join(userDir, "config.json"))
	for _, line := range cfg.Summary(os.Getenv) {
		fmt.Fprintf(out, "  %s\n", line)
	}
	splits, unreadable, err := memory.FindProjectSplits(filepath.Join(userDir, "projects"))
	if err != nil {
		return err
	}
	for _, dir := range unreadable {
		fmt.Fprintf(out, "unreadable project.json: %s\n", dir)
	}
	for _, split := range splits {
		fmt.Fprintf(out, "split: %s\n", split.Root)
		for _, dir := range split.Dirs {
			fmt.Fprintf(out, "  %s\n", dir)
		}
	}
	switch len(unreadable) {
	case 0:
	case 1:
		return errors.New("1 project directory has an unreadable project.json")
	default:
		return fmt.Errorf("%d project directories have an unreadable project.json", len(unreadable))
	}
	switch len(splits) {
	case 0:
	case 1:
		return errors.New("1 project root has more than one store directory")
	default:
		return fmt.Errorf("%d project roots have more than one store directory", len(splits))
	}
	return nil
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage: recollect [command]

With no command, recollect serves the JSON-RPC engine on stdin and stdout.

Commands:
  version              print the engine version
  doctor               run an in-process engine probe and check for split roots
  repair               re-date facts whose captured-on came from an unset clock
  resolve              print the canonical project and user roots
  mcp                  serve the Model Context Protocol on stdin and stdout
  setup opencode       print or write the OpenCode plugin entry
  upgrade              replace the binary with a published release

MCP flags:
  --project DIR        project directory (default: current directory)
  --harness NAME       harness identifier (default: mcp)

Doctor flags:
  --user-dir DIR       read config.json from DIR (default: host default)

Repair flags:
  --root DIR           project directory (default: current directory)
  --all                repair every project store under the user dir
  --user-dir DIR       user dir holding projects (default: host default)
  --apply              write the repairs; without it the plan is only listed

Resolve flags:
  --root DIR           project directory to resolve (default: current directory)
  --json               print the result as JSON

Setup flags:
  --write              merge into the global OpenCode config
  --adapter DIR        path to adapters/opencode

Upgrade flags:
  --check              report whether a newer release is available
  --version TAG        release tag to install (default: latest)
  --force              reinstall the current version, replace an unknown build,
                       or downgrade to the latest release
`)
}
