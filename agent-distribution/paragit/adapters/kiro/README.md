# Kiro setup

This adapter installs canonical skills under `.kiro/skills/`. Merge the `mcpServers.paragit` entry from `mcp.json` into `.kiro/settings/mcp.json` (workspace) or the Kiro user MCP file. Preserve other entries. For an installable Kiro Power, use the `paragit_agent_kiro-power` package, which follows Kiro's Agent Plugins format and includes `plugin.json`, `mcp.json`, and the canonical skills.

The MCP process needs the existing `paragit` executable on the Kiro host's PATH. Set a private ParaGit root through the ParaGit user settings before lane creation. Kiro Web/cloud runs in its own environment and cannot reach a separate local machine.
