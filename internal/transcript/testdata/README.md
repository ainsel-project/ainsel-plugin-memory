# testdata

`conversation.json` is a trimmed real response of
`GET /api/v1/observability/conversations` (the shape
AInsel's hub serves from `tasklogs.ConversationMessage`: a
`{messages, total}` envelope whose rows carry JSON-serialized content
blocks, exactly as the `ainsel-runner` pi extension serializes them).
The tool calls carry the names the runner gives a registry server's
tools — `mcp__mem0__search_memories`, `mcp__mem0__add_memory`,
`mcp__mem0__list_memories` — the names agents' runs recorded before
this plugin existed (AInsel's runner registers MCP-server tools as
`mcp__<server>__<tool>`).
