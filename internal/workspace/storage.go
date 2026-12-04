package workspace

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"paragit/internal/fsops"
	"paragit/internal/model"
	"paragit/internal/state"
)

// Share registers an explicitly trusted, cooperative dependency directory. It
// never copies a dependency tree or claims that a writable link is read-only.
func (e *Engine) Share(ctx context.Context, name, relative, target, identity string, trust, dryRun bool) (Report, error) {
	report := Report{Command: "share"}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if err := fsops.ValidateSourcePath(relative); err != nil {
		return report, err
	}
	if !trust || strings.TrimSpace(identity) == "" {
		return report, model.Fail(2, "shared-storage-consent-required", "Specify --trust-shared and a nonempty --dependency-identity describing the prepared dependency environment")
	}
	absolute, err := filepath.Abs(target)
	if err != nil {
		return report, err
	}
	absolute, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return report, err
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return report, err
	}
	if !info.IsDir() {
		return report, model.Fail(3, "dependency-target-not-directory", "The shared dependency target must be an existing directory")
	}
	if containsPath(e.WorkRoot, absolute) || containsPath(absolute, e.WorkRoot) || containsPath(absolute, e.Repository.Root) {
		return report, model.Fail(3, "dependency-target-inside-workspaces", "Dependency targets must be outside the managed workspace root and cannot contain it or the source checkout")
	}
	opened, err := e.openLane(ctx, name)
	if err != nil {
		return report, err
	}
	defer opened.close()
	if !dryRun {
		lock, lockErr := e.lockLaneMutation(ctx, opened)
		if lockErr != nil {
			return report, lockErr
		}
		defer lock.Close()
	}
	if opened.snapshot.Manifest.Phase != "ready" {
		return report, model.Fail(3, "workspace-not-ready", "Finish recovery before changing dependency mappings")
	}
	for source := range opened.snapshot.Baseline.Files {
		if source == relative || strings.HasPrefix(source, relative+"/") || strings.HasPrefix(relative, source+"/") {
			return report, model.Fail(3, "mapping-overlaps-source", "Dependency mappings cannot overlap tracked source: "+source)
		}
	}
	for _, mapping := range opened.snapshot.Manifest.Mappings {
		if mapping.Path == relative || strings.HasPrefix(mapping.Path, relative+"/") || strings.HasPrefix(relative, mapping.Path+"/") {
			return report, model.Fail(3, "mapping-overlap", "A managed mapping already overlaps this path")
		}
	}
	if _, err = opened.root.Lstat(relative); err == nil {
		return report, model.Fail(3, "mapping-destination-exists", "The destination already exists; ParaGit will not replace or copy it")
	} else if !os.IsNotExist(err) {
		return report, err
	}
	candidates, err := e.candidates(ctx, opened)
	if err != nil {
		return report, err
	}
	observed, err := dependencyInputs(ctx, opened, candidates)
	if err != nil {
		return report, err
	}
	inputs := make(map[string]string, len(observed))
	for name, input := range observed {
		inputs[name] = input.digest
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	fingerprintBytes, err := json.Marshal(struct {
		Inputs             map[string]string
		Platform, Identity string
	}{inputs, platform, identity})
	if err != nil {
		return report, err
	}
	mapping := model.Mapping{Path: relative, Target: absolute, Strategy: fsops.DirectoryLinkStrategy, Protection: "cooperative-writable", Inputs: inputs, Platform: platform, DependencyIdentity: identity, Fingerprint: model.Hash(fingerprintBytes)}
	report.Plan = &Plan{Action: "share", Files: []string{relative}, Effects: []string{"Create one managed directory link; no dependency files are copied", "Record declared dependency identity and current manifest/lockfile fingerprints"}}
	report.Warnings = []string{"This is a writable shared directory, not a security boundary. Both lanes and the source may affect the same files.", "The declared dependency identity is owner-supplied. ParaGit detects input drift but does not certify package-manager ABI compatibility."}
	if dryRun {
		report.Message = "Shared dependency mapping planned; no link or metadata was created."
		return report, nil
	}
	next := newGeneration(opened.snapshot)
	next.Manifest.Mappings = append(next.Manifest.Mappings, mapping)
	sort.Slice(next.Manifest.Mappings, func(i, j int) bool { return next.Manifest.Mappings[i].Path < next.Manifest.Mappings[j].Path })
	transaction, err := opened.store.Begin(next)
	if err != nil {
		return report, err
	}
	body := []byte(absolute)
	if err = transaction.Add(relative, model.FileVersion{Kind: model.Missing}, model.Version(model.Symlink, 0120000, body), body, true); err != nil {
		return report, err
	}
	if err = transaction.Prepare(ctx); err != nil {
		return report, err
	}
	if err = transaction.Apply(ctx); err != nil {
		return report, fmt.Errorf("dependency link could not be created; no copy fallback was attempted; recover the owned journal before continuing: %w", err)
	}
	report.Workspace = view(next)
	report.Generation = next.Manifest.Generation
	report.Message = "Managed shared dependency link created; no dependency tree was copied."
	return report, nil
}

// Unshare removes only the owned link. It never traverses the dependency target.
func (e *Engine) Unshare(ctx context.Context, name, relative string, dryRun bool) (Report, error) {
	report := Report{Command: "unshare"}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if err := fsops.ValidateSourcePath(relative); err != nil {
		return report, err
	}
	opened, err := e.openLane(ctx, name)
	if err != nil {
		return report, err
	}
	defer opened.close()
	if !dryRun {
		lock, lockErr := e.lockLaneMutation(ctx, opened)
		if lockErr != nil {
			return report, lockErr
		}
		defer lock.Close()
	}
	index := -1
	for candidate, mapping := range opened.snapshot.Manifest.Mappings {
		if mapping.Path == relative {
			index = candidate
			break
		}
	}
	if index < 0 {
		return report, model.Fail(3, "mapping-not-owned", "No owned dependency mapping exists at this path")
	}
	mapping := opened.snapshot.Manifest.Mappings[index]
	actual, err := opened.root.Readlink(relative)
	if err != nil {
		return report, err
	}
	if actual != mapping.Target {
		return report, model.Fail(3, "mapping-retargeted", "The mapping target changed; nothing was removed")
	}
	if dryRun {
		report.Message = "Would remove the owned link only; the target directory is untouched."
		report.Plan = &Plan{Action: "unshare", Files: []string{relative}}
		return report, nil
	}
	next := newGeneration(opened.snapshot)
	next.Manifest.Mappings = append(next.Manifest.Mappings[:index], next.Manifest.Mappings[index+1:]...)
	transaction, err := opened.store.Begin(next)
	if err != nil {
		return report, err
	}
	before := model.Version(model.Symlink, 0120000, []byte(actual))
	if err = transaction.Add(relative, before, model.FileVersion{Kind: model.Missing}, nil, false); err != nil {
		return report, err
	}
	if err = transaction.Prepare(ctx); err != nil {
		return report, err
	}
	if err = transaction.Apply(ctx); err != nil {
		return report, err
	}
	report.Workspace = view(next)
	report.Generation = next.Manifest.Generation
	report.Message = "Owned dependency link removed; the shared directory was not traversed or deleted."
	return report, nil
}

func containsPath(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

func dependencyFile(name string) bool {
	base := path.Base(name)
	switch strings.ToLower(base) {
	case "package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml", "pnpm-workspace.yaml", ".npmrc", "go.mod", "go.sum", "go.work", "go.work.sum", "packages.config", "packages.lock.json", "global.json", "nuget.config", "pyproject.toml", "poetry.lock", "uv.lock", "pipfile", "pipfile.lock", "cargo.toml", "cargo.lock", "gemfile", "gemfile.lock", "composer.json", "composer.lock", "pom.xml", "build.gradle", "build.gradle.kts", "gradle.lockfile":
		return true
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".csproj", ".fsproj", ".vbproj", ".props", ".targets":
		return true
	}
	return strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt")
}

type dependencyInput struct {
	digest, raw string
	uncertain   bool
}

func dependencyInputs(ctx context.Context, opened *lane, candidates []string) (map[string]dependencyInput, error) {
	inputs := make(map[string]dependencyInput)
	names := map[string]bool{}
	for name := range opened.snapshot.Baseline.Files {
		names[name] = true
	}
	for _, name := range candidates {
		names[name] = true
	}
	customMSBuild := false
	for name := range names {
		switch strings.ToLower(path.Ext(name)) {
		case ".props", ".targets":
			customMSBuild = true
		}
	}
	for name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		baseline := opened.snapshot.Baseline.Files[name]
		if !dependencyFile(name) {
			continue
		}
		current, body, err := state.ReadVersion(opened.root, name, baseline, opened.snapshot.Manifest.RespectExecutableBits)
		if err != nil {
			return nil, err
		}
		if !current.Exists() {
			inputs[name] = dependencyInput{digest: "missing", raw: "missing"}
			continue
		}
		input := dependencyInput{digest: current.Hash, raw: current.Hash}
		switch strings.ToLower(path.Ext(name)) {
		case ".fsproj", ".vbproj":
			input.uncertain = true
		case ".csproj":
			input.uncertain = true
			if !customMSBuild && current.Kind == model.Regular {
				if digest, ok := legacyProjectFingerprint(body); ok {
					input.digest, input.uncertain = digest, false
				}
			}
		}
		inputs[name] = input
	}
	return inputs, nil
}

func (e *Engine) SharedWarnings(ctx context.Context, name string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opened, err := e.openLane(ctx, name)
	if err != nil {
		return nil, err
	}
	defer opened.close()
	if len(opened.snapshot.Manifest.Mappings) == 0 {
		return nil, nil
	}
	candidates, err := e.candidates(ctx, opened)
	if err != nil {
		return nil, err
	}
	return e.sharedWarnings(ctx, opened, candidates)
}

func (e *Engine) sharedWarnings(ctx context.Context, opened *lane, candidates []string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(opened.snapshot.Manifest.Mappings) == 0 {
		return nil, nil
	}
	inputs, err := dependencyInputs(ctx, opened, candidates)
	if err != nil {
		return nil, err
	}
	warnings := []string{}
	for _, mapping := range opened.snapshot.Manifest.Mappings {
		actualTarget, linkErr := opened.root.Readlink(mapping.Path)
		if linkErr != nil || actualTarget != mapping.Target {
			warnings = append(warnings, "Dependency mapping "+mapping.Path+" is missing, inaccessible or retargeted; repair or unshare it before building.")
		}
		if mapping.Platform != runtime.GOOS+"/"+runtime.GOARCH {
			warnings = append(warnings, "Dependency mapping "+mapping.Path+" records a different platform ("+mapping.Platform+"); verify the shared environment before building. ParaGit leaves the link attached.")
		}
		var changed, uncertain []string
		for name, input := range inputs {
			recorded := mapping.Inputs[name]
			if recorded == input.digest || recorded == input.raw {
				continue
			}
			if recorded != "" && strings.HasPrefix(input.digest, "msbuild-source-v1:") {
				// An older mapping stored whole-file hashes. Only project it
				// if the original bytes can be recovered from the pinned baseline.
				base := opened.snapshot.Baseline.Files[name]
				if recorded == base.Hash && base.ObjectID != "" {
					if body, readErr := opened.objects.Read(base.ObjectID); readErr == nil && model.Hash(body) == recorded {
						if digest, ok := legacyProjectFingerprint(body); ok && digest == input.digest {
							continue
						}
					} else if ctx.Err() != nil {
						return nil, ctx.Err()
					}
				}
			}
			if input.uncertain {
				uncertain = append(uncertain, name)
			} else {
				changed = append(changed, name)
			}
		}
		for name := range mapping.Inputs {
			if _, present := inputs[name]; !present {
				changed = append(changed, name)
			}
		}
		if len(changed) != 0 {
			sort.Strings(changed)
			warnings = append(warnings, "Dependency mapping "+mapping.Path+" may be stale: recorded dependency inputs changed ("+strings.Join(changed, ", ")+"). Verify the shared environment before building. ParaGit leaves the link attached.")
		}
		if len(uncertain) != 0 {
			sort.Strings(uncertain)
			warnings = append(warnings, "Dependency mapping "+mapping.Path+" has project changes whose dependency impact could not be determined ("+strings.Join(uncertain, ", ")+"). Verify the shared environment before building. ParaGit leaves the link attached.")
		}
	}
	return warnings, nil
}
