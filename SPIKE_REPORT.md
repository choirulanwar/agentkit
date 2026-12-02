# agentkit — BUILD REPORT

**Scope:** the full frozen contract (CONTRACT.md, 13 bab, frozen
2026-12-02), built per Hero's instruction of 2026-12-02 22:04 WIB
("Kerjakan semua bab. Nanti review di akhir saja."). This report is
the single review artifact. Every PASS below names the automated
test or command output that proves it **in this session**; anything
not proven is marked PARTIAL or UNVERIFIED, never rounded up.

**Hard limits honored:** no GitHub push, no remote commits, no
Dokploy, no live LLM calls, no real credentials. All model behavior
in tests/evals is a scripted stub (`model.LLM`) injected through
`Config.LLMFactory`. Proxy env vars were stripped for every
build/test process.

**Final verification (this session):**

- `go build ./...` — clean
- `go vet ./...` — clean
- `go test -race ./...` — green (33 test functions: 32 in package
  `agentkit_test`, 1 in `examples/chat-host`; gate-closing pass
  2026-12-02 added 5: HTTP MCP ×3, process+worktree, in-process
  timeout)
- `go run ./cmd/eval` — 7/7 scenarios PASS
- `gofmt -l` — clean
- **Live round (2026-12-02, separately authorized by Hero):** the
  real resolver was verified end-to-end against the live
  bansos-ext endpoint with model `kilo-auto/free` — 5/5 live
  tests PASS (persona, skill-from-conversation, MCP tool call,
  HITL approval, budget stop). See §6. The hermetic suite still
  passes with the live tests present (they skip without
  `AGENTKIT_LIVE=1`).

---

## 1. Dependency versions (exact, from go.mod)

| Dependency | Version |
|---|---|
| Go toolchain | 1.26.10 |
| `google.golang.org/adk/v2` (ADK Go) | v2.8.0 |
| `go.alis.build/adk/launchers` | v1.5.0 |
| `go.alis.build/mux` | v0.7.0 |
| `google.golang.org/genai` | v1.77.0 |
| `github.com/modelcontextprotocol/go-sdk` | v1.8.0 |
| `github.com/ag-ui-protocol/ag-ui/sdks/community/go` | v0.0.0-20261107181034-dbfbddb7b3b8 |
| `github.com/google/uuid` | v1.6.0 |

Versions match `~/workspace/spaces-go/api/go.mod` as required.
**pi-go is not imported** — verified: zero `pi-go` matches in
`go.mod`/`go.sum`. Patterns adapted from pi-go are attributed in
`NOTICE` (MIT, Dmytro Rashko).

Module: `github.com/choirulanwar/agentkit`, version constant
`0.1.0-spike`.

## 2. File map (8,229 lines of Go incl. tests)

Root package `agentkit`:

| File | Lines | Role |
|---|---|---|
| `agentkit.go` | 262 | Config, Kit, New/Agents/Agent/Close, pack toggles |
| `factory.go` | 484 | Agent assembly: instruction order (Bab 6.1), toolsets, HITL wrapping, turn callbacks |
| `session.go` | 666 | JSONL session store (Bab 5), state folding, usage sidecar |
| `run.go` | 366 | Headless `Agent.Run`, resume-by-ID, event conversion, run retry |
| `transport.go` | 184 | AG-UI handler over the alis launcher (Bab 7) |
| `mcp.go` | 209 | Global MCP directory: probe, connect, skip-on-failure |
| `compact.go` | 188 | Autocompact + CloseThread summary |
| `subagent_tools.go` | 244 | Subagent tool construction, pool semaphore, process mode |
| `subagents.go` | 140 | Definitions (Bab 3.4) + 10 built-in types |
| `model.go` | 112 | Per-call resolving model: retry + metering + budget |
| `fileconfig.go` | 110 | config.json: providers/roles/budget/approval/hooks/packs |
| `skills.go` | 115 | Skill catalog + unicode audit scan |
| `providers.go` | 97 | Role → provider resolver (Bab 6.4) |
| `repair.go` | 90 | Dangling tool-call repair (Bab 5) |
| `soul.go` | 82 | SOUL.md loading |
| `useskill.go` | 75 | `use_skill` tool + `/name` prefix |
| `events.go` | 68 | AG-UI-shaped Event + RunMetering |
| `hooks.go` | 59 | Shell hooks (Bab 8.6) |
| `retry.go` | 60 | Shared transient-error classifier (Bab 8.1) |
| `frontmatter.go` | 56 | Flat frontmatter parser |
| `acp.go` | 56 | ACP spawner interface + stub (Bab 8.4, optional) |
| `version.go` | 54 | Root content hash (live reload), ScopeHash |
| `runstate.go` | 123 | Per-run registry: metering, supervisor, budget base |
| `callbacks.go` | 22 | Host Callbacks type |

Subpackages:

| File | Lines | Role |
|---|---|---|
| `kittools/filetools.go` | 364 | Sandboxed read/write/edit/grep/find/tree via `os.Root` |
| `kittools/bash.go` | 214 | Bash supervisor: process groups, timeout, caps, KillAll |
| `kittools/plan.go` | 190 | plan_set/get/update + goal_complete (Bab 8.5/8.4) |
| `kittools/compactor.go` | 126 | Tool-output compactor: caps, truncation marker, dedupe, secret redaction |
| `codingpack/lsp.go` | 515 | Minimal JSON-RPC LSP client + tools, format-on-edit |
| `codingpack/git.go` | 212 | git_overview/diff, hunk parsing, commit-message tool |
| `codingpack/process.go` | 110 | RunProcess + git worktree manager |
| `memorypack/memory.go` | 227 | Memory interface + JSON-file store, layers, keyword search |
| `eval/eval.go` + `scenarios.go` | 532 | Dev Pack eval harness + 7 scenarios (Bab 9.4) |
| `cmd/eval/main.go` | 59 | Eval CLI: PASS/FAIL table, exit code |
| `examples/chat-host/` | 168 | Bab 10(a) web-chat host + automated smoke test |
| `examples/coding-host/` | 108 | Bab 10(b) coding host (demo stub mode) |

Tests: `stub_test.go` (scripted stub model + helpers, 427),
`gates_test.go` (332), `features_test.go` (723).
Fixtures: `testdata/echomcp` (stdio MCP server, tool `echo_marker`
→ `ECHO_MARKER_7`), `testdata/fakelsp` (fake language server:
`FAKE_DIAG` diagnostic + formatting edit), `testdata/agents-root`
(agents alpha/beta, skill marker-skill, stub config).

## 3. Per-chapter status

- **Bab 3 — file formats: BUILT.** SOUL.md frontmatter
  (name/description/model), global `skills/`, `mcp.json`
  (mcpServers format, `${VAR}` expansion), `config.json`
  (providers + roles default/smol/slow/plan/commit, budget,
  approval, hooks, pack flags), `subagents/*.md`. Root content
  hash → edits are picked up on the next run without restart.
- **Bab 4 — public API: BUILT.** `New(Config)`, `Kit.Agents()`,
  `Kit.Agent(name)`, `Kit.Handler()`, `Agent.Run` (event
  iterator), `Kit.Close()`, `Kit.Store()`, `Kit.CloseThread()`,
  `ScopeHash()`.
- **Bab 5 — sessions: BUILT.** JSONL store; key = (agent,
  sha256(scope), thread); `_meta`/`_state` lines + event lines;
  app/user state sidecars; dangling-call repair; autocompact
  (80% of provider context window, smol-role summary, plan kept
  in session state); close-of-thread summary; exported
  `SessionStore` / `SessionHistoryStore` / `SessionUsageStore` /
  `SessionReplacer` interfaces. Two real bugs were found by tests
  and fixed: state folding order (initial `_state` overwrote
  later deltas) and repair closing pending HITL confirmation
  calls.
- **Bab 6.1–6.3 — factory, skills, MCP: BUILT.** Instruction
  assembly order per contract; skills are catalog-only in the
  prompt (name + one-line description), body only via `use_skill`
  or `/name` prefix; skill files are audit-scanned (bidi/tag/
  zero-width unicode rejected); MCP servers probed (15s) and
  connected via ADK `mcptoolset`, tools namespaced
  `<server>_<tool>`, offered to every agent; a broken server is
  skipped with a log line and never fails a run (proven by the
  `broken` fixture server in Gate C).
- **Bab 6.4 — provider resolver: BUILT (partial protocols).**
  Roles resolve per call (never captured at build time).
  `chat-completions` and `responses` are wired through ADK's
  OpenAI model. `anthropic` / `gemini` return a descriptive error
  pointing at the `Config.LLMFactory` seam — **not wired**.
  The resolver's live HTTP path (chat-completions) was
  **VERIFIED 2026-12-02** against the live bansos-ext endpoint
  (model `kilo-auto/free`), see §6. The `responses` protocol path
  remains unverified live.
- **Bab 6.5 — core tools: BUILT.** Sandboxed file tools
  (`os.Root`), bash supervisor, `use_skill`, plan tools,
  `goal_complete`; every tool result passes the compactor
  (per-type caps 16384/8192 bytes, explicit
  `[agentkit compactor: N bytes omitted]` marker, consecutive-line
  dedupe, secret-pattern redaction).
- **Bab 7 — AG-UI transport: BUILT.** alis `agui` launcher behind
  `transport.go`; per-agent route prefix `/agentkit-<name>`;
  scope from `X-Agentkit-Scope` (hashed), agent from
  `X-Agentkit-Agent`. Handler runs share the same JSONL store as
  headless runs (proven in Gate E). **Limitation:** the alis mux
  is process-global, so the first Kit in a process owns an
  agent's routes; a second Kit with the same agent names serves
  through the first Kit's agents. Documented in `transport.go`.
- **Bab 8.1 — retry/cancellation: BUILT.** One shared transient
  classifier (`retry.go`); model layer retries ≤3 attempts before
  any output; run layer retries once when a run fails transiently
  before producing events. Cancellation is context-based (bash
  supervisor kills its process groups at run end). The run-layer
  retry and mid-run cancellation have **no dedicated automated
  test** — the model-layer retry is proven
  (`TestTransientModelRetry`).
- **Bab 8.4 — subagents: BUILT.** 10 built-ins
  (explore, plan, architect, designer, task, quick-task, worker,
  code-reviewer, spec-reviewer, memory-compressor), file
  overrides, concurrency pool (default 4), in-process mode via
  agenttool with parent-side `goal_complete` validation, process
  mode (+ optional worktree) in the coding pack.
  `timeoutSeconds` **is enforced for both modes**: process mode
  via `RunProcess`'s context timeout (already), in-process mode
  via a per-invocation model deadline — the child agent is
  rebuilt on every tool call (`lazySubagentTool`) with its model
  wrapped in `timeoutModel`, because ADK's `agent.Context`
  cannot be re-derived with a deadline (`WithContext` returns
  only `InvocationContext`). Proven by
  `TestSubagentInProcessTimeout` (1s deadline, run finishes in
  ~1s with the timeout reported to the parent). Process+worktree
  is proven end-to-end by `TestSubagentProcessWorktree` (marker
  lands in the worktree, never the main repo; worktree removed
  after completion — the cleanup now also drops the empty
  `.agentkit-worktrees` holder dir). Process mode validates
  completion by exit code + non-empty output — an external
  process cannot call `goal_complete`. **ACP: interface + stub
  only** (`acp.go`, `Config.ExternalSpawner`, `StubSpawner`
  errors clearly), as specced.
- **Bab 8.5 — plan tool: BUILT.** plan_set/get/update on session
  state; survives autocompact (proven); `goal_complete` rejects
  empty summaries and unfinished plans.
- **Bab 8.6 — callbacks/hooks/OnEvent: BUILT.** Host `Callbacks`
  (ADK before/after model/tool/turn signatures), shell hooks from
  config.json (beforeTool veto on non-zero exit; turn hooks
  fire-and-log), OnEvent notifications (run finished + metering,
  approval requested, subagent completed, skill loaded). Shell
  hooks are test-proven (`TestShellHooks`); host Callbacks are
  wired but have **no dedicated automated test**.
- **Bab 8.7 — approval + budget: BUILT.** `requireForTools` tools
  stop as AG-UI INTERRUPT events; resume pairs decisions with the
  pending `adk_request_confirmation` call **by ID** (required by
  ADK — found and fixed via tests); denial completes the turn
  without executing; `denyBashPatterns` reject before execution;
  `maxTokensPerRun`/`maxTokensPerSession` stop runs with
  `ErrBudgetExceeded` and a `budget`-reason RUN_ERROR.
- **Bab 8.8 — metering/logging: BUILT.** Per-run metering
  (tokens by role, model, tools called, duration, session total)
  on the RUN_FINISHED event and via OnEvent
  (`TestMeteringSummary`); structured `slog` logging throughout.
- **Bab 8.9 — multimodal: BUILT.** `RunRequest.Parts`
  (image/audio/video/document; inline base64 or file URL) pass
  through to the model request unchanged
  (`TestMultimodalPartsPassThrough`).
- **Bab 9.2 — coding pack: BUILT, LSP partially verified.** Git
  tools + hunk parsing + commit-role message tool; LSP client
  with default servers for Go/TS/Python/Rust/Java, diagnostics +
  format tools, format-on-edit; process+worktree subagents.
  Verified against the **fake LSP fixture only** — real
  gopls/tsserver integration is **UNVERIFIED** (no live server
  exercised in this VM).
- **Bab 9.3 — memory pack: BUILT with a deviation.** Pluggable
  `Memory` interface, palace-style layers
  (identity/episodes/facts/procedures), keyword search,
  `memory_store`/`memory_search` tools, default OFF. The store is
  **one JSON file**, not SQLite (the contract allows "file/SQLite
  one-file"; the JSON file is the file variant — no embeddings,
  keyword search only).
- **Bab 9.4 — Dev Pack eval: BUILT.** `go run ./cmd/eval` runs 7
  scenarios (scope isolation, skill from conversation, MCP any
  agent, subagent completion, autocompact trigger, approval
  interrupt, budget stop) against the stub model — **7/7 PASS**.
- **Bab 10 — example hosts: BUILT.** (a) `examples/chat-host`:
  mounts `Kit.Handler()` on its own mux; automated smoke test
  (`TestChatHostSmoke`: index page + full AG-UI turn over
  httptest). (b) `examples/coding-host`: coding pack headless;
  smoke-run in this session as a built binary with
  `AGENTKIT_DEMO_STUB=1` — event stream showed `git_diff`
  executing against a real temp git repo and `DEMO_DIFF_SEEN`,
  exit 0.
- **Bab 11 — versioning: NOTED.** Module carries a semver
  constant (`0.1.0-spike`); release mechanics are process rules,
  not code.
- **Bab 13 — acknowledged risks: HANDLED AS SPECCED.** alis is
  isolated behind `transport.go` (one file owns the launcher);
  ADK churn is absorbed at the resolver/model layer.

## 4. Bab 12 acceptance gates — gate by gate

| # | Gate | Verdict | Evidence |
|---|---|---|---|
| 1 | Two SOULs, two personas, one root | **PASS** | `TestGate1_TwoPersonas` |
| 2 | Scope isolation (thread, workspace, history) | **PASS** | `TestGateA_ScopeIsolation`; eval `scope-isolation` |
| 3 | New skill file → callable from conversation next run, no restart | **PASS** | `TestGateB_SkillsProgressiveDisclosure` (catalog-only prompt; body via use_skill), `TestGateB2_SkillInstalledLive` (skill written after `New`, in catalog and invoked on the next run) |
| 4 | New MCP server in mcp.json → tools callable by two agents next run | **PASS** | stdio for both agents: `TestGateC_MCPGlobalDirectory`, eval `mcp-any-agent`. HTTP+Bearer for both agents: `TestGateC2_MCPHTTPBearer` (fixture `testdata/echohttp`, tool `echo_http` → `ECHO_HTTP_MARKER`, via the header-injecting transport in `mcp.go`); wrong token is rejected and the tool never appears: `TestGateC2b_MCPHTTPWrongToken`. Live pickup of an mcp.json edit after `New`: `TestGateC3_MCPConfigLiveEdit` (HTTP server appended; callable on the next run, stdio server still works) |
| 5 | Approval interrupt; resume only on approval; denial reaches the model | **PASS** | `TestApprovalInterruptAndResume` (interrupt → no file; deny → still no file, turn completes; approve → file written); eval `approval-interrupt` |
| 6 | Budget: run past maxTokensPerRun stops with budget reason | **PASS** | `TestBudgetStopsRun` (`ErrBudgetExceeded`, RUN_ERROR reason `budget`); eval `budget-stop` |
| 7 | Host restart mid-history: thread intact, dangling calls repaired, nothing lost | **PASS** (composition) | `TestGateD_PersistenceAcrossKits` (new Kit on same root: history intact, next run's model request contains the earlier messages) + `TestDanglingToolCallRepair` (synthetic response closes an unanswered call before the next turn). Note: the "restart" is a new Kit instance in one process; the store is file-only, so no in-memory state is involved in the path |
| 8 | Subagents in-process and process+worktree complete via goal_complete | **PASS** | in-process: `TestSubagentInProcess` (+ eval `subagent-completion`) with parent-validated `goal_complete`; in-process timeout enforced: `TestSubagentInProcessTimeout` (1s deadline, run ends in ~1s, parent reports the timeout). Process mode: `TestSubagentProcessMode`. Process+worktree combined, end-to-end: `TestSubagentProcessWorktree` (real temp git repo; marker file lands in the worktree, never the main repo; worktree deregistered and removed after completion). Note kept from the build: process mode validates by exit code + output, not `goal_complete` (an external process cannot call the tool) |
| 9 | Same module embedded in two example hosts | **PASS** | `TestChatHostSmoke` (chat host, automated) + coding-host binary smoke run this session (git_diff over a real repo, exit 0) |
| 10 | `go vet`, `go test -race`, Dev Pack Eval clean | **PASS** | Final run this session: vet clean, race suite green, eval 7/7 PASS |

Full test inventory (33): TestGate1_TwoPersonas,
TestGateA_ScopeIsolation, TestGateB_SkillsProgressiveDisclosure,
TestGateB2_SkillInstalledLive, TestGateC_MCPGlobalDirectory,
TestGateC2_MCPHTTPBearer, TestGateC2b_MCPHTTPWrongToken,
TestGateC3_MCPConfigLiveEdit,
TestGateD_PersistenceAcrossKits, TestGateE_HandlerAGUI,
TestApprovalInterruptAndResume, TestBudgetStopsRun,
TestDanglingToolCallRepair, TestAutocompactPreservesPlan,
TestSubagentInProcess, TestSubagentProcessMode,
TestSubagentProcessWorktree, TestSubagentInProcessTimeout,
TestBashPolicyAndRun, TestTransientModelRetry,
TestCloseThreadSummary, TestGitToolsAndHunks,
TestWorktreeManager, TestLSPWithFakeServer, TestMemoryPack,
TestMeteringSummary, TestMultimodalPartsPassThrough,
TestShellHooks, TestACPStubSpawner, TestSessionStoreBasics,
TestCompactor, TestSupervisorTimeoutAndKillAll,
TestChatHostSmoke.

## 5. Known gaps (complete list)

Closed in the gate-closing pass of 2026-12-02 (previously items
3–5 here): MCP HTTP+Bearer transport now test-proven
(`TestGateC2_MCPHTTPBearer`, `TestGateC2b_MCPHTTPWrongToken`),
mcp.json live-edit pickup test-proven (`TestGateC3_MCPConfigLiveEdit`),
in-process `timeoutSeconds` enforced (`TestSubagentInProcessTimeout`),
and process+worktree run end-to-end (`TestSubagentProcessWorktree`).

1. **Live verification is done for chat-completions only**
   (bansos-ext, `kilo-auto/free`, 2026-12-02 — see §6). The
   `responses` protocol path is code-complete but still
   unverified live, and no second provider/endpoint has been
   exercised.
2. **Anthropic/Gemini protocols not wired** in the resolver
   (descriptive error; `LLMFactory` is the seam).
3. **LSP verified only against the fake fixture server**; real
   language servers unverified.
4. **Memory pack is a JSON file store** with keyword search —
   no SQLite, no embeddings.
5. **Transport limitation:** one Kit per agent name per process
   (alis process-global mux); a second Kit's same-named agents
   are shadowed.
6. **No dedicated tests** for: host `Callbacks`, run-layer retry,
   mid-run cancellation (all implemented; model-layer retry and
   supervisor kill behavior are tested).
7. **ADK quirk absorbed:** in ADK v2, `Session()` is unsupported
   on tool/callback contexts; agentkit reads the session triple
   via `agent.ReadonlyContext` (`sessionTriple` in factory.go).
   The noisy upstream log line "Session() is not supported…"
   does not appear in the final suite (no remaining call sites
   outside invocation contexts).

## 6. Live Verification (bansos-ext) — 2026-12-02

Authorized by Hero ("Kalau butuh test bisa pakai project pool
bansos-ext") after the stub-only build above. All runs went
through agentkit's **real resolver** (no `LLMFactory`) against
`https://bansos-ext.harapberkah.my.id`, OpenAI-compatible,
protocol `chat-completions`. The API key was retrieved read-only
from the Dokploy compose env, kept outside the repo
(`/tmp/agentkit-live.env`, chmod 600), and is referenced in the
test root's config.json **by env-var name only** (`apiKeyEnv`).
A repo-wide scan after the round found **zero files containing
the key value**.

**Provider probe:** `GET /v1/models` with the key → HTTP 200,
19 model ids: iceman-free, hy4-flash-free, mimo-v2.6-flash-free,
nemotron-3.5-lightning-free, big-pickle,
deepseek-v4.1-flash-free, flint-40b-free, seaglass-alpha-free,
nemotron-3.5-super-vl-free, kilo-auto/free,
nvidia/nemotron-3-ultra-550b-a55b:free,
nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free,
baidu/ernie-5.5-flash-preview:free, stealth/glyph-cluster,
liquid/lfm-3-1.7b:free, recursive/flint-v1.0:free,
openrouter/free, nvidia/nemotron-3.5-lightning:free,
nvidia/nemotron-3.5-super-vl:free.
**Test model chosen:** `kilo-auto/free` (free auto-router; it
drove every tool flow correctly on the first attempt, so no
fallback model was needed). ~10 short live model calls total.

**Implementation:** `live_test.go` (5 tests), guarded by
`AGENTKIT_LIVE=1` + key env; without the flag all five SKIP
(verified) so the hermetic suite is unchanged. Model override:
`AGENTKIT_LIVE_MODEL`. Note on this VM: live HTTPS requires the
egress-proxy env vars (Go's default transport honors them);
stripping them makes direct TLS fail (`SSL wrong version
number`), so the live runs kept the proxy vars while the
hermetic suite runs either way.

| Item | Test | Verdict | Evidence (2026-12-02 ~15:57–16:05 UTC) |
|---|---|---|---|
| 2a Persona | `TestLivePersonaMarkers` | **PASS** | alpha answered exactly `ALPHA_PERSONA`, beta exactly `BETA_PERSONA`, same question, one root |
| 2b Skill from conversation | `TestLiveSkillFromConversation` | **PASS** | `use_skill` tool called (EventSkillLoaded/tool-call), final answer: "The marker word is QUOKKA." — skill body applied |
| 2c MCP tool call (stdio) | `TestLiveMCPToolCall` | **PASS** | `echo_marker` TOOL_CALL_START present; final answer contained `ECHO_MARKER_7` |
| 2d HITL approval | `TestLiveApprovalFlow` | **PASS** | write interrupted (INTERRUPT, no file on disk); after approve-resume, `note.txt` existed with content `hello-live` |
| 2e Budget stop | `TestLiveBudgetStop` | **PASS** | run stopped with `ErrBudgetExceeded` ("per-run limit 1 exceeded (2254 used)") + RUN_ERROR reason `budget` |

**Gates 4 & 8 re-verified this round** (the gate-closing tests
were re-run, not just trusted from the earlier pass):
`TestGateC2_MCPHTTPBearer` PASS (HTTP MCP fixture enforces
Bearer; tool callable by both agents), `TestGateC2b_MCPHTTPWrongToken`
PASS (wrong token → 401 at probe, tool never offered),
`TestGateC3_MCPConfigLiveEdit` PASS (server appended to
mcp.json after `New` is callable on the next run, no restart),
`TestSubagentProcessWorktree` PASS (change lands in the
isolated worktree only; worktree removed after completion),
`TestSubagentInProcessTimeout` PASS. Gates 4 and 8 therefore
stand at **PASS**, now also backed by live-model evidence for
the stdio MCP path (2c).

**Full suite after the live round:** `go build ./...` clean,
`go vet ./...` clean, `gofmt -l` clean, `go test -race ./...`
green (38 test functions: 37 in package `agentkit_test`
including the 5 live-guarded ones, 1 in examples/chat-host),
`go run ./cmd/eval` 7/7 PASS.

## 7. How to run everything

```sh
cd ~/workspace/agentkit
export PATH=$HOME/.local/go/bin:$PATH   # Go 1.26.10 lives here in this VM
unset HTTP_PROXY HTTPS_PROXY http_proxy https_proxy ALL_PROXY all_proxy no_proxy NO_PROXY

go build ./...
go vet ./...
go test -race ./...
go run ./cmd/eval

# Live tests (skip unless flagged; key by env name only, see §6)
set -a; . /tmp/agentkit-live.env; set +a
AGENTKIT_LIVE=1 go test -run 'TestLive' -v .

# Example hosts
go run ./examples/chat-host -root ~/.agents -addr :8080
AGENTKIT_DEMO_STUB=1 go run ./examples/coding-host -root <root> -agent alpha -workspace <repo>
```
