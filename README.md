# agentkit

Satu Go module bernama **agentkit**: template agent AI yang mature dan siap di-embed
ke webserver Go existing di semua project. File-based dari `~/.agents`, agent dari
`SOUL.md`, skills dan MCP dari directory global yang tidak dikunci.

Dibangun di atas **ADK Go + alis AG-UI** dengan pola harness pi-go yang *disalin*
(bukan di-import — lihat `NOTICE`). Tujuannya: lapisan agent dibekukan sekali di
belakang kontrak yang stabil, supaya ganti UI atau mulai project baru tidak pernah
lagi memaksa penulisan ulang agent.

## Bentuknya

- **SDK saja, bukan aplikasi** — tidak ada database, tidak ada webserver sendiri,
  tidak ada dashboard/CRUD. Host memiliki server/DB/UI/routing; agentkit hanya
  mengekspos agent Run + handler AG-UI untuk di-mount host.
- **File-based, root `~/.agents`** — `agents/<nama>/SOUL.md`, directory skills
  global, `mcp.json` global, session JSONL. Install skill/MCP/agent = tulis file,
  berlaku pada run berikutnya.
- **Skills & MCP tidak dikunci per agent** — directory global, agent mana pun
  dapat diminta lewat percakapan untuk memakai skill/MCP apa pun.
- **Pack coding opsional** — LSP, git tools, bash, subagent proses terisolasi
  worktree — dinyalakan host yang ingin rasa coding tool.

## Status

v0.1 — kontrak dibekukan 2026-12-02 (13 bab). Seluruh bab kontrak terimplementasi:
**10/10 gerbang penerimaan PASS** dan terverifikasi live end-to-end melawan
provider OpenAI-compatible (persona per-agent, skill terpanggil dari conversation,
tool MCP terpanggil, approval HITL, budget stop). Detail dan bukti: `SPIKE_REPORT.md`.

## Pemakaian (pola embed)

```go
kit, err := agentkit.New(ctx, agentkit.Config{
    Root: "~/.agents", // dapat diganti per project, mis. "./.agents"
})
if err != nil { /* ... */ }
defer kit.Close()

mux.Handle("/agui/", kit.Handler()) // mount ke webserver existing milik host

agent, ok := kit.Agent("worker")    // atau jalan headless tanpa HTTP
_ = agent
```
