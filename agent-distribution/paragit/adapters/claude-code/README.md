# ParaGit for Claude Code

This native Claude Code plugin provides ParaGit's skills and local MCP tools. Install the matching ParaGit CLI release on the same host as Claude Code and make `paragit` available on that host's `PATH` before starting the plugin.

The MCP adapter runs `paragit mcp` and does not set or override `--root`. ParaGit uses its normal settings and default storage behavior; inspect the effective preferences with `paragit settings` and run the read-only `paragit doctor` check before using lane operations. You can set an explicit root in the host's MCP arguments when your setup requires it. See the [MCP guide](https://github.com/thecodingrasta/ParaGit/blob/main/docs/mcp.md) and [settings guide](https://github.com/thecodingrasta/ParaGit/blob/main/docs/settings.md).

Use setup and read-only checks first. Preview explicitly scoped changes and obtain the owner's consent before applying them. The owner inspects and approves the exact prepared batch before the authorized agent lands it with the local CLI.
