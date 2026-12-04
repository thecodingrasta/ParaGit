# Integration test fixtures

The tests use disposable local Git repositories. `fixtures/large-monorepo` is a checked-in source-only .NET monorepo fixture with 25 projects and more than 125 tracked paths. `internal/testutil.NewFixtureRepository` copies it to a temporary directory, initializes Git, and commits the source before a test invokes ParaGit. The checked-in fixture intentionally has no `.git` directory.

The fixture backs two different test seams:

- `internal/workspace/TestTenOfTwentyFiveProfileAndRepeatedExpansion` checks the committed daily profile, root files, Git-free lane contents, project expansion without losing edits, and generated solution-filter selection.
- `tests/acceptance/TestLargeMonorepoSupportsThreeIndependentAgentLanes` runs the compiled CLI against three independently selected projects, prepares and explicitly commits reviews, integrates them with fixture Git operations, synchronizes each lane, and destroys the clean lanes.

Run the tests with:

```sh
go test -count=1 ./internal/workspace -run '^TestTenOfTwentyFiveProfileAndRepeatedExpansion$'
go test -count=1 ./tests/acceptance -run '^TestLargeMonorepoSupportsThreeIndependentAgentLanes$'
```

These tests exercise Git and ParaGit's .NET project discovery/filtering. They do not restore packages or claim that a selected profile builds with a particular installed .NET SDK.

The owner-reported defects are replayed through the compiled executable by `tests/acceptance/TestOwnerReportedIssuesThroughTheRealBinary` (line endings, list branch, slim merge output, foreign-path messages, `PARAGIT_GIT`, `--abandon-review`, and a lane deleted outside ParaGit). Their engine-level and MCP-level counterparts live beside the code in `internal/workspace` and `internal/mcpserver`.

`tests/interop` runs the Windows and Linux builds and both Gits against the same repositories on a machine with WSL. The command and tool coverage guards live in `tests/acceptance/coverage_test.go` and `internal/mcpserver/coverage_test.go`.
