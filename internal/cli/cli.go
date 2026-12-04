package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"paragit/internal/fsops"
	"paragit/internal/model"
	"paragit/internal/settings"
	"paragit/internal/workspace"
)

var Version = "dev"

type operationError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion,omitempty"`
}
type response struct {
	workspace.Report
	Error *operationError `json:"error,omitempty"`
}

// Run returns the exact process exit code also written to the JSON envelope.
// stdout contains one JSON object in machine mode; diagnostics use stderr.
func Run(ctx context.Context, input []string, stdout, stderr io.Writer) int {
	parsed, err := parse(input)
	jsonMode := false
	for _, value := range input {
		if value == "--json" {
			jsonMode = true
		}
	}
	if err != nil {
		return writeResult(stdout, stderr, jsonMode, workspace.Report{Command: parsed.command}, usage(err))
	}
	jsonMode = parsed.boolean("json")
	if parsed.command == "help" || parsed.boolean("help") {
		if jsonMode {
			return writeResult(stdout, stderr, true, workspace.Report{Command: "help", Message: helpText}, nil)
		}
		_, err = io.WriteString(stdout, helpText)
		if err != nil {
			return 5
		}
		return 0
	}
	if parsed.command == "version" {
		if len(parsed.positionals) != 0 {
			return writeResult(stdout, stderr, jsonMode, workspace.Report{Command: "version"}, usage(errors.New("version takes no positional arguments")))
		}
		return writeResult(stdout, stderr, jsonMode, workspace.Report{Command: "version", Message: "ParaGit " + Version + " (" + runtime.GOOS + "/" + runtime.GOARCH + ", " + runtime.Version() + ")"}, nil)
	}
	ctx, _ = fsops.WithRecorder(ctx)
	resolved, loadErr := loadSettings(parsed)
	if loadErr != nil {
		return writeResult(stdout, stderr, jsonMode, workspace.Report{Command: parsed.command}, loadErr)
	}
	if resolved.Bool(settings.JSON) && !parsed.boolean("json") {
		jsonMode = true
	}
	report, operationErr := execute(ctx, parsed, resolved)
	report.Command = parsed.command
	if report.Plan.Inventory() && !parsed.boolean("include-files") {
		// A plan lists every file it will write: 4,160 of them is a quarter of a
		// megabyte of JSON. Say how many and leave the names out unless asked, so
		// a caller with an output limit is not flooded or truncated.
		summary := *report.Plan
		summary.Files, summary.FilesOmitted = []string{}, true
		report.Plan = &summary
	}
	if report.Review != nil && !parsed.boolean("include-files") {
		// The per-file inventory of a review can run to megabytes. Leave it out
		// unless asked, as the MCP server always does, so an agent reading this
		// output is not flooded.
		summary := *report.Review
		summary.Files = map[string]model.FileVersion{}
		report.Review = &summary
	}
	report, operationErr = renderPaths(ctx, resolved, report, operationErr)
	return writeResult(stdout, stderr, jsonMode, report, operationErr)
}

// renderPaths writes the paths in a result in the form the caller used, so an
// agent that passed /mnt/c/... is told /mnt/c/... and not C:\... It never changes
// file content, which is the caller's data and not ParaGit's to edit.
func renderPaths(ctx context.Context, resolved *settings.Resolved, report workspace.Report, err error) (workspace.Report, error) {
	form := fsops.StyleFor(ctx, resolved.String(settings.PathStyle))
	if form == fsops.FormNative {
		return report, err
	}
	content := report.Content
	report.Content = nil
	report = fsops.RenderCopy(report, form)
	report.Settings = settings.RenderEntries(report.Settings, form)
	report.Content = content
	return report, fsops.RenderError(err, form)
}

func usage(err error) error { return model.Fail(2, "invalid-arguments", err.Error()) }

func writeResult(stdout, stderr io.Writer, jsonMode bool, report workspace.Report, err error) int {
	report.SchemaVersion = model.SchemaVersion
	result := response{Report: report}
	if err != nil {
		result.ExitCode = 5
		result.Error = &operationError{Code: "operation-failed", Message: err.Error()}
		var failure *model.Failure
		if errors.As(err, &failure) {
			result.ExitCode = failure.Exit
			result.Error = &operationError{Code: failure.Code, Message: failure.Message, Suggestion: failure.Suggestion}
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			result.ExitCode = 3
			result.Error.Code = "cancelled"
		}
	}
	if jsonMode {
		encoder := json.NewEncoder(stdout)
		encoder.SetEscapeHTML(false)
		if encodeErr := encoder.Encode(result); encodeErr != nil {
			fmt.Fprintln(stderr, "Cannot write JSON:", encodeErr)
			return 5
		}
		return result.ExitCode
	}
	output := &checkedWriter{Writer: stdout}
	diagnostics := &checkedWriter{Writer: stderr}
	stdout, stderr = output, diagnostics
	if result.Error != nil {
		fmt.Fprintf(stderr, "%s: %s\n", result.Error.Code, result.Error.Message)
		if result.Error.Suggestion != "" {
			fmt.Fprintln(stderr, result.Error.Suggestion)
		}
	}
	if report.Message != "" {
		fmt.Fprintln(stdout, report.Message)
	}
	if report.Workspace != nil && report.Command == "path" {
		// Bare, so a script can say cd "$(paragit path NAME)".
		fmt.Fprintln(stdout, report.Workspace.Path)
	} else if report.Workspace != nil {
		fmt.Fprintf(stdout, "Workspace: %s\n", report.Workspace.Path)
	}
	for _, change := range report.Changes {
		fmt.Fprintf(stdout, "%-10s %s\n", change.Kind, change.Path)
	}
	for _, conflict := range report.Conflicts {
		fmt.Fprintf(stdout, "CONFLICT   %s\n  token: %s\n  reason: %s\n", conflict.Path, conflict.ID, conflict.Reason)
	}
	if report.Review != nil {
		if report.Review.Path != "" {
			fmt.Fprintf(stdout, "Review: %s\nReceipt: %s (%s)\n", report.Review.Path, report.Review.ID, report.Review.State)
		} else {
			fmt.Fprintf(stdout, "Receipt: %s (%s)\n", report.Review.ID, report.Review.State)
		}
	}
	if batch := report.Batch; batch != nil {
		reviewLine := ""
		if batch.Path != "" {
			reviewLine = fmt.Sprintf("Review: %s\n", batch.Path)
		}
		fmt.Fprintf(stdout, "Batch: %s (%s)\nLanes: %s\nTarget: %s\n%sBase: %s\nCandidate: %s\n", batch.ID, batch.State, strings.Join(batch.Lanes, ", "), batch.Target, reviewLine, batch.Base, batch.Commit)
	}
	if context := report.AgentContext; context != nil {
		if report.Command == "agent-context" {
			if len(context.Agents) > 0 {
				fmt.Fprintf(stdout, "Agents: %s (%s)\n", strings.Join(context.Agents, ", "), context.AgentsSource)
			}
			if len(context.NotSelected) > 0 {
				fmt.Fprintf(stdout, "Present but not served: %s\n", strings.Join(context.NotSelected, ", "))
			}
			for _, skipped := range context.Skipped {
				fmt.Fprintf(stderr, "Not copied: %s (%s)\n", skipped.Path, skipped.Reason)
			}
		}
		for _, candidate := range context.Candidates {
			fmt.Fprintf(stdout, "Candidate: %s (%d files, %s); add it with PARAGIT_AGENT_CONTEXT_INCLUDE to copy it\n", candidate.Path, candidate.Files, candidate.Hint)
		}
		if report.Command == "agent-context" {
			for _, file := range context.Included {
				note := ""
				if file.Sensitive {
					note = " (may contain credentials)"
				}
				fmt.Fprintf(stdout, "%-10s %s [%s]%s\n", "include", file.Path, file.Source, note)
			}
			fmt.Fprintln(stdout, context.Guidance)
		}
	}
	for _, entry := range report.Settings {
		fmt.Fprintf(stdout, "%-40s %-24s [%s]\n", entry.Key, strings.Join(entry.Values, ";"), entry.Source)
	}
	for _, item := range report.Workspaces {
		if item.Phase != "" && item.Phase != "ready" {
			fmt.Fprintf(stdout, "%s\t%s\t[%s]\n", item.Name, item.Path, item.Phase)
			continue
		}
		fmt.Fprintf(stdout, "%s\t%s\n", item.Name, item.Path)
	}
	for _, warning := range report.Warnings {
		fmt.Fprintln(stderr, "Warning:", warning)
	}
	for _, next := range report.NextCommands {
		fmt.Fprintln(stdout, "Next:", next)
	}
	if report.Plan != nil {
		count := len(report.Plan.Files)
		if report.Plan.FilesOmitted {
			count = report.Plan.FileCount
		}
		fmt.Fprintf(stdout, "Plan: %s; %d files; %d source bytes\n", report.Plan.Action, count, report.Plan.SourceBytes)
	}
	if report.Content != nil {
		encoded, marshalErr := json.Marshal(report.Content)
		if marshalErr != nil {
			return 5
		}
		fmt.Fprintln(stdout, string(encoded))
	}
	if report.Catalog != nil {
		encoded, marshalErr := json.MarshalIndent(report.Catalog, "", "  ")
		if marshalErr != nil {
			return 5
		}
		fmt.Fprintln(stdout, string(encoded))
	}
	if output.err != nil || diagnostics.err != nil {
		return 5
	}
	return result.ExitCode
}

type checkedWriter struct {
	io.Writer
	err error
}

func (w *checkedWriter) Write(body []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.Writer.Write(body)
	if err == nil && n != len(body) {
		err = io.ErrShortWrite
	}
	w.err = err
	return n, err
}

// loadSettings resolves the user's preferences: flags, then environment, then the
// settings file, then built-in defaults.
func loadSettings(a arguments) (*settings.Resolved, error) {
	flags := map[string][]string{}
	for _, d := range settings.Definitions {
		if d.Flag != "" && len(a.values[d.Flag]) > 0 {
			flags[d.Key] = a.values[d.Flag]
		}
	}
	inputs := settings.DefaultInputs(a.value("settings"), flags)
	inputs.AllowMissing = a.command == "settings" && a.boolean("init")
	resolved, err := settings.Load(inputs)
	if err != nil {
		return nil, err
	}
	if err = resolved.ExportProcessEnvironment(os.LookupEnv, os.Setenv); err != nil {
		return nil, err
	}
	return resolved, nil
}

// target is the repository, lane root and lane name a command applies to.
type target struct {
	repository, root, name string
	current                *model.Manifest
}

// locateTarget decides which repository and lane root a command applies to:
// explicit flags first, then the lane the command runs in, then preferences.
func locateTarget(a arguments, resolved *settings.Resolved) (target, error) {
	repository, root, name := a.value("repo"), a.value("root"), a.value("name")
	var current *model.Manifest
	if a.value("workspace") != "" {
		manifest, err := workspace.Locate(a.value("workspace"))
		if err != nil {
			return target{}, err
		}
		current = &manifest
	} else if repository == "" {
		directory, err := os.Getwd()
		if err != nil {
			return target{}, err
		}
		if manifest, locateErr := workspace.Locate(directory); locateErr == nil {
			current = &manifest
		}
	}
	if current != nil {
		if repository == "" {
			repository = current.RepositoryRoot
		}
		if root == "" {
			root = current.WorkRoot
		}
		if name == "" {
			name = current.Name
		}
	}
	// Preferences fill in only what the command line and the lane did not.
	if repository == "" {
		repository = resolved.String(settings.Repo)
	}
	if root == "" {
		root = resolved.String(settings.Root)
	}
	if repository == "" && root != "" && !cwdInGitRepository() {
		if candidate := laneCandidate(a); candidate != "" {
			if inferred := workspace.InferRepositoryFromRoot(root, candidate); inferred != "" {
				repository = inferred
			}
		}
	}
	if repository == "" {
		repository = "."
	}
	return target{repository: repository, root: root, name: name, current: current}, nil
}

func cwdInGitRepository() bool {
	cwd, err := os.Getwd()
	if err != nil {
		return false
	}
	for current := cwd; ; current = filepath.Dir(current) {
		if _, statErr := os.Lstat(filepath.Join(current, ".git")); statErr == nil {
			return true
		}
		if filepath.Dir(current) == current {
			return false
		}
	}
}

func laneCandidate(a arguments) string {
	if explicit := a.value("name"); explicit != "" {
		return explicit
	}
	switch a.command {
	case "create", "list", "discover", "batch-review", "batch-land", "batch-recover", "batch-prune", "doctor", "settings", "legacy":
		return ""
	case "resolve", "content":
		if len(a.positionals) > 1 {
			return a.positionals[0]
		}
		return ""
	default:
		if len(a.positionals) > 0 {
			return a.positionals[0]
		}
		return ""
	}
}

func execute(ctx context.Context, a arguments, resolved *settings.Resolved) (workspace.Report, error) {
	empty := workspace.Report{Command: a.command}
	allowed := map[string]string{
		"create": "branch profile project config all share trust-shared dependency-identity agent include-files allow-temp-root git",
		"expand": "project include-files", "status": "", "path": "", "storage": "", "sync": "agent include-files", "list": "", "destroy": "force",
		"resolve": "use-local use-upstream delete from-file expect-conflict expect-local",
		"merge":   "commit approve review message no-commit include-files worktree", "content": "side offset limit",
		"batch-review": "branch from-file include-files worktree", "batch-land": "approve", "batch-recover": "", "batch-prune": "all",
		"recover": "abandon-review", "share": "path target dependency-identity trust-shared", "unshare": "path",
		"solution": "solution", "discover": "config", "doctor": "", "legacy": "", "settings": "init project-file agent", "agent-context": "refresh agent",
	}
	flags, known := allowed[a.command]
	if !known {
		return empty, usage(fmt.Errorf("unknown command %q; run paragit --help", a.command))
	}
	if err := a.allowed(flags); err != nil {
		return empty, usage(err)
	}
	// A path may be written in either platform's form (C:\... or /mnt/c/...). Work
	// in this platform's form from here on; Run answers in the caller's.
	for _, flag := range []string{"repo", "root", "workspace", "config", "target", "from-file"} {
		if value := a.value(flag); value != "" {
			native, err := fsops.NormalizeInput(ctx, value)
			if err != nil {
				return empty, err
			}
			a.values[flag] = []string{native}
		}
	}
	if a.command == "settings" {
		return showSettings(ctx, a, resolved)
	}
	if a.command == "doctor" {
		return doctor(ctx, a, resolved)
	}
	if a.command == "legacy" {
		return inspectLegacy(a)
	}
	found, err := locateTarget(a, resolved)
	if err != nil {
		return empty, err
	}
	repository, root, name := found.repository, found.root, found.name
	// Usage errors come before anything touches the repository, so a malformed
	// command is reported the same way from any directory.
	batchCommand := a.command == "batch-review" || a.command == "batch-land" || a.command == "batch-recover" || a.command == "batch-prune"
	positional := append([]string(nil), a.positionals...)
	if !batchCommand && a.command != "list" && a.command != "discover" {
		explicit := a.value("name")
		operands := 0
		switch a.command {
		case "resolve", "content":
			operands = 1
		case "expand":
			// In-lane project names are positional operands too. Outside a
			// lane the first argument is the name. Inside, repeated --project
			// or --name disambiguates the explicit form.
			if found.current != nil && len(a.values["project"]) == 0 &&
				(len(positional) < 2 || positional[0] != found.current.Name) {
				operands = len(positional)
			}
		}
		if explicit == "" && len(positional) > operands {
			explicit, positional = positional[0], positional[1:]
		}
		if explicit != "" {
			if a.command != "create" && found.current != nil && explicit != found.current.Name {
				return empty, usage(fmt.Errorf("lane %q conflicts with current lane %q; run from the main checkout to target a different lane", explicit, found.current.Name))
			}
			name = explicit
		}
	}
	if !batchCommand && a.command != "list" && a.command != "discover" && a.command != "agent-context" && name == "" {
		return empty, usage(errors.New("specify a lane name, --name, or run from inside a ParaGit lane"))
	}
	engine, err := workspace.New(ctx, repository, root)
	if err != nil {
		return empty, err
	}
	if resolved, engine, err = applyProjectSettings(ctx, a, resolved, found, engine); err != nil {
		return empty, err
	}
	engine.SetSettings(resolved)
	configFile := a.value("config")
	if configFile == "" {
		configFile = resolved.String(settings.Config)
	}
	dryRun := a.boolean("dry-run")
	switch a.command {
	case "batch-review":
		var resolutions []workspace.BatchResolution
		if path := a.value("from-file"); path != "" {
			root, openErr := fsops.OpenRoot(filepath.Dir(path))
			if openErr != nil {
				return empty, openErr
			}
			defer root.Close()
			body, readErr := root.ReadFileLimit(filepath.Base(path), model.MaxMetadataBytes)
			if readErr != nil {
				return empty, readErr
			}
			var document struct {
				Resolutions []workspace.BatchResolution `json:"resolutions"`
			}
			if decodeErr := model.DecodeStrict(body, &document); decodeErr != nil {
				return empty, usage(decodeErr)
			}
			resolutions = document.Resolutions
		}
		return engine.PrepareBatchWithOptions(ctx, a.positionals, a.value("branch"), resolutions, a.boolean("worktree"), dryRun, nil)
	case "batch-land":
		if len(a.positionals) != 1 {
			return empty, usage(errors.New("batch-land takes one batch ID"))
		}
		return engine.LandBatch(ctx, a.positionals[0], a.boolean("approve"), dryRun)
	case "batch-recover":
		if len(a.positionals) != 1 || dryRun {
			return empty, usage(errors.New("batch-recover takes one batch ID"))
		}
		return engine.RecoverBatch(ctx, a.positionals[0])
	case "batch-prune":
		return engine.PruneBatches(ctx, a.positionals, a.boolean("all"), dryRun)
	case "create":
		if len(positional) != 0 {
			return empty, usage(errors.New("create takes one lane name; select projects with repeated --project"))
		}
		return engine.Create(ctx, name, workspace.CreateOptions{Branch: a.value("branch"), Profile: a.value("profile"), Projects: a.values["project"], All: a.boolean("all"), ConfigPath: configFile, Shares: a.values["share"], TrustShared: a.boolean("trust-shared"), DependencyIdentity: a.value("dependency-identity"), AllowTempRoot: a.boolean("allow-temp-root"), LocalGit: a.boolean("git")}, dryRun)
	case "expand":
		return engine.Expand(ctx, name, append(a.values["project"], positional...), dryRun)
	case "resolve":
		if len(positional) != 1 {
			return empty, usage(errors.New("resolve requires exactly one repository-relative file path"))
		}
		return engine.Resolve(ctx, name, positional[0], workspace.ResolveOptions{UseLocal: a.boolean("use-local"), UseUpstream: a.boolean("use-upstream"), Delete: a.boolean("delete"), FromFile: a.value("from-file"), ExpectedConflict: a.value("expect-conflict"), ExpectedLocal: a.value("expect-local")}, dryRun)
	case "content":
		if len(positional) != 1 {
			return empty, usage(errors.New("content requires one conflict token"))
		}
		offset, numberErr := nonnegative(a.value("offset"), 0)
		if numberErr != nil {
			return empty, usage(numberErr)
		}
		limit, numberErr := nonnegative(a.value("limit"), 65536)
		if numberErr != nil {
			return empty, usage(numberErr)
		}
		if limit > 65536 {
			return empty, usage(errors.New("content limit must not exceed 65536 bytes"))
		}
		return engine.Content(ctx, name, positional[0], a.value("side"), offset, limit)
	}
	if len(positional) != 0 {
		return empty, usage(fmt.Errorf("unexpected positional arguments for %s", a.command))
	}
	switch a.command {
	case "path":
		return engine.Path(ctx, name)
	case "status":
		return engine.Status(ctx, name)
	case "storage":
		return engine.Storage(ctx, name)
	case "sync":
		return engine.Sync(ctx, name, dryRun)
	case "list":
		return engine.List(ctx)
	case "destroy":
		return engine.Destroy(ctx, name, a.boolean("force"), dryRun)
	case "merge":
		if a.boolean("commit") && a.boolean("no-commit") {
			return empty, usage(errors.New("--commit and --no-commit cannot be combined"))
		}
		return engine.Merge(ctx, name, workspace.MergeOptions{Commit: a.boolean("commit"), Approve: a.boolean("approve"), Worktree: a.boolean("worktree"), ReviewID: a.value("review"), Message: a.value("message")}, dryRun)
	case "recover":
		return engine.RecoverWith(ctx, name, workspace.RecoverOptions{AbandonReview: a.boolean("abandon-review")}, dryRun)
	case "share":
		return engine.Share(ctx, name, a.value("path"), a.value("target"), a.value("dependency-identity"), a.boolean("trust-shared"), dryRun)
	case "unshare":
		return engine.Unshare(ctx, name, a.value("path"), dryRun)
	case "solution":
		return engine.Solution(ctx, name, a.value("solution"), dryRun)
	case "discover":
		return engine.DiscoverProjects(ctx, configFile)
	case "agent-context":
		return engine.AgentContext(ctx, name, a.boolean("refresh"), dryRun)
	}
	return empty, usage(errors.New("unhandled command"))
}

func nonnegative(value string, fallback int64) (int64, error) {
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed < 0 {
		return 0, fmt.Errorf("expected a nonnegative integer, got %q", value)
	}
	return parsed, nil
}

const helpText = `ParaGit - lean Git-free working lanes and review-first promotion

Usage:
	paragit mcp [--repo DIRECTORY] [--root WORKSPACE-ROOT]
	             [--config OWNER-CONFIG-FILE]
	             [--max-lanes N] [--reserve-mib N] [--tool-timeout DURATION]
	             [--allow-share-target DIRECTORY ...]
  paragit create NAME [--branch REF] [--profile NAME | --all]
                      [--project ID-OR-PATH ...] [--config FILE] [--dry-run]
                      [--agent TOOL ...] [--git] [--allow-temp-root] [--include-files]
  paragit expand NAME PROJECT-OR-PATH ... [--include-files]
  paragit status NAME
  paragit path NAME
  paragit storage NAME
  paragit sync NAME [--dry-run] [--agent TOOL ...] [--include-files]
  paragit batch-review LANE [LANE ...] [--branch REF] [--from-file RESOLUTIONS] [--worktree] [--dry-run] [--include-files]
  paragit batch-land BATCH-ID --approve [--dry-run]
  paragit batch-recover BATCH-ID
  paragit batch-prune [BATCH-ID ...] [--all] [--dry-run]
  paragit resolve NAME PATH --expect-conflict TOKEN
                   (--use-local | --use-upstream | --delete | --from-file FILE)
  paragit merge NAME [--worktree] [--dry-run] [--include-files]
  paragit merge NAME --commit --approve --review RECEIPT --message MESSAGE
  paragit content NAME TOKEN --side base|local|upstream [--offset N] [--limit N]
  paragit share NAME --path PATH --target DIRECTORY --trust-shared
                      --dependency-identity IDENTITY [--dry-run]
  paragit unshare NAME --path PATH [--dry-run]
  paragit recover NAME [--abandon-review] [--dry-run]
  paragit destroy NAME [--force] [--dry-run]
  paragit list
  paragit discover [--config FILE]
  paragit solution NAME --solution FILE.sln [--dry-run]
  paragit settings [--init [--project-file]] [--settings FILE]
  paragit agent-context [NAME] [--refresh] [--dry-run] [--agent TOOL ...]
  paragit doctor
  paragit legacy --workspace OLD-LANE
  paragit version

Global options: --repo DIRECTORY --root WORKSPACE-ROOT --name NAME
                --workspace LANE-DIRECTORY --settings FILE --path-style STYLE
                --json --help

Preferences (root, owner config, Git program, MCP limits, timeouts, agent
context) live in one settings file; flags override environment variables,
which override the file. Run "paragit settings" to see every value. A
repository can carry its own lane root and owner config in its Git directory
(paragit settings --init --project-file); they apply to that repository only.

Paths may be written as C:\work\repo or /mnt/c/work/repo whichever
platform the build runs on; answers use the form you wrote. --path-style
auto|native|wsl|windows forces one.

Inside a lane, repository and root are inferred unless explicitly supplied.
Omit NAME to use the current lane, or supply its matching name. To target a
different lane, run from the main checkout. For expand, use --project with a
positional lane name or use --name to distinguish it from project operands.
Only approved batch-land updates the target checkout. ParaGit never fetches,
pushes or runs a package restore. Git is required. Use host permissions for
security isolation and coordinate access to shared writable links.

Default merge prepares a worktree-free review. Use --worktree for a separate
unstaged review checkout. --no-commit is a compatibility alias. Approval and
integration are separate actions.

Exit codes: 0 success; 1 unresolved conflicts; 2 invalid usage;
            3 blocked/stale precondition; 4 no change; 5 operation failure.
JSON mode writes one versioned object and uses the same exit code.
`
