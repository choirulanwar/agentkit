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

## Header host di endpoint AG-UI (Bab 7)

Handler tidak melakukan auth; host meneruskan konteks pemanggil lewat
header pada request `run_sse`:

- `X-Agentkit-Agent: <nama>` — memilih agent (default: agent pertama).
- `X-Agentkit-Scope: <scope>` — scope pemanggil; di-hash menjadi user ID
  sesi `(agent, scopeHash, threadID)`.
- `X-Agentkit-Model: <model>` — override model per run (Bab 7.5): agent
  utama memakai model ini pada provider yang dikonfigurasi untuk role-nya,
  menggantikan model role di `config.json`. Jika provider mendeklarasikan
  `models` di `config.json`, nama di luar daftar itu menggagalkan run.
  Header absen = model dari config.
- `X-Agentkit-Reasoning: <level>` — level reasoning per run (Bab 7.5):
  `off|minimal|low|medium|high`, diterjemahkan menjadi `reasoning_effort`
  pada request provider (`off` = effort `none`). Header absen = parameter
  reasoning tidak dikirim sama sekali (default provider berlaku).

Kedua override hanya berlaku untuk agent utama pada run itu saja —
tidak pernah disimpan, tidak bocor ke run berikutnya, dan tidak
mengubah resolusi role untuk subagent/kompaksi.
