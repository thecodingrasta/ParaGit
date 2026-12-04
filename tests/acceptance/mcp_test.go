package acceptance

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"paragit/internal/mcpserver"
	"paragit/internal/model"
	"paragit/internal/state"
	"paragit/internal/testutil"
)

func startMCP(t *testing.T, repo, root string) *mcp.ClientSession {
	t.Helper()
	return startMCPArgs(t, "--repo", repo, "--root", root, "--max-lanes", "5")
}

func TestMCPCreateToolDeadlineLeavesRecoverableJournal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the deterministic Git pipe gate uses a Unix executable script")
	}
	repo := testutil.NewRepository(t)
	repo.Write(".gitattributes", "* text eol=crlf\n")
	repo.Write("A/A.csproj", "<Project/>\n")
	repo.Write("A/source.txt", "first\nsecond\n")
	repo.Commit("deadline fixture")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(repo.Parent, "lanes")
	gate := filepath.Join(repo.Parent, "cat-file-reached-journal")
	journal := filepath.Join(root, "deadline", state.JournalPath)
	steadyGate := filepath.Join(repo.Parent, "existing-lane-reached-journal")
	steadyJournal := filepath.Join(root, "steady", state.JournalPath)
	armSteady := filepath.Join(repo.Parent, "arm-existing-lane")
	shim := filepath.Join(repo.Parent, "git-deadline-fixture")
	const script = `#!/bin/sh
case " $* " in
    *" cat-file --batch "*)
        if { [ -f "$WC_TEST_JOURNAL" ] && mkdir "$WC_TEST_GATE" 2>/dev/null; } ||
           { [ -f "$WC_TEST_ARM_STEADY" ] && [ -f "$WC_TEST_STEADY_JOURNAL" ] && mkdir "$WC_TEST_STEADY_GATE" 2>/dev/null; }; then
            while IFS= read -r object; do :; done
            exit 0
        fi
        ;;
esac
exec "$WC_TEST_REAL_GIT" "$@"
`
	if err = os.WriteFile(shim, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PARAGIT_GIT", shim)
	t.Setenv("WC_TEST_REAL_GIT", realGit)
	t.Setenv("WC_TEST_JOURNAL", journal)
	t.Setenv("WC_TEST_GATE", gate)
	t.Setenv("WC_TEST_ARM_STEADY", armSteady)
	t.Setenv("WC_TEST_STEADY_JOURNAL", steadyJournal)
	t.Setenv("WC_TEST_STEADY_GATE", steadyGate)
	session := startMCPArgs(t, "--repo", repo.Path, "--root", root, "--tool-timeout", "10s")
	peer := startMCP(t, repo.Path, root)
	create := func(name string) mcpserver.Create {
		return mcpserver.Create{
			Mutation: mcpserver.Mutation{Lane: mcpserver.Lane{Name: name}},
			Projects: []string{"A"}, AllowTempRoot: true,
		}
	}
	mcpCall(t, peer, "create", create("steady"), 0)
	type reply struct {
		result *mcp.CallToolResult
		err    error
	}
	done := make(chan reply, 1)
	go func() {
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "paragit_create",
			Arguments: create("deadline"),
		})
		done <- reply{result, err}
	}()
	watch, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err = os.Stat(gate); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case response := <-done:
			t.Fatalf("create returned before the journalled Git read: %+v, %v", response.result, response.err)
		case <-watch.Done():
			t.Fatal("create did not reach the journalled Git read")
		case <-ticker.C:
		}
	}
	mcpCall(t, peer, "status", map[string]any{"name": "steady"}, 0)
	busy := mcpCall(t, peer, "recover", map[string]any{"name": "deadline", "dryRun": false}, 3)
	if busy.Error == nil || busy.Error.Code != "workspace-busy" {
		t.Fatalf("a competing process did not observe the writer lock: %+v", busy)
	}
	response := <-done
	if response.err != nil {
		t.Fatal(response.err)
	}
	body, err := json.Marshal(response.result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out mcpserver.Output
	if err = json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out.ExitCode != 3 {
		t.Fatalf("deadline exit: %+v", out)
	}
	if out.Error == nil || out.Error.Code != "cancelled" || !strings.Contains(out.Error.Suggestion, "paragit_recover") ||
		out.Report == nil || out.Report.Workspace == nil || out.Report.Workspace.Phase != "creating" {
		t.Fatalf("deadline did not describe recoverable work: %+v", out)
	}
	if _, err = os.Stat(journal); err != nil {
		t.Fatalf("deadline discarded the journal: %v", err)
	}
	mcpCall(t, session, "recover", map[string]any{"name": "deadline", "dryRun": false}, 0)
	mcpCall(t, peer, "status", map[string]any{"name": "steady"}, 0)
	result, err := os.ReadFile(filepath.Join(root, "deadline", "A", "source.txt"))
	if err != nil || string(result) != "first\r\nsecond\r\n" {
		t.Fatalf("recovery wrote %q: %v", result, err)
	}

	repo.Write("A/source.txt", "advanced\n")
	repo.Commit("advance existing lane")
	if err = os.WriteFile(armSteady, nil, 0600); err != nil {
		t.Fatal(err)
	}
	steady := map[string]any{"name": "steady", "dryRun": false}
	syncResult := mcpCall(t, session, "sync", steady, 3)
	if syncResult.Error == nil || syncResult.Error.Code != "cancelled" {
		t.Fatalf("existing-lane timeout lost its cancellation: %+v", syncResult)
	}
	if _, err = os.Stat(steadyGate); err != nil {
		t.Fatalf("sync did not block after persisting its journal: %v", err)
	}
	mcpCall(t, peer, "recover", steady, 0)
	result, err = os.ReadFile(filepath.Join(root, "steady", "A", "source.txt"))
	if err != nil || string(result) != "advanced\r\n" {
		t.Fatalf("sync recovery wrote %q: %v", result, err)
	}
}

func startMCPArgs(t *testing.T, args ...string) *mcp.ClientSession {
	t.Helper()
	return startMCPCommand(t, exec.Command(executable, append([]string{"mcp"}, args...)...))
}

func startMCPCommand(t *testing.T, cmd *exec.Cmd) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	recordCommand("mcp")
	cmd.Stderr = os.Stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "paragit-acceptance", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestPluginUninstallPreservesUnmergedLanes(t *testing.T) {
	for name, config := range map[string]string{
		"portable":    "plugin/mcp.json",
		"antigravity": "adapters/antigravity/mcp_config.json",
	} {
		t.Run(name, func(t *testing.T) {
			r := testutil.NewRepository(t)
			r.Write("A/A.csproj", "<Project/>\n")
			r.Write("A/source.txt", "committed\n")
			r.Commit("base")
			host := filepath.Join(r.Parent, "host-owned-plugin")
			install := filepath.Join(host, "install")
			data := filepath.Join(host, "data")
			filename := filepath.Join("..", "..", "agent-distribution", "paragit", filepath.FromSlash(config))
			body, err := os.ReadFile(filename)
			if err != nil {
				t.Fatal(err)
			}
			var manifest struct {
				MCPServers map[string]struct {
					Command string   `json:"command"`
					Args    []string `json:"args"`
				} `json:"mcpServers"`
			}
			if err := json.Unmarshal(body, &manifest); err != nil {
				t.Fatal(err)
			}
			server := manifest.MCPServers["paragit"]
			if server.Command != "paragit" || len(server.Args) == 0 || server.Args[0] != "mcp" {
				t.Fatalf("unexpected stdio configuration: %+v", server)
			}
			launch := func() *mcp.ClientSession {
				t.Helper()
				for _, directory := range []string{install, data} {
					if err := os.MkdirAll(directory, 0700); err != nil {
						t.Fatal(err)
					}
				}
				expand := strings.NewReplacer("${PLUGIN_ROOT}", install, "${PLUGIN_DATA}", data)
				args := make([]string, len(server.Args))
				for i, arg := range server.Args {
					args[i] = expand.Replace(arg)
				}
				cmd := exec.Command(executable, args...)
				cmd.Dir = install
				cmd.Env = append(os.Environ(), "PLUGIN_ROOT="+install, "PLUGIN_DATA="+data)
				return startMCPCommand(t, cmd)
			}
			session := launch()
			boot := mcpCall(t, session, "bootstrap", map[string]any{"directory": r.Path}, 0)
			created := mcpCall(t, session, "create", map[string]any{
				"repo": boot.Scope.Repo, "root": boot.Scope.Root, "name": "unfinished",
				"projects": []string{"A"}, "dryRun": false,
			}, 0)
			edit := filepath.Join(created.Report.Workspace.Path, "A", "source.txt")
			if err := os.WriteFile(edit, []byte("unmerged edit\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := session.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(host); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(edit); err != nil || string(got) != "unmerged edit\n" {
				t.Fatalf("simulated uninstall lost lane edit: %q, %v", got, err)
			}
			session = launch()
			after := mcpCall(t, session, "bootstrap", map[string]any{"directory": r.Path}, 0)
			if after.Scope == nil || *after.Scope != *boot.Scope {
				t.Fatalf("reinstall changed lane scope: before %+v, after %+v", boot.Scope, after.Scope)
			}
			status := mcpCall(t, session, "status", map[string]any{
				"repo": after.Scope.Repo, "root": after.Scope.Root, "name": "unfinished",
			}, 0)
			if len(status.Report.Changes) != 1 || status.Report.Changes[0].Path != "A/source.txt" {
				t.Fatalf("reinstalled plugin lost lane status: %+v", status.Report.Changes)
			}
		})
	}
}

func TestMCPMultipleRepositoriesAndDirectoryOnboarding(t *testing.T) {
	parent := t.TempDir()
	session := startMCPArgs(t, "--root", parent, "--max-lanes", "5")
	mcpCall(t, session, "doctor", map[string]any{}, 0)
	mcpCall(t, session, "bootstrap", map[string]any{}, 2)
	var workers sync.WaitGroup
	for i := 0; i < 3; i++ {
		r := testutil.NewRepository(t)
		r.Write("go.mod", "module fixture\n\ngo 1.27.4\n")
		r.Write("value.go", "package fixture\nfunc Value() int { return 1 }\n")
		r.Write("value_test.go", "package fixture\nimport \"testing\"\nfunc TestValue(t *testing.T) { if Value() != 2 { t.Fatal(Value()) } }\n")
		r.Commit("offline repository")
		head, index := r.Git("rev-parse", "HEAD"), r.Git("ls-files", "--stage")
		boot := mcpCall(t, session, "bootstrap", map[string]any{"directory": r.Path}, 0)
		root := boot.Scope.Root
		if i == 2 {
			root = filepath.Join(r.Parent, "override")
		}
		args := map[string]any{"repo": r.Path, "root": root, "name": "worker", "projects": []string{"go.mod"}, "dryRun": true}
		mcpCall(t, session, "create", args, 0)
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatal("preview persisted a root", err)
		}
		args["dryRun"] = false
		created := mcpCall(t, session, "create", args, 0)
		lane := created.Report.Workspace.Path
		laneInfo := mcpCall(t, session, "bootstrap", map[string]any{"directory": lane}, 0)
		if laneInfo.Context.Lane.Name != "worker" || laneInfo.Scope.Root != root || laneInfo.Scope.Repo != r.Path {
			t.Fatal("lane entry lost scope", laneInfo)
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := os.WriteFile(filepath.Join(lane, "value.go"), []byte("package fixture\nfunc Value() int { return 2 }\n"), 0644); err != nil {
				t.Error(err)
				return
			}
			validationCtx, cancelValidation := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancelValidation()
			cmd := exec.CommandContext(validationCtx, "go", "test", "./...")
			cmd.Dir = lane
			cmd.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0")
			if body, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("lane validation: %v %s", err, body)
				return
			}
			scope := map[string]any{"repo": r.Path, "root": root, "name": "worker", "dryRun": false}
			mcpCall(t, session, "sync", scope, 4)
			review := mcpCall(t, session, "review", scope, 0)
			if review.Report.Review == nil || review.Report.Review.ID == "" {
				t.Error("review handoff missing")
			}
			body, err := os.ReadFile(filepath.Join(r.Path, "value.go"))
			if err != nil || string(body) != "package fixture\nfunc Value() int { return 1 }\n" || r.Git("rev-parse", "HEAD") != head || r.Git("ls-files", "--stage") != index {
				t.Error("source checkout mutated", err)
			}
		}()
	}
	workers.Wait()
}
func mcpCall(t *testing.T, session *mcp.ClientSession, tool string, args any, want int) mcpserver.Output {
	t.Helper()
	if tool == "create" {
		if m, ok := args.(map[string]any); ok {
			if _, has := m["allowTempRoot"]; !has {
				copyMap := make(map[string]any, len(m)+1)
				for k, v := range m {
					copyMap[k] = v
				}
				copyMap["allowTempRoot"] = true
				args = copyMap
			}
		}
	}
	return mcpCallExact(t, session, tool, args, want)
}

func mcpCallExact(t *testing.T, session *mcp.ClientSession, tool string, args any, want int) mcpserver.Output {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "paragit_" + tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	body, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out mcpserver.Output
	if err = json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out.ExitCode != want || out.SchemaVersion != 1 || result.IsError != (want != 0 && want != 4) {
		t.Fatalf("%s wanted %d: %s", tool, want, body)
	}
	return out
}

func TestMCPThreeWorkersValidateAndHandOffReviews(t *testing.T) {
	r := testutil.NewRepository(t)
	r.Write("AGENTS.md", "Keep consumer instructions.\n")
	for i := 1; i <= 25; i++ {
		p := fmt.Sprintf("projects/p%02d", i)
		r.Write(p+"/go.mod", fmt.Sprintf("module fixture/p%02d\n\ngo 1.23.0\n", i))
		r.Write(p+"/value.go", "package fixture\nfunc Value() int { return 1 }\n")
		r.Write(p+"/value_test.go", "package fixture\nimport \"testing\"\nfunc TestValue(t *testing.T) { if Value() < 1 { t.Fatal(\"invalid\") } }\n"+strings.Repeat("// Small offline fixture source.\n", 256))
	}
	r.Commit("25 offline projects")
	head := r.Git("rev-parse", "HEAD")
	symbolic := r.Git("symbolic-ref", "HEAD")
	r.Write("dirty.txt", "human untracked\n")
	r.Write("AGENTS.md", "Human unstaged instructions\n")
	index := r.Git("ls-files", "--stage")
	dirty := r.Git("status", "--porcelain=v1")
	root := filepath.Join(r.Parent, "lanes")
	session := startMCP(t, r.Path, root)
	boot := mcpCall(t, session, "bootstrap", map[string]any{"limit": 10}, 0)
	if boot.Pages["projects"].Total != 25 || boot.Pages["projects"].NextOffset != 10 {
		t.Fatal("catalog pagination missing", boot.Pages)
	}
	if session.InitializeResult().ProtocolVersion != "2026-07-28" {
		t.Fatal("current protocol not negotiated", session.InitializeResult().ProtocolVersion)
	}
	paths := map[string]string{}
	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("worker-%d", i)
		project := fmt.Sprintf("projects/p%02d", i)
		mcpCall(t, session, "create", map[string]any{"name": name, "projects": []string{project}, "dryRun": true}, 0)
		out := mcpCall(t, session, "create", map[string]any{"name": name, "projects": []string{project}, "dryRun": false}, 0)
		paths[name] = out.Report.Workspace.Path
		if _, err := os.Stat(filepath.Join(paths[name], ".git")); !os.IsNotExist(err) {
			t.Fatal("lane has Git metadata")
		}
		if _, err := os.Stat(filepath.Join(paths[name], "projects", "p25")); !os.IsNotExist(err) {
			t.Fatal("excluded project copied")
		}
		c := mcpCall(t, session, "lane_context", map[string]any{"name": name}, 0)
		if c.Context.Lane.Path != paths[name] || len(c.Context.Validation) != 1 {
			t.Fatal("worker bootstrap missing")
		}
		if i == 1 || i == 3 {
			logLaneStorage(t, root, i)
		}
	}
	for i := 4; i <= 5; i++ {
		name := fmt.Sprintf("idle-%d", i)
		mcpCall(t, session, "create", map[string]any{"name": name, "projects": []string{fmt.Sprintf("projects/p%02d", i)}, "dryRun": false}, 0)
	}
	logLaneStorage(t, root, 5)
	var workers sync.WaitGroup
	for i := 1; i <= 3; i++ {
		workers.Add(1)
		go func(i int) {
			defer workers.Done()
			name := fmt.Sprintf("worker-%d", i)
			p := filepath.Join(paths[name], "projects", fmt.Sprintf("p%02d", i))
			if err := os.WriteFile(filepath.Join(p, "value.go"), []byte(fmt.Sprintf("package fixture\nfunc Value() int { return %d }\n", i+1)), 0644); err != nil {
				t.Error(err)
				return
			}
			validationCtx, cancelValidation := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancelValidation()
			cmd := exec.CommandContext(validationCtx, "go", "test", "./...")
			cmd.Dir = p
			cmd.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0")
			if body, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("isolated offline validation %d: %v %s", i, err, body)
			}
		}(i)
	}
	workers.Wait()
	// Deliberate overlap between lane one and upstream; the other workers
	// remain independent and are not mutated by its conflict or resolution.
	r.Write("projects/p01/value.go", "package fixture\nfunc Value() int { return 20 }\n")
	r.Git("add", "projects/p01/value.go")
	r.Git("commit", "-m", "human simulated upstream change")
	expectedHead := r.Git("rev-parse", "HEAD")
	expectedIndex := r.Git("ls-files", "--stage")
	out := mcpCall(t, session, "sync", map[string]any{"name": "worker-1", "dryRun": false}, 1)
	if len(out.Report.Conflicts) != 1 {
		t.Fatal("conflict hidden")
	}
	conflict := out.Report.Conflicts[0]
	content := mcpCall(t, session, "content", map[string]any{"name": "worker-1", "token": conflict.ID, "side": "local", "byteLimit": 8}, 0)
	var assembled []byte
	for {
		chunk := content.Report.Content
		data, err := base64.StdEncoding.DecodeString(chunk.Data)
		if err != nil {
			t.Fatal(err)
		}
		assembled = append(assembled, data...)
		if chunk.NextOffset == -1 {
			if model.Hash(assembled) != chunk.SHA256 {
				t.Fatal("content digest mismatch")
			}
			break
		}
		content = mcpCall(t, session, "content", map[string]any{"name": "worker-1", "token": conflict.ID, "side": "local", "byteLimit": 8, "byteOffset": chunk.NextOffset}, 0)
	}
	mcpCall(t, session, "resolve", map[string]any{"name": "worker-1", "path": conflict.Path, "token": conflict.ID, "mode": "local", "dryRun": false}, 0)
	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("worker-%d", i)
		status := mcpCall(t, session, "status", map[string]any{"name": name}, 0)
		if len(status.Report.Changes) != 1 {
			t.Fatal("lost contribution", status.Report)
		}
		review := mcpCall(t, session, "review", map[string]any{"name": name, "worktree": true, "dryRun": false}, 0)
		if review.Report.Review == nil || review.Report.Review.State != "prepared" {
			t.Fatal("review missing")
		}
		if len(review.Report.Review.Files) != 0 {
			t.Fatal("unbounded review inventory exposed")
		}
		cmd := exec.Command("git", "-C", review.Report.Review.Path, "diff", "--cached", "--quiet")
		if err := cmd.Run(); err != nil {
			t.Fatal("review was staged")
		}
		mcpCall(t, session, "destroy", map[string]any{"name": name, "dryRun": true}, 3)
	}
	if r.Git("symbolic-ref", "HEAD") != symbolic || r.Git("status", "--porcelain=v1") != dirty {
		t.Fatal("original human checkout edits changed")
	}
	if r.Git("rev-parse", "HEAD") != expectedHead || r.Git("ls-files", "--stage") != expectedIndex {
		t.Fatal("MCP changed original HEAD or index")
	}
	t.Logf("three retained reviews: allocated file bytes %d; complete scenario allocation %d", measureAllocated(t, filepath.Join(root, ".paragit-reviews")), measureAllocated(t, r.Parent))
	if allocated := measureAllocated(t, r.Parent); allocated > 32<<20 {
		t.Fatalf("scenario exceeds 32 MiB allocated fixture budget: %d", allocated)
	}
	// Upstream advanced only through the explicit fixture commit above.
	if r.Git("rev-parse", "HEAD") == head || r.Git("ls-files", "--stage") == index {
		t.Fatal("fixture upstream commit not established")
	}
	for i := 2; i <= 3; i++ {
		body, err := os.ReadFile(filepath.Join(paths[fmt.Sprintf("worker-%d", i)], "projects", fmt.Sprintf("p%02d", i), "value.go"))
		if err != nil || string(body) != fmt.Sprintf("package fixture\nfunc Value() int { return %d }\n", i+1) {
			t.Fatal("cross-lane source mutation")
		}
	}
	// Only the fixture's human integration advances main; a prepared review
	// itself never cleans the contribution or authorizes destruction.
	for i := 1; i <= 3; i++ {
		file := fmt.Sprintf("projects/p%02d/value.go", i)
		r.Write(file, fmt.Sprintf("package fixture\nfunc Value() int { return %d }\n", i+1))
		r.Git("add", file)
	}
	r.Git("commit", "-m", "human integration of reviewed contributions")
	expectedHead = r.Git("rev-parse", "HEAD")
	expectedIndex = r.Git("ls-files", "--stage")
	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("worker-%d", i)
		mcpCall(t, session, "sync", map[string]any{"name": name, "dryRun": false}, 0)
		status := mcpCall(t, session, "status", map[string]any{"name": name}, 0)
		if len(status.Report.Changes) != 0 {
			t.Fatal("integrated contribution remained dirty")
		}
		mcpCall(t, session, "destroy", map[string]any{"name": name, "dryRun": true}, 0)
		mcpCall(t, session, "destroy", map[string]any{"name": name, "dryRun": false}, 0)
	}
	if r.Git("rev-parse", "HEAD") != expectedHead || r.Git("ls-files", "--stage") != expectedIndex || r.Git("status", "--porcelain=v1") != dirty {
		t.Fatal("sync/cleanup changed human checkout")
	}
}

func measureAllocated(t *testing.T, root string) uint64 {
	t.Helper()
	var total uint64
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			n, err := allocatedFileBytes(name)
			if err != nil {
				return err
			}
			total += n
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return total
}
func logLaneStorage(t *testing.T, root string, count int) {
	t.Helper()
	var source, metadata uint64
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		n, err := allocatedFileBytes(name)
		if err != nil {
			return err
		}
		if strings.Contains(relative, "/.paragit/") || strings.HasPrefix(relative, ".paragit-") {
			metadata += n
		} else {
			source += n
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	copies := filepath.Join(filepath.Dir(root), fmt.Sprintf("ordinary-copies-%d", count))
	if err = os.Mkdir(copies, 0700); err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (entry.Name() == ".paragit" || strings.HasPrefix(entry.Name(), ".paragit-")) {
			return filepath.SkipDir
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		target := filepath.Join(copies, relative)
		if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		body, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		return os.WriteFile(target, body, 0644)
	})
	if err != nil {
		t.Fatal(err)
	}
	copyAllocated := measureAllocated(t, copies)
	if copyAllocated != source {
		t.Fatalf("equivalent ordinary copy differs: %d vs %d", copyAllocated, source)
	}
	t.Logf("%d lanes: allocated source=%d metadata=%d equivalent ordinary-copy source=%d package stores=0 lane build outputs=0 (Go compiler cache separately configured)", count, source, metadata, copyAllocated)
}

func TestMCPLegacyClientAndProtocolOnlyStdout(t *testing.T) {
	r := testutil.NewRepository(t)
	r.Write("a.txt", "base\n")
	r.Commit("base")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	recordCommand("mcp")
	cmd := exec.CommandContext(ctx, executable, "mcp", "--repo", r.Path, "--root", filepath.Join(r.Parent, "lanes"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = cmd.Wait() }()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	fmt.Fprintln(stdin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"legacy-test","version":"1"}}}`)
	if !scanner.Scan() {
		t.Fatal("no initialize response")
	}
	var response struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
	}
	if err = json.Unmarshal(scanner.Bytes(), &response); err != nil || response.Result.ProtocolVersion != "2025-11-25" {
		t.Fatalf("legacy response: %s %v", scanner.Text(), err)
	}
	fmt.Fprintln(stdin, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	fmt.Fprintln(stdin, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	if !scanner.Scan() || !json.Valid(scanner.Bytes()) {
		t.Fatal("stdout contained non-protocol data")
	}
}

func TestMCPAdmissionLimitsAndTempRootRefusal(t *testing.T) {
	t.Parallel()
	r := testutil.NewRepository(t)
	r.Write("src/file.txt", "base\n")
	r.Commit("base")

	// Temp root refusal over MCP without allowTempRoot=true.
	tempRoot := filepath.Join(t.TempDir(), "temp-lanes")
	defaultSess := startMCPArgs(t, "--repo", r.Path, "--root", tempRoot)
	refusedTemp := mcpCallExact(t, defaultSess, "create", map[string]any{"name": "t1", "projects": []string{"src"}, "dryRun": false}, 3)
	if refusedTemp.Error == nil || refusedTemp.Error.Code != "temp-work-root-refused" {
		t.Fatalf("expected temp-work-root-refused, got %+v", refusedTemp.Error)
	}

	// Max-lanes enforcement.
	root := filepath.Join(r.Parent, "lanes")
	limited := startMCPArgs(t, "--repo", r.Path, "--root", root, "--max-lanes", "1")
	mcpCall(t, limited, "create", map[string]any{"name": "l1", "projects": []string{"src"}, "dryRun": false}, 0)
	overLimit := mcpCall(t, limited, "create", map[string]any{"name": "l2", "projects": []string{"src"}, "dryRun": false}, 3)
	if overLimit.Error == nil || overLimit.Error.Code != "lane-limit" {
		t.Fatalf("expected lane-limit, got %+v", overLimit.Error)
	}

	// Reserve-mib enforcement: new creates fail, while recover (exit 4 no-op) and destroy stay available.
	tight := startMCPArgs(t, "--repo", r.Path, "--root", root, "--reserve-mib", "1073741824")
	overBudget := mcpCall(t, tight, "create", map[string]any{"name": "l2", "projects": []string{"src"}, "dryRun": false}, 3)
	if overBudget.Error == nil || overBudget.Error.Code != "disk-budget" {
		t.Fatalf("expected disk-budget, got %+v", overBudget.Error)
	}
	mcpCall(t, tight, "recover", map[string]any{"name": "l1", "dryRun": false}, 4)
	mcpCall(t, tight, "destroy", map[string]any{"name": "l1", "dryRun": false}, 0)
}
