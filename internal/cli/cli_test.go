package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"paragit/internal/workspace"
	"testing"
)

func testReport() workspace.Report { return workspace.Report{Command: "test"} }

func TestHelpDoesNotNeedRepository(t *testing.T) {
	var out, diagnostics bytes.Buffer
	code := Run(context.Background(), []string{"--help"}, &out, &diagnostics)
	if code != 0 || out.Len() == 0 {
		t.Fatalf("help: exit %d, output %q", code, out.String())
	}
}

func TestJSONErrorsMatchProcessExit(t *testing.T) {
	var out, diagnostics bytes.Buffer
	code := Run(context.Background(), []string{"create", "--json", "--unknown"}, &out, &diagnostics)
	var response struct {
		SchemaVersion int `json:"schemaVersion"`
		ExitCode      int `json:"exitCode"`
		Error         *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatal(err, out.String())
	}
	if code == 0 || response.ExitCode != code || response.Error == nil {
		t.Fatalf("inconsistent error: %d %s", code, out.String())
	}
}

func TestParserAcceptsInterspersedRepeatedProjects(t *testing.T) {
	parsed, err := parse([]string{"create", "daily", "--project", "A", "--json", "--project=B"})
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.values["project"]) != 2 || !parsed.boolean("json") || len(parsed.positionals) != 1 {
		t.Fatalf("unexpected parse: %#v", parsed)
	}
}

func TestParserRejectsMissingValueAndDuplicateSingleton(t *testing.T) {
	for _, arguments := range [][]string{{"create", "x", "--repo"}, {"create", "x", "--repo=a", "--repo=b"}, {"status", "x", "--json=false"}} {
		if _, err := parse(arguments); err == nil {
			t.Fatalf("accepted invalid arguments: %v", arguments)
		}
	}
}

type brokenWriter struct{}

func (brokenWriter) Write(p []byte) (int, error) { return 0, io.ErrClosedPipe }
func TestHumanOutputFailureReturnsOperationalFailure(t *testing.T) {
	if code := Run(context.Background(), []string{"version"}, brokenWriter{}, io.Discard); code != 5 {
		t.Fatalf("broken stdout returned %d instead of 5", code)
	}
	if code := Run(context.Background(), []string{"not-a-command"}, io.Discard, brokenWriter{}); code != 5 {
		t.Fatalf("broken stderr returned %d instead of 5", code)
	}
}

// storage takes no command-specific flags: an unknown one is a usage error, the
// same as for status, and a JSON run carries the ledger.
func TestStorageCommandRejectsUnknownFlagsAndReportsJSON(t *testing.T) {
	var out, diagnostics bytes.Buffer
	if code := Run(context.Background(), []string{"storage", "x", "--force"}, &out, &diagnostics); code != 2 {
		t.Fatalf("storage accepted --force: exit %d %s%s", code, out.String(), diagnostics.String())
	}
	out.Reset()
	diagnostics.Reset()
	if code := Run(context.Background(), []string{"storage", "--json"}, &out, &diagnostics); code != 2 {
		t.Fatalf("storage without a lane name: exit %d %s", code, out.String())
	}
	var response struct {
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &response); err != nil || response.Error == nil {
		t.Fatalf("not a JSON error: %v %s", err, out.String())
	}
	var help bytes.Buffer
	Run(context.Background(), []string{"--help"}, &help, io.Discard)
	if !bytes.Contains(help.Bytes(), []byte("paragit storage NAME")) {
		t.Fatal("help does not list the storage command")
	}
}

func TestParserAcceptsRepeatedAgentAndDeadlineMapsToCancelled(t *testing.T) {
	parsed, err := parse([]string{"create", "task", "--agent", "kiro", "--agent=codex"})
	if err != nil {
		t.Fatalf("repeated --agent rejected: %v", err)
	}
	if len(parsed.values["agent"]) != 2 {
		t.Fatalf("expected 2 agents, got %+v", parsed.values["agent"])
	}
	var out, diagnostics bytes.Buffer
	code := writeResult(&out, &diagnostics, true, testReport(), context.DeadlineExceeded)
	if code != 3 {
		t.Fatalf("DeadlineExceeded returned exit %d, want 3: %s", code, out.String())
	}
}
