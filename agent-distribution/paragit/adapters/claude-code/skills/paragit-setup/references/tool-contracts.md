# ParaGit tool selection

Start with the actual tools exposed by the connected MCP server. Tool names and arguments are versioned interfaces; never invent a tool, omit required fields, or assume another host's server is connected.

| Need | Existing MCP tools |
| --- | --- |
| Read-only setup and discovery | `paragit_doctor`, `paragit_bootstrap`, `paragit_discover` |
| Current lane identity and state | `paragit_list`, `paragit_lane_context`, `paragit_status` |
| Measure one lane's storage | `paragit_storage` with the lane's name and scope |
| Explicitly scoped lane changes | `paragit_create`, `paragit_expand`, `paragit_sync`, each with `dryRun` first |
| Conflict inspection/resolution | `paragit_content`, `paragit_resolve` with the current token |
| Separate human review | `paragit_review`, with a preview before applying |
| Combined review for selected lanes | `paragit_batch_review` with ordered `names`, local `branch`, and `dryRun` |
| Interrupted operation recovery | `paragit_recover` |
| Guarded dependency link lifecycle | `paragit_share`, `paragit_unshare` |
| Guarded cleanup | `paragit_destroy` with a preview first |
| Copied agent instructions | `paragit_agent_context`, `paragit_refresh_context` |

Read `paragit://guide` for exact scope, pagination, content hashing, ownership, storage, conflict, and human-review details. Preserve `scope.repo` and `scope.root` returned by bootstrap for subsequent lane calls. The `paragit_solution` tool generates a selected-project `.slnf`; it does not run or certify a build.
