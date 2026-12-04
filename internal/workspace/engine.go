// Package workspace implements Git-free lanes and review-first promotion.
package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"paragit/internal/fsops"
	"paragit/internal/git"
	"paragit/internal/model"
	"paragit/internal/project"
	"paragit/internal/settings"
	"paragit/internal/state"
)

type Engine struct {
	Repository *git.Repository
	WorkRoot   string
	// Settings carries the user's resolved preferences (agent-context rules and
	// limits). Nil means built-in defaults, which is what library callers and
	// tests get unless they set it.
	Settings *settings.Resolved
}

func (e *Engine) SetSettings(resolved *settings.Resolved) {
	e.Settings = resolved
	e.Repository.FileLimit = e.maxFileBytes()
}

func (e *Engine) maxFileBytes() int64 {
	if e.Settings != nil {
		if configured := e.Settings.Int(settings.MaxFileMiB); configured > 0 {
			return int64(configured) << 20
		}
	}
	return model.MaxFileBytes()
}

func (e *Engine) openFileRoot(directory string) (*fsops.Root, error) {
	root, err := fsops.OpenRoot(directory)
	if err == nil {
		root.SetMaxFileBytes(e.maxFileBytes())
	}
	return root, err
}

type WorkspaceView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Path   string `json:"path" paragitPath:"absolute"`
	Branch string `json:"branch"`
	Phase  string `json:"phase"`
}
type Change struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}
type Plan struct {
	Action string   `json:"action"`
	Files  []string `json:"files"`
	// FileCount is how many files the plan covers. It is set for the plans that
	// list files so a caller that is not given the list
	// still knows its size.
	FileCount int `json:"fileCount,omitempty"`
	// FilesOmitted is true when Files was left out to keep the output small; the
	// CLI does this unless asked with --include-files.
	FilesOmitted bool     `json:"filesOmitted,omitempty"`
	SourceBytes  int64    `json:"sourceBytes"`
	Effects      []string `json:"effects,omitempty"`
}

// Inventory reports whether the plan lists files, as opposed to naming the one
// lane or path a command acts on.
func (p *Plan) Inventory() bool {
	return p != nil && (p.Action == "create" || p.Action == "expand" || p.Action == "sync" || p.Action == "batch-review")
}

type Content struct {
	Side       string `json:"side"`
	Encoding   string `json:"encoding"`
	Data       string `json:"data"`
	Offset     int64  `json:"offset"`
	Total      int64  `json:"total"`
	NextOffset int64  `json:"nextOffset"`
	SHA256     string `json:"sha256"`
}
type Report struct {
	SchemaVersion int              `json:"schemaVersion"`
	ExitCode      int              `json:"exitCode"`
	Command       string           `json:"command"`
	Message       string           `json:"message,omitempty"`
	Workspace     *WorkspaceView   `json:"workspace,omitempty"`
	Generation    uint64           `json:"generation,omitempty"`
	Changes       []Change         `json:"changes,omitempty"`
	Conflicts     []model.Conflict `json:"conflicts,omitempty"`
	Review        *model.Review    `json:"review,omitempty"`
	Batch         *BatchReview     `json:"batch,omitempty"`
	BatchConflict *BatchConflict   `json:"batchConflict,omitempty"`
	Workspaces    []WorkspaceView  `json:"workspaces,omitempty"`
	Warnings      []string         `json:"warnings,omitempty"`
	NextCommands  []string         `json:"nextCommands,omitempty"`
	Plan          *Plan            `json:"plan,omitempty"`
	Content       *Content         `json:"content,omitempty"`
	Catalog       *project.Catalog `json:"catalog,omitempty"`
	Config        *model.Config    `json:"config,omitempty"`
	Settings      []settings.Entry `json:"settings,omitempty" paragitPath:"skip"`
	AgentContext  *ContextReport   `json:"agentContext,omitempty"`
	Storage       *StorageReport   `json:"storage,omitempty"`
}
type registration struct {
	SchemaVersion  int    `json:"schemaVersion"`
	ID             string `json:"id"`
	Name           string `json:"name"`
	CommonGitDir   string `json:"commonGitDir"`
	RepositoryRoot string `json:"repositoryRoot,omitempty"`
	Path           string `json:"path"`
	Phase          string `json:"phase"`
	// Branch caches the lane's source ref so list does not parse every manifest.
	// Registrations written before this field existed fall back to the manifest.
	Branch      string                       `json:"branch,omitempty"`
	Seed        *model.Snapshot              `json:"seed,omitempty"`
	Quarantine  string                       `json:"quarantine,omitempty"`
	DeleteFiles map[string]model.FileVersion `json:"deleteFiles,omitempty"`
	// DeleteVolatile names entries of DeleteFiles whose content is not verified
	// before removal: build output the owner declared disposable and leftover
	// temporary files. Nothing about them is worth reading, and a build can leave
	// files far larger than ParaGit would ever hold in memory.
	DeleteVolatile []string `json:"deleteVolatile,omitempty"`
	DeleteDirs     []string `json:"deleteDirs,omitempty"`
	Force          bool     `json:"force,omitempty"`
}
type lane struct {
	root     *fsops.Root
	store    *state.Store
	snapshot model.Snapshot
	record   registration
	// objects feeds Git-sourced content to this lane's transactions.
	objects *gitObjects
	// hints holds the line-ending rule for local files that have no baseline
	// entry yet, filled by scan so every later read agrees with it.
	hints map[string]string
}

// baselineFor is the version to read a lane file against: its accepted
// baseline, or for a new file a placeholder carrying its line-ending rule.
func (l *lane) baselineFor(name string) model.FileVersion {
	if version, ok := l.snapshot.Baseline.Files[name]; ok {
		return version
	}
	return model.FileVersion{Kind: model.Missing, Eol: l.hints[name]}
}

func (l *lane) close() {
	if l.objects != nil {
		l.objects.Close()
	}
	l.root.Close()
}

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

func validateName(name string) error {
	if !validName.MatchString(name) {
		return model.Fail(2, "invalid-name", "Lane names must be 1-64 letters, digits, dots, underscores or hyphens, starting with a letter or digit")
	}
	// A lane name is a directory name on every supported platform, so it must
	// also avoid names Windows reserves (con, nul, aux, com1...) and trailing dots.
	if err := fsops.ValidateSourcePath(name); err != nil {
		return model.Fail(2, "invalid-name", "Lane name "+name+" is not portable: it must not be a reserved Windows device name (con, prn, aux, nul, com1-9, lpt1-9), end in a dot, or be .git")
	}
	return nil
}
func canonical(directory string) (string, error) {
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err == nil {
		return resolved, nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	parent := filepath.Dir(absolute)
	if parent == absolute {
		return "", err
	}
	base, err := canonical(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, filepath.Base(absolute)), nil
}
func noGitAncestor(directory string) error {
	for current := directory; ; current = filepath.Dir(current) {
		if _, err := os.Lstat(filepath.Join(current, ".git")); err == nil {
			return model.Fail(3, "workspace-inside-repository", "Workspace roots and lanes must be outside Git checkouts")
		} else if !os.IsNotExist(err) {
			return err
		}
		if filepath.Dir(current) == current {
			return nil
		}
	}
}
func New(ctx context.Context, repository, root string) (*Engine, error) {
	r, err := git.Open(ctx, repository)
	if err != nil {
		return nil, err
	}
	if root == "" {
		root = filepath.Join(filepath.Dir(r.Root), ".paragit-"+filepath.Base(r.Root)+"-"+model.Hash([]byte(r.CommonDir))[:8])
	}
	root, err = canonical(root)
	if err != nil {
		return nil, err
	}
	if containsPath(root, r.Root) || containsPath(r.Root, root) || containsPath(r.CommonDir, root) {
		return nil, model.Fail(3, "unsafe-work-root", "Workspace root must not contain or be inside the source repository")
	}
	if err = noGitAncestor(root); err != nil {
		return nil, err
	}
	return &Engine{Repository: r, WorkRoot: root}, nil
}
func (e *Engine) rootLock() (*fsops.Root, *state.Lock, error) {
	root, lock, err := e.lockRegistry()
	if err != nil {
		return nil, nil, err
	}
	if err = ensureCoordination(root); err != nil {
		lock.Close()
		root.Close()
		return nil, nil, err
	}
	return root, lock, nil
}

func (e *Engine) lockRegistry() (*fsops.Root, *state.Lock, error) {
	if err := noGitAncestor(e.WorkRoot); err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(e.WorkRoot, 0700); err != nil {
		return nil, nil, err
	}
	root, err := fsops.OpenRoot(e.WorkRoot)
	if err != nil {
		return nil, nil, err
	}
	lock, err := state.Acquire(root, ".paragit-registry/lock")
	if err != nil {
		root.Close()
		return nil, nil, err
	}
	return root, lock, nil
}

// foreignLane marks a registration that belongs to another repository sharing the
// workspace root. It is still a *model.Failure to callers that only report it.
type foreignLane struct{ failure *model.Failure }

func (f foreignLane) Error() string { return f.failure.Error() }
func (f foreignLane) Unwrap() error { return f.failure }

func (e *Engine) selectedTree(ctx context.Context, commit string, selection model.Selection) (map[string]git.TreeEntry, error) {
	if selection.All {
		return e.Repository.Tree(ctx, commit)
	}
	return e.Repository.TreeFiltered(ctx, commit, func(name string) bool {
		return project.Selected(selection, name)
	})
}

// InferRepositoryFromRoot resolves the registered source repository for a lane
// given only its workspace root and lane name (even when the lane folder itself
// was deleted outside ParaGit). Returns "" when no matching valid registration exists.
func InferRepositoryFromRoot(rootDir, laneName string) string {
	if rootDir == "" || validateName(laneName) != nil {
		return ""
	}
	canonicalRoot, err := canonical(rootDir)
	if err != nil {
		return ""
	}
	if manifest, locateErr := Locate(filepath.Join(canonicalRoot, laneName)); locateErr == nil && manifest.RepositoryRoot != "" {
		return manifest.RepositoryRoot
	}
	root, err := fsops.OpenRoot(canonicalRoot)
	if err != nil {
		return ""
	}
	defer root.Close()
	body, err := root.ReadFileLimit(registrationPath(laneName), model.MaxMetadataBytes)
	if err != nil {
		return ""
	}
	var record registration
	if err = model.DecodeStrict(body, &record); err != nil {
		return ""
	}
	if record.SchemaVersion != 1 || record.Name != laneName || !model.ValidID(record.ID) {
		return ""
	}
	if record.RepositoryRoot != "" {
		return record.RepositoryRoot
	}
	if record.CommonGitDir != "" && filepath.Base(record.CommonGitDir) == ".git" {
		return filepath.Dir(record.CommonGitDir)
	}
	return ""
}

func registrationPath(name string) string { return ".paragit-registry/" + name + ".json" }
func (e *Engine) readRegistration(name string) (registration, error) {
	var record registration
	if err := validateName(name); err != nil {
		return record, err
	}
	root, err := fsops.OpenRoot(e.WorkRoot)
	if os.IsNotExist(err) {
		return record, model.Fail(3, "workspace-not-registered", "No owned lane is registered with this name and workspace root")
	}
	if err != nil {
		return record, err
	}
	defer root.Close()
	body, err := root.ReadFileLimit(registrationPath(name), model.MaxMetadataBytes)
	if err != nil {
		return record, model.Fail(3, "workspace-not-registered", "No owned lane is registered with this name and workspace root")
	}
	if err = model.DecodeStrict(body, &record); err != nil {
		return record, err
	}
	if record.SchemaVersion == 1 && record.Name == name && record.Path == filepath.Join(e.WorkRoot, name) && model.ValidID(record.ID) && record.CommonGitDir != e.Repository.CommonDir {
		// A well-formed registration that another repository made in a shared
		// root. Not this repository's lane, and not corruption.
		return record, foreignLane{&model.Failure{Exit: 3, Code: "ownership-mismatch", Message: fmt.Sprintf("The lane %q in this workspace root belongs to a different repository (%s). Give this repository its own root, or another lane name", name, filepath.Dir(record.CommonGitDir))}}
	}
	if record.SchemaVersion != 1 || record.Name != name || record.Path != filepath.Join(e.WorkRoot, name) || record.CommonGitDir != e.Repository.CommonDir || !model.ValidID(record.ID) {
		return record, model.Fail(3, "ownership-mismatch", "Registration identity does not match this lane and repository")
	}
	return record, nil
}
func saveRegistration(root *fsops.Root, record registration) error {
	body, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	if int64(len(body)) > model.MaxMetadataBytes {
		return fmt.Errorf("registration exceeds size limit")
	}
	return root.WriteAtomic(registrationPath(record.Name), body, 0600)
}
func (e *Engine) openLane(ctx context.Context, name string) (*lane, error) {
	record, err := e.readRegistration(name)
	if err != nil {
		return nil, err
	}
	if record.Phase != "ready" {
		return nil, model.Fail(3, "recovery-required", "Lane creation or deletion is incomplete; run recover. If recover fails the same way, the owner can discard an unfinished creation with destroy NAME --force")
	}
	if gone, goneErr := e.laneDirectoryGone(record); goneErr != nil {
		return nil, goneErr
	} else if gone {
		return nil, e.missingFailure(record)
	}
	root, err := e.openFileRoot(record.Path)
	if err != nil {
		return nil, err
	}
	store := state.New(root)
	objects := newGitObjects(ctx, e.Repository)
	store.Objects = objects
	snapshot, err := store.Load()
	if err != nil {
		root.Close()
		return nil, err
	}
	m := snapshot.Manifest
	if m.ID != record.ID || m.Name != record.Name || m.WorkspacePath != record.Path || m.WorkRoot != e.WorkRoot || m.CommonGitDir != e.Repository.CommonDir {
		root.Close()
		return nil, model.Fail(3, "ownership-mismatch", "Registry and lane metadata disagree")
	}
	if m.Phase != "ready" {
		root.Close()
		return nil, model.Fail(3, "workspace-not-ready", "Lane is not ready; run recover")
	}
	if _, err = root.Lstat(state.JournalPath); err == nil {
		root.Close()
		return nil, model.Fail(3, "recovery-required", "An interrupted transaction exists; run recover")
	} else if !os.IsNotExist(err) {
		root.Close()
		return nil, err
	}
	for _, receipt := range m.Reviews {
		if receipt.State == "preparing" || receipt.State == "committing" {
			root.Close()
			return nil, model.Fail(3, "recovery-required", "A review operation is incomplete; run recover")
		}
	}
	return &lane{root: root, store: store, snapshot: snapshot, record: record, objects: objects}, nil
}
func (e *Engine) reloadLocked(ctx context.Context, opened *lane) (*state.Lock, error) {
	lock, err := opened.store.Lock()
	if err != nil {
		return nil, err
	}
	fresh, err := e.openLane(ctx, opened.record.Name)
	if err != nil {
		lock.Close()
		return nil, err
	}
	defer fresh.close()
	sameDirectory, err := opened.root.SameDirectory(fresh.root)
	if err != nil {
		lock.Close()
		return nil, err
	}
	if !sameDirectory || opened.record.ID != fresh.record.ID {
		lock.Close()
		return nil, model.Fail(3, "ownership-mismatch", "The lane was replaced while acquiring its lock; reselect the intended lane")
	}
	opened.snapshot = fresh.snapshot
	return lock, nil
}

func (e *Engine) lockLaneMutation(ctx context.Context, opened *lane) (*state.Lock, error) {
	if err := e.checkMutationCoordination(); err != nil {
		return nil, err
	}
	return e.reloadLocked(ctx, opened)
}
func newGeneration(snapshot model.Snapshot) model.Snapshot {
	next := snapshot
	next.Manifest.Generation++
	next.Baseline.Files = maps.Clone(snapshot.Baseline.Files)
	next.Conflicts = append([]model.Conflict(nil), snapshot.Conflicts...)
	next.Manifest.Mappings = append([]model.Mapping(nil), snapshot.Manifest.Mappings...)
	next.Manifest.Reviews = append([]model.Review(nil), snapshot.Manifest.Reviews...)
	return next
}
func view(s model.Snapshot) *WorkspaceView {
	return &WorkspaceView{s.Manifest.ID, s.Manifest.Name, s.Manifest.WorkspacePath, s.Manifest.Branch, s.Manifest.Phase}
}
func (e *Engine) configuration(ctx context.Context, tree map[string]git.TreeEntry, filename string, data []byte) (model.Config, error) {
	config := model.Config{SchemaVersion: 1, Discovery: model.Discovery{Adapters: []string{"auto"}}}
	var body []byte
	var err error
	if data != nil {
		if filename != "" {
			return config, model.Fail(2, "ambiguous-configuration", "Choose a configuration path or pinned contents, not both")
		}
		body = data
	} else if filename != "" {
		absolute, pathErr := filepath.Abs(filename)
		if pathErr != nil {
			return config, pathErr
		}
		root, openErr := fsops.OpenRoot(filepath.Dir(absolute))
		if openErr != nil {
			return config, openErr
		}
		defer root.Close()
		body, err = root.ReadFileLimit(filepath.Base(absolute), 1<<20)
	} else if entry, ok := tree[".paragit.json"]; ok {
		if entry.Mode == 0120000 {
			return config, fmt.Errorf("configuration cannot be a symlink")
		}
		reader, readErr := e.Repository.Reader(ctx)
		if readErr != nil {
			return config, readErr
		}
		defer reader.Close()
		body, err = reader.Read(entry.ObjectID)
	} else {
		return config, nil
	}
	if err != nil {
		return config, err
	}
	if len(body) > 1<<20 {
		return config, fmt.Errorf("configuration exceeds 1 MiB")
	}
	config = model.Config{}
	if err = model.DecodeStrict(body, &config); err != nil {
		return config, err
	}
	if config.SchemaVersion != 1 {
		return config, fmt.Errorf("unsupported configuration schema")
	}
	if err = validateDestroyPolicy(config.Destroy); err != nil {
		return config, err
	}
	return config, nil
}
func (e *Engine) scan(ctx context.Context, opened *lane) (map[string]model.FileVersion, error) {
	candidates, err := e.candidates(ctx, opened)
	if err != nil {
		return nil, err
	}
	return e.scanCandidates(ctx, opened, candidates)
}

func (e *Engine) scanCandidates(ctx context.Context, opened *lane, candidates []string) (map[string]model.FileVersion, error) {
	names := make(map[string]bool, len(opened.snapshot.Baseline.Files))
	for name := range opened.snapshot.Baseline.Files {
		names[name] = true
	}
	for _, name := range candidates {
		if project.Selected(opened.snapshot.Manifest.Selection, name) {
			names[name] = true
		}
	}
	eligible := make([]string, 0, len(names))
	fresh := []string{}
	copied := opened.contextFoldedSet()
	for name := range names {
		if name == ".paragit" || strings.HasPrefix(name, ".paragit/") || name == ".git" || strings.HasPrefix(name, ".git/") {
			continue
		}
		if _, isContext := copied[foldCasePath(name)]; isContext {
			// A private copy of agent instructions, not source.
			continue
		}
		mapped := false
		foldedName := foldCasePath(name)
		for _, mapping := range opened.snapshot.Manifest.Mappings {
			foldedMap := foldCasePath(mapping.Path)
			if foldedName == foldedMap || strings.HasPrefix(foldedName, foldedMap+"/") {
				mapped = true
				break
			}
		}
		if mapped {
			continue
		}
		if err := fsops.ValidateSourcePath(name); err != nil {
			return nil, err
		}
		eligible = append(eligible, name)
		if _, known := opened.snapshot.Baseline.Files[name]; !known {
			fresh = append(fresh, name)
		}
	}
	// New files follow the same line-ending rules a committed file would.
	opened.hints = map[string]string{}
	if len(fresh) > 0 {
		plan, planErr := e.attributePlan(ctx, opened.snapshot.Manifest.SyncedCommit, fresh, false)
		if planErr != nil {
			return nil, planErr
		}
		for _, name := range fresh {
			opened.hints[name] = plan.rule(name)
		}
	}
	// Reading and hashing is latency-bound on slow filesystems, so it overlaps.
	versions := make([]model.FileVersion, len(eligible))
	if err := fsops.Parallel(ctx, len(eligible), func(index int) error {
		version, readErr := state.ReadVersionOnly(opened.root, eligible[index], opened.baselineFor(eligible[index]), opened.snapshot.Manifest.RespectExecutableBits)
		versions[index] = version
		return readErr
	}); err != nil {
		return nil, err
	}
	current := make(map[string]model.FileVersion, len(eligible))
	for index, name := range eligible {
		current[name] = versions[index]
	}
	liveNames := []string{}
	for name, version := range current {
		if version.Exists() {
			liveNames = append(liveNames, name)
		}
	}
	sort.Strings(liveNames)
	if err := validatePortableNames(liveNames); err != nil {
		return nil, err
	}
	return current, nil
}
func changes(base, current map[string]model.FileVersion) []Change {
	keys := map[string]bool{}
	for name := range base {
		keys[name] = true
	}
	for name := range current {
		keys[name] = true
	}
	result := []Change{}
	for name := range keys {
		before, after := base[name], current[name]
		if before.Equal(after) {
			continue
		}
		kind := "modified"
		if !before.Exists() {
			kind = "added"
		} else if !after.Exists() {
			kind = "deleted"
		} else if before.Kind != after.Kind {
			kind = "type-changed"
		}
		result = append(result, Change{name, kind})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result
}
func (e *Engine) Status(ctx context.Context, name string) (Report, error) {
	report := Report{Command: "status"}
	opened, err := e.openLane(ctx, name)
	if err != nil {
		report.Workspace = e.missingView(name, err)
		return report, err
	}
	defer opened.close()
	candidates, err := e.candidates(ctx, opened)
	if err != nil {
		return report, err
	}
	current, err := e.scanCandidates(ctx, opened, candidates)
	if err != nil {
		return report, err
	}
	report.Workspace = view(opened.snapshot)
	report.Generation = opened.snapshot.Manifest.Generation
	report.Changes = changes(opened.snapshot.Baseline.Files, current)
	report.Conflicts = opened.snapshot.Conflicts
	report.Message = "Status describes source changes, not build success or integration."
	report.Warnings, err = e.sharedWarnings(ctx, opened, candidates)
	if err != nil {
		return report, err
	}
	if len(report.Conflicts) > 0 {
		report.ExitCode = 1
	}
	return report, nil
}
func (e *Engine) List(ctx context.Context) (Report, error) {
	report := Report{Command: "list", Workspaces: []WorkspaceView{}}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	directory := filepath.Join(e.WorkRoot, ".paragit-registry")
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return report, nil
	}
	if err != nil {
		return report, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".json")
		record, readErr := e.readRegistration(name)
		var foreign foreignLane
		if errors.As(readErr, &foreign) {
			// Several repositories may share one root; list shows this one's lanes.
			continue
		}
		if readErr != nil {
			return report, readErr
		}
		report.Workspaces = append(report.Workspaces, e.listView(record))
	}
	return report, nil
}
func Locate(directory string) (model.Manifest, error) {
	current, err := canonical(directory)
	if err != nil {
		return model.Manifest{}, err
	}
	for {
		root, openErr := fsops.OpenRoot(current)
		if openErr != nil {
			return model.Manifest{}, openErr
		}
		s, loadErr := state.New(root).Load()
		root.Close()
		if loadErr == nil {
			if s.Manifest.WorkspacePath != current {
				return model.Manifest{}, model.Fail(3, "ownership-mismatch", "Workspace was moved outside its registration")
			}
			return s.Manifest, nil
		}
		if !os.IsNotExist(loadErr) {
			return model.Manifest{}, loadErr
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return model.Manifest{}, model.Fail(3, "not-in-workspace", "No ParaGit lane was found in this directory or its ancestors")
}

func (e *Engine) candidates(ctx context.Context, opened *lane) ([]string, error) {
	excluded := make([]string, 0, len(opened.snapshot.Manifest.Mappings))
	for _, mapping := range opened.snapshot.Manifest.Mappings {
		excluded = append(excluded, mapping.Path)
	}
	return e.Repository.Candidates(ctx, opened.root.Path, excluded...)
}
