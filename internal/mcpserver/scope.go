package mcpserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"paragit/internal/fsops"
	"paragit/internal/model"
	"paragit/internal/settings"
	"paragit/internal/workspace"
)

func directoryScope(ctx context.Context, directory string, scope Scope) (Scope, error) {
	directory, err := fsops.NormalizeInput(ctx, directory)
	if err != nil {
		return Scope{}, err
	}
	if !filepath.IsAbs(directory) || scope.Repo != "" || scope.Root != "" || scope.WorkRoot != "" {
		return Scope{}, model.Fail(2, "invalid-directory-scope", "Pass an absolute directory alone, or use repo/root explicitly")
	}
	manifest, err := workspace.Locate(directory)
	if err == nil {
		return Scope{Repo: manifest.RepositoryRoot, Root: manifest.WorkRoot}, nil
	}
	var failure *model.Failure
	if errors.As(err, &failure) && failure.Code == "not-in-workspace" {
		return Scope{Repo: directory}, nil
	}
	return Scope{}, err
}

func (s *Server) selectScope(ctx context.Context, scope Scope, optional bool) (*Server, error) {
	// Either platform's spelling of a path is accepted; work in this one's.
	var err error
	if scope.Repo, err = fsops.NormalizeInput(ctx, scope.Repo); err != nil {
		return nil, err
	}
	if scope.Root, err = fsops.NormalizeInput(ctx, scope.Root); err != nil {
		return nil, err
	}
	if scope.WorkRoot, err = fsops.NormalizeInput(ctx, scope.WorkRoot); err != nil {
		return nil, err
	}
	if scope.Root != "" && scope.WorkRoot != "" && rootKey(scope.Root) != rootKey(scope.WorkRoot) {
		return nil, model.Fail(2, "invalid-scope", "Pass root or workRoot, not two different lane roots")
	}
	if scope.Root == "" {
		scope.Root = scope.WorkRoot
	}
	if scope.Repo == "" && scope.Root == "" && s.engine != nil {
		return s, nil
	}
	repo := scope.Repo
	if repo == "" && s.engine != nil {
		repo = s.engine.Repository.Root
	}
	if repo == "" {
		if optional && scope.Root == "" {
			return s, nil
		}
		return nil, model.Fail(2, "repository-required", "Pass repo as the absolute checkout path to paragit_bootstrap, then retain the returned repo/root scope for lane calls")
	}
	if !filepath.IsAbs(repo) || (scope.Root != "" && !filepath.IsAbs(scope.Root)) {
		return nil, model.Fail(2, "absolute-scope-required", "repo and root must be absolute local paths")
	}
	engine, err := workspace.New(ctx, repo, scope.Root)
	if err != nil {
		return nil, err
	}
	// A repository can carry its own lane root and owner configuration.
	project, err := projectSettings(s.opts.Settings, engine.Repository.CommonDir)
	if err != nil {
		return nil, err
	}
	sameDefault := false
	if s.engine != nil {
		selectedInfo, err := os.Stat(engine.Repository.Root)
		if err != nil {
			return nil, err
		}
		defaultInfo, err := os.Stat(s.engine.Repository.Root)
		if err != nil {
			return nil, err
		}
		sameDefault = os.SameFile(selectedInfo, defaultInfo)
	}
	if scope.Root == "" {
		root := ""
		if sameDefault {
			root = s.engine.WorkRoot
		} else if project.Entry(settings.Root).Source == "project" {
			root = project.String(settings.Root)
		} else if s.opts.Root != "" {
			parent := s.opts.Root
			if s.engine != nil {
				parent = filepath.Dir(s.engine.WorkRoot)
			}
			identity := engine.Repository.CommonDir + "\x00" + engine.Repository.Root
			root = filepath.Join(parent, filepath.Base(engine.Repository.Root)+"-"+model.Hash([]byte(identity))[:12])
		}
		if root != "" {
			engine, err = workspace.New(ctx, repo, root)
			if err != nil {
				return nil, err
			}
		}
	}
	engine.SetSettings(project)
	selected := &Server{engine: engine, opts: s.opts}
	if sameDefault {
		selected.configData, selected.configErr = s.configData, s.configErr
	} else if project.Entry(settings.Config).Source == "project" {
		selected.opts.ConfigPath, selected.configData, selected.configErr = readOwnerConfig(project.String(settings.Config))
	}
	return selected, nil
}

func rootKey(root string) string {
	root = filepath.Clean(root)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		root = strings.ToLower(root)
	}
	return root
}

func (s *Server) beginMutation(root string) bool {
	s.writer.Lock()
	defer s.writer.Unlock()
	key := rootKey(root)
	if s.activeRoots[key] {
		return false
	}
	if s.activeRoots == nil {
		s.activeRoots = make(map[string]bool)
	}
	s.activeRoots[key] = true
	return true
}

func (s *Server) endMutation(root string) {
	s.writer.Lock()
	defer s.writer.Unlock()
	delete(s.activeRoots, rootKey(root))
}
