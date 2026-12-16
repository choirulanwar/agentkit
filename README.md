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

## v0.2 — agent per-owner, tool policy, team, schedule (2026-12-16)

Kontrak naik ke **v0.2** secara aditif: seluruh perilaku v0.1
(file-based `SOUL.md`, handler AG-UI, session store, konfirmasi
HITL, budget, subagent) tetap jalan tanpa perubahan di host.
Agent tetap polos/generik — tidak ada workflow atau domain apa pun
di module; kemampuan datang dari tool host/MCP. Coding pack tetap
opsional dan tidak menjadi default.

Yang baru:

- **`AgentSource`** — host menyediakan definisi agent per
  owner/scope dari storage-nya sendiri (mis. database), di samping
  agent file-based yang tetap jadi bawaan dan terlihat semua scope.
  Resolusi lewat `Kit.AgentFor(ctx, scope, id)` dan
  `Kit.AgentsFor(ctx, scope)` (listing opsional via `AgentLister`).
  Header `X-Agentkit-Agent` + `X-Agentkit-Scope` di handler AG-UI
  menerima ID agent dari source; scope lain mendapat 404. Definisi
  dibaca segar tiap resolusi, jadi edit host berlaku di run
  berikutnya. ID harus unik lintas owner (session dikunci per ID).
- **`AgentDef` diperluas** — `ID`, `OwnerScope`, `Model` (pin nama
  model konkret di provider role-nya; override per-run
  `X-Agentkit-Model` tetap menang), dan `ToolPolicy`.
- **`ToolPolicy`** — allowlist tool per agent + daftar tool wajib
  approval. Nil policy = perilaku v0.1 (semua tool). `Allow` nil =
  tanpa restriksi allowlist; `Allow` kosong non-nil = agent tanpa
  tool sama sekali. Filtering ditegakkan saat assembly untuk core
  tools, `ExtraTools` host, tool MCP (nama berprefix
  `<server>_<tool>`), dan tool subagent; subagent mewarisi universe
  yang sudah terfilter dan daftar approval parent-nya, jadi tidak
  bisa jadi jalan pintas. Tool wajib-approval melewati flow
  konfirmasi HITL yang sama dengan `approval.requireForTools`.
- **Package `team/`** — room generik: member, transkrip bersama
  di belakang interface `Store`, routing deterministik (mention
  `@Nama` → koordinator → semua member; nama member boleh
  berspasi, `@Uji Penulis` dikenali dengan pencocokan nama
  terpanjang), handoff antar member, dan
  batas `MaxTurns` per run. `Kit.TeamRunner()` mengadaptasi
  `Agent.Run` menjadi `team.Runner`. Turn member yang berhenti di
  approval HITL mengembalikan error — UX approval di dalam room
  adalah keputusan host.
- **Package `schedule/`** — definisi routine cron 5-field (parser
  sendiri, tanpa dependensi baru; list/range/step/nama bulan-hari,
  semantik OR dom/dow standar) dan jadwal sekali jalan (`RunAt`,
  v0.2.2: firing sekali saat waktunya tiba, lalu engine
  menonaktifkannya), `Next()`, interface `Store`, dan
  `Engine.Tick(ctx, now)` yang menjalankan jadwal jatuh tempo lewat
  callback host. Host yang menjalankan ticker. Firing yang terlewat
  selama downtime di-coalesce jadi satu firing untuk slot terakhir.
  Tidak ada perilaku proactive.
- **Memory per agent+owner** — `Config.MemoryStore` menerima store
  host (mengaktifkan memory tools kecuali `MemoryPack` eksplisit
  false). Entry distempel `OwnerScope`+`AgentID` dan bacaan
  terfilter ke scope itu plus entry bersama; store host dapat
  mengimplementasikan `memorypack.ScopedMemory` untuk filtering di
  query-nya sendiri. `FileStore` tetap implementasi bawaan.
  Catatan kontrak: `Memory.Search` dengan limit negatif berarti
  tanpa limit (dipakai filtering scope untuk store non-scoped).

Yang sengaja ditunda: memisah `codingpack` menjadi module
tersendiri. Pack itu sudah opsional dan mati secara default;
memisahnya sekarang akan memecah versioning module (host harus
me-require dua module dan menyelaraskan versinya) tanpa manfaat
fungsional untuk konsumen saat ini. Ditinjau lagi bila ada host
yang benar-benar dirugikan dependensinya.

### Gerbang penerimaan v0.2

Seluruhnya teruji otomatis (`go test ./...`, stub model, tanpa
provider live):

1. Agent dari `AgentSource` ter-resolve per owner, menjalankan
   instruksinya, tidak terlihat scope lain, dan ter-listing di
   `AgentsFor`; `OwnerScope` yang tidak cocok ditolak.
2. Allowlist menolak tool core/host/MCP yang tidak diizinkan
   (tidak pernah dideklarasikan ke model); allowlist kosong =
   tanpa tool; nil policy = semua tool seperti v0.1.
3. `ToolPolicy.RequireApproval` menghentikan run sebagai
   interrupt HITL dan resume-approve menjalankannya, tanpa
   konfigurasi `config.json`.
4. `AgentDef.Model` mem-pin nama model yang sampai ke provider.
5. Handler AG-UI melayani agent dari source via header
   agent+scope; scope lain 404.
6. Memory store host ter-stempel dan terisolasi per agent+owner.
7. Routing team: urutan mention, fallback koordinator, semua
   member, handoff, dan `MaxTurns` menghentikan loop handoff;
   `Kit.TeamRunner` menjalankan room agent host end-to-end.
8. Cron `Next()` benar untuk step/list/range/nama/OR dom-dow/
   leap day; ekspresi invalid ditolak; `Tick` meng-coalesce
   firing terlewat, mempersist `LastRunAt`, dan tidak refire
   setelah callback error.
9. Seluruh test v0.1 tetap hijau tanpa dilemahkan.

## v0.2.4 — katalog tool deferred (progressive disclosure)

Untuk host dengan katalog tool besar: `Config.DeferredTools`
menampung seluruh katalog di luar core, dan tool katalog **tidak**
dideklarasikan ke model di awal. Agent selalu mendapat dua meta
tool — `search_tools` dan `describe_tool` — plus tool yang namanya
disebut di `Config.DeferredCore`; tool katalog baru termuat ke
session (dan terpanggil langsung dengan namanya, tanpa wrapper
generik) setelah `search_tools` mencocokkannya atau
`describe_tool` menyebut namanya. Daftar tool awal tetap kecil
seberapa pun besar katalognya, dengan ongkos satu langkah search
sebelum pemakaian pertama sebuah kemampuan. Tanpa
`DeferredTools`, perilaku identik v0.2.3.

Semantiknya:

- `ExtraTools` tetap always-loaded seperti sebelumnya, kecuali
  yang namanya juga ada di `DeferredTools`: itu diwakili entri
  katalognya (deferred, atau always-loaded bila masuk
  `DeferredCore`) dan tidak ditawarkan dua kali. Nama
  `DeferredCore` di-resolve ke `DeferredTools` dulu, lalu
  `ExtraTools`; nama tak dikenal / terblokir policy di-log dan
  diabaikan.
- `search_tools{query, limit?}`: pencocokan token/substring
  case-insensitive atas nama+deskripsi+grup, urutan deterministik
  (skor turun, nama naik), `limit` default 8 maks 20 — yang
  dikembalikan sekaligus termuat untuk session itu. Query kosong
  = overview katalog (hitungan per grup + preview), tidak memuat
  apa pun. Tool core tidak ikut hasil search (sudah termuat).
- `describe_tool{name}`: mengembalikan deskripsi + skema input
  penuh (dari `Declaration()` tool bila ada) dan memuat tool itu.
  Nama tak dikenal/terblokir = hasil error yang jelas, bukan
  panic.
- `ToolPolicy` berlaku penuh ke katalog: tool di luar allowlist
  tidak bisa dicari, dideskripsikan, dimuat, atau dipanggil —
  termasuk bila disebut di `DeferredCore`. Tool wajib-approval
  tetap melewati gerbang konfirmasi HITL yang sama saat benar-benar
  dipanggil; memuat tool lewat search/describe tidak
  menjalankannya dan tidak butuh approval. Meta tool sendiri
  selalu ditawarkan saat katalog aktif (katalog yang bisa mereka
  jangkau sudah terfilter policy).
- Tool termuat ter-scope per session (agent+scope+thread),
  terisolasi antar session konkuren, dan bertahan lintas run
  dalam thread yang sama selama proses hidup. In-memory saja:
  restart proses / rebuild assembly me-resetnya dan agent tinggal
  search lagi. Maks 2048 session per agent dipertahankan (LRU).
- Label grup opsional via interface `ToolGroup() string`; host
  yang tool-nya tidak mengimplementasikannya memakai
  `agentkit.WithToolGroup(tool, "grup")` — jangan membungkus
  dengan struct yang meng-embed `tool.Tool`, itu menyembunyikan
  `Declaration`/`Run` dari flow ADK.
- Panduan untuk model ada di deskripsi meta tool; host juga bisa
  menempelkan `agentkit.DeferredToolsGuidance` ke instruksi
  (mis. `ExtraInstruction`) — dianjurkan, tidak diinjeksi
  otomatis. Tool core bawaan, MCP, dan subagent tidak berubah
  (tetap always-loaded terfilter policy; subagent tidak mewarisi
  katalog, sama seperti tidak pernah mewarisi `ExtraTools`).

## v0.2.5 — prompt MCP masuk (discovery + expand)

Server MCP di directory global (`mcp.json`) kini tidak hanya
menyumbang tool: prompt yang ditawarkannya (`prompts/list` /
`prompts/get`, mis. `/short-drama` dari server MCP Higgsfield)
bisa ditemukan dan di-expand host, misalnya untuk menu slash.
API-nya di `MCPDirectory` — ambil dari `Kit.MCPDirectory()`
(snapshot reload terakhir) atau `LoadMCPDirectory(root)` untuk
bacaan segar:

```go
prompts, statuses := dir.Prompts(ctx) // []MCPPrompt, []MCPStatus
messages, err := dir.GetPrompt(ctx, "higgsfield", "short-drama",
    map[string]string{"topic": "kucing hilang"})
```

Semantiknya:

- `Prompts` men-dial tiap server segar (sekuensial, terikat 15
  detik per server seperti probe tool; tidak ada cache client —
  host yang membuka menu sebaiknya men-cache hasilnya dengan
  TTL), mengikuti paginasi `prompts/list`, dan mengembalikan
  prompt tergrup per server urut directory, terurut nama di dalam
  server. Tiap `MCPPrompt` membawa nama server, nama prompt,
  deskripsi, dan argumennya (`Name`/`Description`/`Required`).
- Isolasi kegagalan: server mati/error menyumbang nol prompt dan
  satu `MCPStatus` ber-`Err` (field `PromptCount`/`Prompts`
  terisi untuk yang berhasil), tidak pernah menggagalkan
  keseluruhan panggilan. Server tanpa kapabilitas prompts =
  kosong, bukan error. Paginasi yang putus di tengah
  mengembalikan prompt yang sudah terkumpul plus `Err` penanda
  daftar mungkin tidak lengkap.
- `GetPrompt` menjalankan `prompts/get` dengan argumen dan
  me-render pesan ke teks (`MCPPromptMessage{Role, Text}`):
  konten teks apa adanya; konten non-teks jadi placeholder
  singkat yang menyebut yang dihilangkan, mis.
  `[image content omitted (image/png)]`,
  `[embedded resource omitted: <uri>]` (teks resource sengaja
  tidak di-inline). Server tak dikenal, server tanpa kapabilitas
  prompts, prompt tak dikenal, dan argumen wajib yang hilang
  semuanya error yang jelas.
- **Keamanan:** isi prompt adalah instruksi pihak ketiga dari
  server MCP, bukan dari user/host. Host hanya boleh
  meng-expand prompt atas invokasi eksplisit user (user memilih
  dari menu dan mengisi argumennya) dan tidak pernah menyuntik
  teks prompt ke percakapan atas inisiatif sendiri.
- Perilaku tool MCP tidak berubah.
