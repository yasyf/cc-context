# ccx CLI and MCP surfaces

**CLI vs. MCP:** MCP tools mirror the query surface (`ccx_repo_overview`,
`ccx_code_search`, `ccx_code_outline`, `ccx_code_read`, `ccx_code_edit`,
`ccx_vcs_diff`, `ccx_vcs_pr`, etc.), plus `ccx_exec`/`ccx_exec_tools`,
`BashFormat`, `ccx_web_{outline,read,search}`, and `list_created_documents`
(mirroring `ccx session docs`; clients may add an `mcp__…__` prefix).
`ccx repo locate` and the mutating/inspection VCS commands (`ship`, `hunks`,
`show`, `history`, `reviews`, `info`, `status`, `guidelines`,
`pr status|watch|state|recreate`, `gh`, `job-log`, `auth`, `quota`, `stack`,
`worktree`, `cleanup`) are CLI-only.
