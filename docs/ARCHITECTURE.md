# Valheim Server UI — Architecture

Status: v1 design, approved 2026-09-09. Owner: jonasthim.
This document is the source of truth for implementers. If code and this document
disagree, fix one of them in the same PR.

## 1. Goal

A self-hosted web application that installs, configures, runs, backs up and mods
one or more **Valheim dedicated servers** on a single Linux host. It ships as a
single static Go binary with the React frontend embedded, plus a small set of
systemd/sudo files installed by `deploy/install.sh`.

Decisions locked with the owner (see `docs/DECISIONS.md` for rationale):

| Topic            | Decision                                                                 |
|------------------|--------------------------------------------------------------------------|
| Game runtime     | Native install via SteamCMD, each instance a systemd unit `valheim@<id>` |
| Stack            | Go 1.26 backend + React 19/TypeScript/Vite frontend, one binary          |
| Instances        | Multiple per host, fully isolated (own game install, save dir, ports)    |
| Privileges       | Manager runs as unprivileged `valheim` user; narrow sudo wrapper for systemctl |
| Auth             | Multi-user, roles `admin`/`operator`/`viewer`; local accounts **and** one OIDC provider |
| Mods             | BepInEx + Thunderstore browse/install/update with dependency resolution  |
| Backups          | Manager-side zip backups, retention, restore, world upload/download      |
| Scheduling       | Cron-based restarts, backups, update checks/auto-update                  |
| Packaging        | `install.sh` + systemd unit, linux/amd64 only                            |

## 2. System context

```
                 HTTPS (reverse proxy: Caddy/nginx, user-provided)
 Browser  ───────────────────────────────►  valheim-ui  (Go, :8080, user=valheim)
                                              │  │  │  │
             ┌────────────────────────────────┘  │  │  └──────────────► Thunderstore API (HTTPS)
             ▼                                   │  └────────► SteamCMD (subprocess)  ──► Steam CDN
   sudo -n /usr/local/lib/valheim-ui/unitctl     ▼
             │                        /var/lib/valheim/**  (SQLite, instances, backups, cache)
             ▼
   systemd  valheim@<id>.service ──► ExecStart=/usr/local/bin/valheim-ui launch --instance <id>
                                          │  reads instances/<id>/launch.json, execs
                                          ▼
                                 valheim_server.x86_64  (stdout → instances/<id>/logs/console.log)
                                          ▲
                                 UDP <port>, <port+1> (A2S query)  ◄── manager polls A2S
```

There are exactly three trust boundaries:

1. **Browser ↔ manager**: authenticated HTTP API with role checks and audit log.
2. **Manager ↔ root**: only via `unitctl`, a root-owned shell wrapper that accepts
   `start|stop|restart|enable|disable` and an instance id matching
   `^[a-z0-9][a-z0-9-]{0,31}$`. Nothing else is granted in sudoers.
3. **Manager ↔ game process**: the manager never talks to the game directly. It
   writes `launch.json`, asks systemd to start the unit, tails the console log file
   and polls the A2S query port. Valheim has no RCON; there is no command channel.

## 3. On-disk layout

All paths below are relative to `data_dir` (default `/var/lib/valheim`), owned by
`valheim:valheim`, mode 0750. The manager config lives in `/etc/valheim-ui/config.yaml`.

```
/var/lib/valheim/
├── manager.db                      SQLite database (WAL mode)
├── steamcmd/                       SteamCMD install (steamcmd.sh, linux32/...)
├── cache/
│   └── registries/<id>/index.sqlite  cached package index per registry (separate from app DB)
│       registries/<id>/pkgs/<owner>-<name>-<ver>.zip   downloaded packages
├── jobs/<job-id>.log               job output logs
└── instances/<id>/
    ├── launch.json                 rendered launch contract (0600), see §7
    ├── server/                     game install (SteamCMD force_install_dir)
    │   ├── valheim_server.x86_64
    │   ├── steamapps/appmanifest_896660.acf   (buildid lives here)
    │   ├── BepInEx/ doorstop_libs/ start_server_bepinex.sh ...   (when BepInEx installed)
    │   └── BepInEx/plugins/<owner>-<name>/    one folder per managed mod
    ├── save/                       passed as -savedir
    │   ├── worlds_local/<World>/_main.<N>.{fwl2,db2,chunks,ok} + *.chunk   (Valheim 1.0+)
    │   ├── worlds_local/<World>.db, <World>.fwl                            (legacy, pre-1.0)
    │   ├── adminlist.txt bannedlist.txt permittedlist.txt
    ├── backups/<id>-<world>-<UTC timestamp>-<kind>.zip
    └── logs/console.log (+ rotated console-<ts>.log)
```

Instance ids are slugs, immutable, used verbatim in unit names and paths.

## 4. Backend structure (Go module `github.com/jonasthim/valheim-server-ui`)

```
cmd/valheim-ui/main.go        subcommands: serve (default) | launch | admin | migrate | version
internal/
  config/      load /etc/valheim-ui/config.yaml + VALHEIM_UI_* env overrides
  domain/      shared types & enums (Instance, InstanceConfig, Status, Job, User, Role, events)
  db/          sqlite open (modernc, WAL, busy_timeout), goose migrations embedded from db/migrations
  auth/        argon2id passwords, sessions, RBAC middleware, OIDC (go-oidc), setup flow
  api/         chi router, one *_handlers.go per resource, JSON helpers, SSE endpoint
  events/      in-process pub/sub bus feeding SSE
  instance/    instance service: CRUD, validation, path helpers, launch.json rendering, pending-restart tracking
  launcher/    `valheim-ui launch` implementation (reads launch.json, applies BepInEx env, execve)
  supervisor/  Supervisor interface + systemd (sudo unitctl) impl + direct (child process) impl
  logs/        console.log tailer, line parser (players, ready, join code), rotation
  query/       A2S_INFO UDP client (with challenge handling)
  steam/       SteamCMD wrapper: install/update/validate, buildid read, remote buildid check
  jobs/        job runner: per-instance serial queue, log file + event streaming, cancel
  backup/      zip create/restore, retention, world import/export
  scheduler/   robfig/cron driven schedules → jobs
  mods/        BepInEx install/enable, Thunderstore client+cache+search, package installer, cfg parser
  players/     adminlist/bannedlist/permittedlist read/write, known-players registry
  audit/       audit log writes
web/           Vite + React + TypeScript + Mantine, built into web/dist and embedded
deploy/        install.sh, valheim-ui.service, valheim@.service, unitctl, sudoers, config.example.yaml
docs/          this file, openapi.yaml, WORKPLAN.md, DECISIONS.md, RUNBOOK.md
```

### 4.1 Libraries (pinned in go.mod; do not add others without a note in the PR)

| Need         | Library                                         |
|--------------|-------------------------------------------------|
| Router       | `github.com/go-chi/chi/v5`                       |
| SQLite       | `modernc.org/sqlite` (pure Go, CGO_ENABLED=0)    |
| Migrations   | `github.com/pressly/goose/v3` (embedded SQL)     |
| OIDC         | `github.com/coreos/go-oidc/v3`, `golang.org/x/oauth2` |
| Passwords    | `golang.org/x/crypto/argon2`                     |
| Cron         | `github.com/robfig/cron/v3`                      |
| File watch   | `github.com/fsnotify/fsnotify`                   |
| YAML         | `gopkg.in/yaml.v3`                               |
| IDs          | `github.com/google/uuid`                         |
| Testing      | stdlib `testing` + `github.com/stretchr/testify` |
| Logging      | stdlib `log/slog`                                |

Frontend: `react`, `react-router-dom`, `@tanstack/react-query`, `@mantine/core|hooks|form|notifications|modals|dropzone`, `@tabler/icons-react`, `openapi-typescript` (dev, generates `web/src/api/schema.d.ts` from `docs/openapi.yaml`).

## 5. Data model

Authoritative DDL is `internal/db/migrations/00001_init.sql`. Summary:

| Table            | Purpose                                                                                   |
|------------------|-------------------------------------------------------------------------------------------|
| `users`          | id, username (unique, lowercase), display_name, email, password_hash (nullable for OIDC-only), role, disabled, timestamps |
| `user_identities`| (provider, subject) → user_id; links OIDC subjects to users                               |
| `sessions`       | id (sha256 of cookie token), user_id, created/expires/last_seen, ip, user_agent           |
| `settings`       | single-row JSON document (auth/OIDC, update check interval, thunderstore refresh, defaults)|
| `instances`      | id (slug), name, config_json (InstanceConfig), autostart, pending_restart, installed_buildid, latest_buildid, buildid_checked_at, timestamps |
| `jobs`           | id (uuid), type, instance_id (nullable), status, requested_by, created/started/finished, error, summary_json |
| `backups`        | id, instance_id, world_name, kind (manual/scheduled/pre_update/pre_restore/uploaded), filename, size_bytes, note, created_at |
| `schedules`      | id, instance_id, kind (restart/backup/update/announce/command/save), cron_expr, enabled, only_when_empty, payload_json, lead_seconds, last_run_at, last_result, last_job_id |
| `mods`           | id, instance_id, source (thunderstore/manual), owner, name, version, enabled, files_json (relative paths), installed_at, updated_at; unique(instance_id, owner, name) |
| `players`        | instance_id, platform_id, name, first_seen_at, last_seen_at, session_count; PK(instance_id, platform_id) |
| `audit_log`      | id, ts, user_id, username, action, instance_id, target, details_json, ip                   |

Settings, instance config and job summaries are JSON columns validated in Go;
this avoids schema churn for option-heavy objects. Everything that is queried or
joined (ids, kinds, timestamps, enabled flags) is a real column.

### 5.1 InstanceConfig (JSON, see `internal/domain/instance.go`)

| Field                 | Type / values                                                                 | Valheim flag            |
|-----------------------|--------------------------------------------------------------------------------|-------------------------|
| `name`                | string 1..64, must not contain the password                                    | `-name`                 |
| `world`               | string `^[A-Za-z0-9_\- ]{1,32}$`                                                | `-world`                |
| `password`            | string, 5..32 chars, required                                                  | `-password`             |
| `port`                | int 1024..65000; instance uses port..port+2; ranges must not overlap on host    | `-port`                 |
| `public`              | bool                                                                           | `-public 0/1`           |
| `crossplay`           | bool                                                                           | `-crossplay`            |
| `preset`              | `""`, normal, casual, easy, hard, hardcore, immersive, hammer                  | `-preset`               |
| `modifiers`           | object: combat∈{veryeasy,easy,hard,veryhard}, deathpenalty∈{casual,veryeasy,easy,hard,hardcore}, resources∈{muchless,less,more,muchmore,most}, raids∈{none,muchless,less,more,muchmore}, portals∈{casual,hard,veryhard}; omit key = default | `-modifier k v` (repeated) |
| `setkeys`             | subset of {nobuildcost, playerevents, passivemobs, nomap, fire}                      | `-setkey k` (repeated)  |
| `save_interval_sec`   | int, default 1800                                                              | `-saveinterval`         |
| `game_backups`        | int, default 4  (Valheim's own rolling saves)                                  | `-backups`              |
| `game_backup_short_sec` | int, default 7200                                                            | `-backupshort`          |
| `game_backup_long_sec`  | int, default 43200                                                           | `-backuplong`           |
| `extra_args`          | []string, advanced, passed verbatim after generated args                       |                         |
| `bepinex_enabled`     | bool (only honoured when BepInEx is installed)                                 | doorstop env            |
| `backup_keep_last`    | int, default 10 (manager backups, non-manual kinds)                            |                         |
| `backup_keep_days`    | int, default 30                                                                |                         |
| `backup_before_update`| bool, default true                                                             |                         |

Always appended: `-savedir <data>/instances/<id>/save -nographics -batchmode`.
Argument order is deterministic (the order of the table) so `launch.json` diffs are stable.

## 6. Process supervision

```go
// internal/supervisor/supervisor.go
type State string // "stopped" | "starting" | "running" | "stopping" | "failed"

type Status struct {
    State      State
    PID        int
    Since      time.Time   // last state change, zero if unknown
    Autostart  bool
    Detail     string      // e.g. systemd Result= on failure
}

type Supervisor interface {
    Start(ctx context.Context, id string) error
    Stop(ctx context.Context, id string) error      // graceful: SIGINT, wait TimeoutStopSec
    Restart(ctx context.Context, id string) error
    Status(ctx context.Context, id string) (Status, error)
    SetAutostart(ctx context.Context, id string, on bool) error
}
```

**systemd implementation** (production): mutations run
`sudo -n <unitctl_path> <action> <id>`; status runs
`systemctl show valheim@<id>.service --property=ActiveState,SubState,MainPID,ExecMainStartTimestamp,Result,UnitFileState`
without sudo (read-only D-Bus access is allowed for any user). Mapping:
`active/running→running`, `activating→starting`, `deactivating→stopping`,
`failed→failed`, `inactive→stopped`. The service template is installed once by
`install.sh` at `/etc/systemd/system/valheim@.service` and never edited by the
manager; per-instance differences live entirely in `launch.json`.

**direct implementation** (development, tests, and production on Windows): the
manager spawns `<self> launch --instance <id>` as a child, redirects
stdout/stderr to `logs/console.log`, stops with SIGINT then SIGKILL after 120 s.
Documented limitation: instances die when the manager exits. On Windows the
stop request is a one-word line (`stop`, then `kill`) on the launcher's stdin
(`internal/supervisor/proc_windows.go`), because the launcher is a proxy in
front of the game there (§7); the manager, running as the `valheim-ui` Windows
service, starts instances flagged autostart when it starts
(`cmd/valheim-ui/autostart.go`), which is systemd's job on Linux.

The `instance` service adds one derived state on top: `not_installed` when
`server/valheim_server.x86_64` (`valheim_server.exe` on Windows,
`domain.ServerBinaryName`) does not exist. `ready` (world loaded, accepting
players) is derived from the console log, not from systemd.

## 7. Launch contract (`launch.json`)

Written by the manager before every start; read by `valheim-ui launch`, which runs
as the same user with `WorkingDirectory=<server dir>`.

```json
{
  "version": 1,
  "instance_id": "main",
  "server_dir": "/var/lib/valheim/instances/main/server",
  "log_dir": "/var/lib/valheim/instances/main/logs",
  "args": ["-name", "Our Server", "-port", "2456", "-world", "Midgard", "-password", "s3cret",
           "-public", "1", "-savedir", "/var/lib/valheim/instances/main/save", "-crossplay",
           "-modifier", "combat", "hard", "-setkey", "nomap", "-saveinterval", "1800",
           "-backups", "4", "-backupshort", "7200", "-backuplong", "43200",
           "-nographics", "-batchmode"],
  "bepinex": true
}
```

Launcher algorithm:

1. `chdir(server_dir)`; env = process env + `SteamAppId=892970` +
   `LD_LIBRARY_PATH=./linux64:$LD_LIBRARY_PATH`.
2. If `bepinex` and `./start_server_bepinex.sh` exists: parse every `export KEY=VALUE`
   line between the first and second `####` marker lines, expanding `$VAR` / `${VAR}`
   against the env built so far (values may be double-quoted). Apply them. If the
   script is missing, apply the known defaults for BepInEx 5.4.23xx
   (`DOORSTOP_ENABLED=1`, `DOORSTOP_TARGET_ASSEMBLY=./BepInEx/core/BepInEx.Preloader.dll`,
   `LD_LIBRARY_PATH=./doorstop_libs:$LD_LIBRARY_PATH`, `LD_PRELOAD=libdoorstop_x64.so:$LD_PRELOAD`).
   This parsing exists because the variable names changed between pack versions
   (5.4.2202 used `DOORSTOP_ENABLE=TRUE` / `DOORSTOP_INVOKE_DLL_PATH`).
3. Print one line `[valheim-ui] launching valheim_server.x86_64 <args with password masked>`.
4. `syscall.Exec("./valheim_server.x86_64", ["./valheim_server.x86_64", args...], env)`.

Because the launcher `exec`s, systemd's `KillSignal=SIGINT` reaches the game
process directly, which is what triggers Valheim's graceful world save.

**Windows** (`internal/launcher/run_windows.go`) has no exec and no signals. The
launcher stays alive as a proxy: it spawns `valheim_server.exe` as a child inside
a job object with `KILL_ON_JOB_CLOSE` (the game cannot outlive the proxy), keeps
the game on its own hidden console (the supervisor starts the proxy with
`CREATE_NO_WINDOW`), and reads one-word commands from stdin: `stop` becomes
`GenerateConsoleCtrlEvent(CTRL_C_EVENT)` on that console, which the dedicated
server treats exactly like SIGINT (save, exit 0); `kill` terminates it. The
proxy ignores the Ctrl+C itself and exits with the game's exit code. Step 1
sets only `SteamAppId` (no `LD_*`, no `HOME`). BepInEx's Doorstop reads
`doorstop_config.ini` on Windows rather than the environment, so step 2 also
appends `--doorstop-enabled true --doorstop-target-assembly <abs preloader>` to
the game arguments when mods are on, and `--doorstop-enabled false` when they
are off but the pack's `winhttp.dll` proxy is present (it would otherwise load
with the ini's defaults). Everything else, including `launch.json`, is shared.

## 8. Logs, readiness and players

- The unit has `StandardOutput=append:<instance>/logs/console.log`. Before each
  start the manager rotates `console.log` if it exceeds 20 MB (rename to
  `console-<ts>.log`, keep 5). The file is only ever rotated while the unit is inactive.
- `logs.Tailer` follows the file with fsnotify (poll fallback 1 s), emits
  `instance.log` events and feeds `logs.Parser`.
- The parser is table-driven regex over lines of the form
  `MM/DD/YYYY HH:MM:SS: <message>` (prefix optional). Known messages (best effort,
  Valheim changes them between patches; the parser must never fail on unknown lines):

| Message pattern                                                     | Meaning                            |
|---------------------------------------------------------------------|------------------------------------|
| `Game server connected`                                             | ready=true                         |
| `Session "<name>" with join code <code> and IP <ip>:<port> is active with <n> player(s)` | join code + player count (crossplay) |
| `Got connection SteamID <id>` / `Got handshake from client <id>`    | connection opened (platform id)    |
| `Got character ZDOID from <name> : <a>:<b>`                         | player spawned (name); first one after a connection binds name→id |
| `Closing socket <id>` / `Peer <id> has wrong password`              | connection closed                  |
| `World saved ( <ms>ms )`                                            | save completed                     |
| `Steam game server initialized` / `Load world` / `Server shutdown`  | lifecycle info                     |

- Authoritative player count comes from A2S_INFO on UDP `port+1`, polled every 15 s
  while running (handles the S2C_CHALLENGE round-trip). Names come from the log
  heuristic; the UI shows both and labels the names as best effort.
- Known players are persisted to `players` on every join and exposed for the
  admin/ban/permit editors (one click to add a seen player to a list).

## 9. Jobs

Every long-running or exclusive operation is a `Job`: `install`, `update`,
`backup`, `restore`, `mod_install`, `mod_update`, `mod_uninstall`, `bepinex_install`,
`scheduled_restart`, `thunderstore_refresh`, `world_import`.

- One worker per instance (jobs for the same instance are serialised); global jobs
  (thunderstore_refresh) use instance id `""`. At most 4 workers run concurrently.
- A job writes its output to `jobs/<id>.log` through a `jobs.Logger` that also
  publishes `job.log` events. Status transitions publish `job.updated`.
- Jobs receive a cancellable `context.Context`; SteamCMD and downloads honour it.
- Jobs that need the instance stopped (`update`, `restore`, `world_import`,
  `bepinex_install`) stop it themselves if `stop_if_running` was requested,
  otherwise fail fast with `409 instance_running`. They restart it afterwards if it
  was running before.
- `update` = optional `pre_update` backup → `steamcmd +app_update 896660 validate`
  → refresh `installed_buildid` → start if previously running.

## 10. Backups and worlds

- Two save layouts exist and `internal/backup/worldfiles.go` is the only code that
  knows either: Valheim 1.0 (l-1.0.7+) writes a directory `worlds_local/<World>/`
  with one committed generation `_main.<N>.fwl2/.db2/.chunks/.ok` plus
  `<x>_<y>__<kind>_<gen>.chunk` files (each chunk has its own generation and is
  rewritten only when dirty; `.ok` is written last and marks the generation
  complete); pre-1.0 servers wrote a flat `<World>.db` + `<World>.fwl` pair. A
  migrated world keeps the pair next to the directory; the directory is
  authoritative. Valheim's rolling copies (`<World>_backup_auto-<ts>` as files or
  directories) are never listed.
- Backup = zip of the world's files in whichever layout(s) exist -- every file of
  `worlds_local/<World>/` as `worlds_local/<World>/<file>`, and/or
  `worlds_local/<World>.db` + `.fwl` (+ `.old` siblings) -- plus `adminlist.txt`
  `bannedlist.txt` `permittedlist.txt` + `manifest.json`
  (`instance_id, world, created_at, kind, valheim_buildid, app_version, files`).
- Legacy copy order is `.fwl` then `.db`; Valheim writes `.new` then renames, so live
  backups are consistent enough (this mirrors Valheim's own `-backups` behaviour).
  For the directory layout a live backup may include a generation without its
  `.ok`; restore and the game both ignore it.
- Restore and world import **replace** the target world completely (legacy pair,
  `.old` siblings and the directory) before writing, because Valheim loads the
  highest committed generation it finds and would silently prefer the newer copy.
- Retention runs after every non-manual backup: keep the newest `backup_keep_last`
  and delete anything older than `backup_keep_days`; **manual and uploaded backups
  are never auto-deleted**.
- Restore takes a backup id or an uploaded zip; always creates a `pre_restore`
  backup first; requires the instance stopped.
- Worlds tab lists worlds in either layout, shows which is active, allows upload of a
  `.db`+`.fwl` pair or a zip containing a pair or a world directory, download as zip,
  delete inactive.
- **Game backups.** Valheim's own rolling copies (`-backups N`; sibling entries named
  `<World>_backup_auto|cloud|restore-<YYYYMMDDHHMMSS>` in `worlds_local`) are hidden from
  the worlds list and shown on the Backups tab under "Game backups"
  (`GET /instances/{id}/game-backups`, viewer). Restore
  (`POST /instances/{id}/game-backups/{name}/restore`, operator, `stop_if_running`) is a
  job: stop the instance, take a `pre_restore` backup of the current save, swap the copy
  in (the copy itself stays in place), switch the active world if needed, start again.
  Copies without a committed save are listed but not restorable.

## 11. Scheduling and updates

- `schedules` rows are loaded into one `robfig/cron` instance (cron spec with
  optional seconds disabled; standard 5-field, validated on write, timezone = host).
- Kinds: `restart` (skip if `only_when_empty` and A2S players > 0), `backup`,
  `update` (check remote buildid; if newer, run an `update` job, respecting
  `only_when_empty`), and three instant agent actions that produce no job:
  `announce` (broadcast `message` to players), `command` (send the stored
  agent `command`, validated like `POST /agent/command`) and `save`. With no
  agent configured these record `skipped`, not `failed`. `message`/`command`
  live in `payload_json`; a `restart` row carries its own `lead_seconds`.
- Remote build id: `steamcmd +login anonymous +app_info_update 1 +app_info_print 896660 +quit`,
  regex `"public"\s*\{[^}]*?"buildid"\s*"(\d+)"`. Installed build id: `"buildid"\s*"(\d+)"`
  in `server/steamapps/appmanifest_896660.acf`. A global ticker checks every
  `settings.updates.check_interval_minutes` (default 60) and publishes
  `update.available`; applying is only done by schedules or by hand.
- Valheim has no built-in server-side broadcast, but the Valheim UI Agent adds one.
  A graceful restart (`scheduler.EnqueueRestart`, shared by the manual restart
  endpoint and scheduled restarts) broadcasts a shrinking countdown to connected
  players through the agent, waits, then restarts; with nobody online (or no
  agent) it restarts immediately. The manual restart picks the delay in the UI;
  a scheduled restart uses its own `lead_seconds`, falling back to
  `scheduledRestartLeadSeconds` (120) when unset.
  `POST /instances/{id}/restart` takes `delay_seconds` (0 = instant, 200 status;
  >0 = a `restart` job, 202) — see docs/openapi.yaml.

## 12. Mods

- **BepInEx**: Thunderstore package `denikson/BepInExPack_Valheim`. The zip contains a
  top-level folder `BepInExPack_Valheim/` whose contents are copied into `server/`.
  `installed` = `server/BepInEx/core/BepInEx.Preloader.dll` exists; version is read
  from the `manifest.json` we store at `server/BepInEx/valheim-ui-pack.json` on install.
  Enabling/disabling is `InstanceConfig.bepinex_enabled` (launch env), no file moves.
- **Registries**: the browse/install path supports N Thunderstore-compatible package
  registries (`internal/mods.Registries`), each a Thunderstore-compatible v1 index. Two
  ship enabled: `thunderstore` (the default) and `hexium` (`valheim.hexium.gg`). A mod
  records the registry it came from as its `source`. Update checks compare the mod's
  `owner-name` across **all** registries and offer the newest (latest wins); updating
  pulls from whichever registry has that version and switches the mod's `source` to it.
  Dependency resolution for an install/update runs within the registry that install
  came from. Package downloads are restricted to the source registry's own hosts
  (Thunderstore `thunderstore.io`, Hexium `hexium.gg`), enforced on every redirect hop.
  BepInEx is always installed from the default registry. The description below is the
  Thunderstore registry; Hexium behaves identically with its own index URL and CDN.
- **Thunderstore client**: `GET https://thunderstore.io/c/valheim/api/v1/package/`
  is streamed one package at a time into a per-registry SQLite cache on disk,
  refreshed every `settings.thunderstore.index_refresh_hours` (default 6) or on
  demand. An unsuccessful refresh leaves the previous SQLite snapshot available.
  Legacy `index.json` and `index.ts` files are ignored and may be deleted; after an
  upgrade, the catalog is empty until the first successful refresh. Search queries
  the cache without loading version histories: case-insensitive substring
  on `full_name`/`name`/`owner`/latest description, filters `category`, excludes
  deprecated by default, sorts `rating|downloads|updated|name`, paged 50. Package
  detail may additionally call
  `https://thunderstore.io/api/experimental/package/{owner}/{name}/`.
  Downloads: `https://thunderstore.io/package/download/{owner}/{name}/{version}/`.
  Set `User-Agent: valheim-server-ui/<version> (+https://github.com/jonasthim/valheim-server-ui)`.
- **Dependency resolution**: BFS over `dependencies` (`owner-name-version` strings,
  where the version may carry a semver prerelease or build suffix such as
  `2.6.0-beta.3`); `denikson-BepInExPack_Valheim` is satisfied by the BepInEx
  install step, never treated as a mod. Versions compare with semver precedence
  (a prerelease sorts below its release; build metadata is ignored).
  Already-installed mods at ≥ required version are skipped; lower versions are
  upgraded. A plan is computed first and shown in the job log
  before any download.
- **Package extraction rules** (mirrors r2modman for Valheim). For each entry in the
  zip, after stripping a single top-level wrapper folder if every entry shares one:
  - `BepInEx/**` → `server/BepInEx/**` (verbatim)
  - `plugins/**`, `patchers/**`, `core/**` → `server/BepInEx/<dir>/<owner>-<name>/**`
  - `config/**` → `server/BepInEx/config/**` (never overwrite an existing cfg)
  - `manifest.json`, `icon.png`, `README.md`, `CHANGELOG.md` → `server/BepInEx/plugins/<owner>-<name>/`
  - anything else → `server/BepInEx/plugins/<owner>-<name>/**`
  Every written path is recorded in `mods.files_json`; uninstall deletes those files
  and then empty parent dirs (never cfg files). Zip-slip is rejected.
- **Enable/disable**: rename each managed `*.dll` to `*.dll.disabled` and back.
- **Config editor**: lists the regular files `*.cfg`, `*.yml`, `*.yaml` and `*.json`
  (case-insensitive) directly in `server/BepInEx/config` (no subdirectories, symlinks or
  dotfiles). Each file reports its `format` (`cfg|yaml|json`). `.cfg` files get the typed
  view: the parser understands BepInEx cfg (`[Section]`, `## description` lines,
  `# Setting type:`, `# Default value:`, `# Acceptable values:` comments preceding
  `Key = Value`); save rewrites only value lines, preserving all comments and order, and a
  raw-text mode exists as fallback. YAML and JSON files are raw-text only (`entries` is
  always empty, `values` updates are rejected): on save the backend syntax-checks the text
  (`yaml.v3`, `encoding/json`; the error names the line) and stores it byte for byte, never
  parsing and rewriting it, so comments and formatting survive. Uninstall never deletes
  these files either.
- Any mod or config mutation while the instance is running sets `pending_restart`.

## 13. Authentication, authorisation, audit

- **Roles**: `viewer` (read-only, secrets masked) < `operator` (run/configure
  instances, backups, mods, players, schedules) < `admin` (+ users, settings,
  create/delete instances). Enforced by `auth.RequireRole(min)` middleware per route;
  the OpenAPI spec annotates each operation with `x-role`.
- **UI gating rule**: controls a role cannot use are hidden, never rendered disabled;
  the exception is toggles and switches (autostart, schedule enabled, mod enabled),
  which render disabled so the current state stays visible. Pages re-check the role
  inside the component even when the route is already role-gated.
- **Local login**: argon2id (t=3, m=64 MiB, p=4), constant-time compare, 5 failed
  attempts per username → 5 min lockout (in-memory). Passwords ≥ 10 chars.
- **Sessions**: 32 random bytes, base64url in cookie `vsui_session`
  (HttpOnly, SameSite=Lax, Secure unless `config.insecure_cookies`), stored hashed
  (sha256). Idle expiry 7 d, absolute 30 d. Logout deletes the row.
- **CSRF**: all mutating requests must carry `X-Requested-With: valheim-ui` and an
  `Origin`/`Referer` matching `base_url` when present. Cookies are SameSite=Lax.
- **OIDC**: one provider configured by an admin in Settings (issuer, client id/secret,
  scopes default `openid profile email groups`, provider display name). Auth code
  flow with PKCE, state and nonce in a short-lived cookie. Claims come from the
  verified ID token, supplemented by UserInfo for keys the token lacks (ID token
  wins; UserInfo ignored on subject mismatch). Identity key is `(issuer, sub)`.
  On first login create a user (`auto_create_users`) with role from
  `role_mapping` (groups claim → role, highest wins) else `default_role`; if
  `sync_roles` is on, re-evaluate on every login. Username = `preferred_username`
  or email local part, de-duplicated with a numeric suffix. `local_login_enabled`
  can be switched off once OIDC works; the CLI `valheim-ui admin reset-password`
  is the break-glass path and the last admin cannot be deleted or demoted.
  Operator guide with provider recipes: `docs/OIDC.md`.
- **First run**: while `users` is empty the SPA shows `/setup`, which calls
  `POST /api/v1/auth/setup` to create the first admin. The endpoint 404s afterwards.
- **Audit**: every mutating endpoint writes an `audit_log` row
  (`instance.start`, `instance.config.update`, `backup.restore`, `user.create`, …).
  Viewable by admins at `/audit`.

## 14. HTTP API

Contract: `docs/openapi.yaml` (OpenAPI 3.1). Conventions:

- Base path `/api/v1`, JSON everywhere except file uploads (multipart) and
  downloads (`application/zip`) and `/events` (SSE).
- Errors: `{"error": {"code": "instance_running", "message": "…", "details": {...}}}`
  with codes listed in the spec; validation errors use code `validation_failed` and
  `details.fields[{field, message}]`.
- Long operations return `202 {"job": Job}`; the client follows `job.updated` events.
- `GET /api/v1/events?instance=<id>` is Server-Sent Events. Event names:
  `instance.status`, `instance.log`, `instance.players`, `job.updated`, `job.log`,
  `update.available`, `heartbeat` (every 25 s). Data is JSON. Clients re-fetch
  state on reconnect; there is no replay.
- The Go server serves `web/dist` (embedded) at `/` with SPA fallback to
  `index.html` for non-API paths, `Cache-Control: no-cache` for `index.html` and
  immutable caching for hashed assets.

## 15. Frontend

- Vite + React 19 + TypeScript strict + Mantine 9 + TanStack Query + React Router 7.
- `web/src/api/client.ts` is a thin typed fetch wrapper; types come from
  `web/src/api/schema.d.ts` generated by `npm run gen:api` from `docs/openapi.yaml`.
  Never hand-write API types.
- `web/src/features/<area>/` holds pages and components per area:
  `auth`, `dashboard`, `instances` (overview/config/console/players/worlds/backups/mods/schedules tabs),
  `jobs`, `users`, `settings`, `audit`, `account`.
- One `EventSource` per page session (`useEvents()` hook) dispatching into React
  Query caches (`instance.status` → invalidate/patch instance queries; `job.updated`
  → patch job lists; `instance.log` → ring buffer of 2000 lines for the console).
- Role gating: `useAuth()` exposes `user.role`; buttons the role cannot use are not
  rendered (the API enforces regardless).
- Route map: `/setup`, `/login`, `/` (dashboard), `/instances/new`,
  `/instances/:id/(overview|console|config|players|worlds|backups|mods|schedules)`,
  `/jobs`, `/users`, `/settings`, `/audit`, `/account`.

## 16. Deployment

Install is a single command with nothing else to download by hand:

```
curl -fsSL https://raw.githubusercontent.com/jonasthim/valheim-server-ui/main/deploy/install.sh | sudo bash
```

This works because `deploy/install.sh` is fully self-contained: `unitctl`,
`sudoers.d/valheim-ui`, `valheim-ui.service`, `valheim@.service` and
`config.example.yaml` are embedded in it as heredocs, generated from the
standalone files of the same names by `deploy/build-installer.sh` (template:
`deploy/install.sh.in`, markers `# @@INCLUDE <name>@@`). Those standalone files
remain the source of truth and are what implementers edit; `make deploy-sync`
regenerates `deploy/install.sh` from them, and CI (`make deploy-sync-check`,
also run in the release job) fails the build if the committed file has
drifted. `deploy/install.sh` is committed so the `raw.githubusercontent.com`
URL above always serves a working, current installer.

**Binary layout** (fixed; a concurrent piece of the manager, `self-upgrade`,
depends on it — see §6 and RUNBOOK.md §11):

```
/var/lib/valheim/bin/                 owned root:root, mode 0755
├── valheim-ui                        the real binary, owned root:root, mode 0755
└── valheim-ui.prev                   previous binary, kept for rollback (upgrades only)
/var/lib/valheim/staging/             owned valheim:valheim, mode 0750
├── valheim-ui.new                    a verified download waiting for unitctl apply-upgrade
└── prev.version                      version the last upgrade replaced (for the UI)
/usr/local/bin/valheim-ui             symlink -> /var/lib/valheim/bin/valheim-ui
```

**Windows layout** (`deploy/install.ps1`, RUNBOOK.md §13): the manager runs as
the Windows service `valheim-ui` under the virtual account
`NT SERVICE\valheim-ui`; the binary lives at `%ProgramFiles%\valheim-ui\valheim-ui.exe`
(with `VERSION` marker and `.prev` after an upgrade), data under
`%ProgramData%\valheim-ui` (config.yaml, instances, steamcmd, manager.log). The
service account has Modify on both, so the manager swaps its own binary on
upgrade (a running .exe can be renamed); the release asset is
`valheim-ui_windows_amd64.zip`. There is no unitctl and no root-owned binary
on Windows: the service is the only privileged boundary (see SECURITY.md).
Restart-after-upgrade relies on the service's recovery actions: the process
exits without reporting `SERVICE_STOPPED`, the SCM counts that as a failure
and restarts it.

The binary is root-owned so that neither the manager nor a game process
(mods run in it as the same `valheim` user) can rewrite it. Self-upgrade
therefore has two halves: the manager downloads, verifies and stages a release
as `valheim`, and `unitctl apply-upgrade <tag>` (the sudo wrapper, root)
re-verifies the staged file against the digest published in that release's
`SHA256SUMS` before swapping it in. `/usr/local/bin/valheim-ui` — a plain
symlink — is what `ExecStart=`, `sudo -u valheim ... valheim-ui ...` and
everything in RUNBOOK.md actually invoke; `install.sh` creates and refreshes it
on every install/upgrade with `ln -sfn`. Root never executes the managed binary
(the installer runs it as `valheim` to read its version).

`deploy/install.sh` (run as root on Debian 12+/Ubuntu 22.04+, x86_64):

1. `apt-get install` runtime deps: `lib32gcc-s1 lib32stdc++6 libsdl2-2.0-0 libpulse0 libatomic1 ca-certificates curl tar unzip sudo`
   (skippable with `--skip-deps`).
2. Create system user `valheim` (home `/var/lib/valheim`, nologin), directory tree (§3),
   plus root-owned `/var/lib/valheim/bin` (0755) and `valheim`-owned `staging/` (0750).
3. Install the `valheim-ui` binary into the layout above: from a downloaded and
   checksum-verified GitHub release asset (default: latest, or `--version
   vX.Y.Z`; resolved via the redirect of `.../releases/latest`, falling back to
   the GitHub API) or from `--binary <path>` for a local build (skips
   download/verification). `unitctl` to `/usr/local/lib/valheim-ui/unitctl`
   (root:root 0755), sudoers drop-in `/etc/sudoers.d/valheim-ui` (validated
   with `visudo -c`), units `valheim-ui.service` and `valheim@.service`,
   `/etc/valheim-ui/config.yaml` (only if absent).
4. Download SteamCMD (`https://steamcdn-a.akamaihd.net/client/installer/steamcmd_linux.tar.gz`)
   into `/var/lib/valheim/steamcmd` and run it once as `valheim` to self-update.
5. `systemctl daemon-reload && systemctl enable --now valheim-ui`; print the URL and
   the note that first visit creates the admin account.

Idempotent: re-running upgrades the binary (keeping the previous one as
`valheim-ui.prev`) and unit files without touching data. `--uninstall` removes
units, sudoers, the symlink and the bin directory but keeps `/var/lib/valheim`.
`--check` performs no writes: it prints the installed vs. latest/target version
and, for every step above, whether it is already up to date or would change
(composes with `--uninstall` too).

Manager unit essentials: `User=valheim`, `ProtectSystem=strict`,
`ReadWritePaths=/var/lib/valheim`, no `NoNewPrivileges` and no seccomp-backed
sandboxing option at all (systemd before v255 implies `NoNewPrivileges` for a
`User=` unit that uses one, and either stops the setuid `sudo` that `unitctl`
relies on; ADR-019), `Restart=always`, `RestartSec=3` — a clean `exit(0)` after a self-upgrade swap
is what triggers the restart onto the new binary, so this must not be
`on-failure`. Instance template essentials: `User=valheim`,
`WorkingDirectory=/var/lib/valheim/instances/%i/server`,
`ExecStart=/usr/local/bin/valheim-ui launch --instance %i`,
`StandardOutput=append:/var/lib/valheim/instances/%i/logs/console.log`,
`StandardError=inherit`, `KillSignal=SIGINT`, `TimeoutStopSec=120`,
`Restart=on-failure`, `RestartSec=10`, `LimitNOFILE=100000`. Instance units
carry no `Wants=`/`After=`/`PartOf=` relationship to `valheim-ui.service` in
either direction, and never will: that independence is what lets the manager
restart (on-failure or after a self-upgrade) without touching running game
servers.

Release assets (built by the `release` job in `.github/workflows/ci.yml` on
`v*` tags, version ldflag = the tag): `valheim-ui_linux_amd64.tar.gz` (single
file `valheim-ui`), `deploy.tar.gz` (the `deploy/` directory), `install.sh`
(same file served at the raw URL above, attached directly so
`curl -fsSLO .../releases/latest/download/install.sh` also works), and
`SHA256SUMS` covering all three — this is what `install.sh` downloads and
verifies against.

## 17. Configuration (`/etc/valheim-ui/config.yaml`)

```yaml
listen: "127.0.0.1:8080"        # put a TLS reverse proxy in front for remote access
base_url: "https://valheim.example.com"   # used for OIDC redirect URI and CSRF origin check
data_dir: "/var/lib/valheim"
supervisor: "systemd"            # systemd | direct
unitctl_path: "/usr/local/lib/valheim-ui/unitctl"
steamcmd_path: "/var/lib/valheim/steamcmd/steamcmd.sh"
insecure_cookies: false          # true only for plain-http LAN setups
log_level: "info"
# development only:
# supervisor: direct, fake_server: true, fake_server_path: ./testdata/fake-server.sh,
# dev_no_auth: true (requires listen on 127.0.0.1; injects a synthetic admin)
```

Every key can be overridden with `VALHEIM_UI_<UPPERCASE_KEY>`.

On Windows the defaults are `%ProgramData%\valheim-ui\config.yaml`,
`data_dir: %ProgramData%\valheim-ui`, `supervisor: direct` (`systemd` is
rejected there), `steamcmd_path: <data_dir>\steamcmd\steamcmd.exe`
(`internal/config/defaults_windows.go`). `serve` exports the resolved config
path as `VALHEIM_UI_CONFIG` so the `launch` children it spawns read the same
file.

## 18. Testing strategy

- Unit tests per package; no network in unit tests (Thunderstore and SteamCMD are
  behind interfaces with fakes; fixtures under `testdata/`). The launcher and
  supervisor tests drive `tools/fake-server` (a Go twin of
  `testdata/fake-server.sh`, so they run on Windows too); CI vets the Windows
  build on Linux (`GOOS=windows go vet`) and runs the platform packages on a
  Windows runner.
- `internal/launcher` tests use a fake `valheim_server.x86_64` shell script in a
  temp dir that echoes its args/env.
- E2E (`make e2e`): start the manager with `supervisor: direct` and
  `VALHEIM_UI_FAKE_SERVER=1`, which makes the launcher exec `testdata/fake-server.sh`
  (prints realistic log lines, answers nothing on UDP). Playwright (`web/e2e/`) drives setup →
  create instance → start → see logs → backup → stop.
- CI (GitHub Actions): `go vet`, `golangci-lint`, `go test -race`, `npm run typecheck`,
  `npm run lint`, `npm run build`, e2e on push/PR; release workflow on `v*` tags builds
  `valheim-ui_linux_amd64.tar.gz` and attaches it.

## 19. Non-goals for v1

Docker runtime, arm64, Valheim Plus, in-game chat/RCON, multi-host, metrics
exporter, HTTPS termination (use a reverse proxy), API tokens for automation.

## Resource metrics

`internal/metrics` samples `/proc` (no cgo, no dependencies): `/proc/stat`, `/proc/meminfo`
and `/proc/loadavg` for the host, `/proc/<pid>/stat` and `statm` for each running game
process. The sampler keeps the previous reading per subject so cumulative CPU time becomes
a percentage (host: all cores, 0-100; process: percent of one core, like `top`), never
computes over a window shorter than one second, and forgets processes not asked about for
five minutes. It is registered as a `StatusEnricher`, so `InstanceStatus` carries
`cpu_percent` and `memory_bytes` while running, and `GET /system` returns `host` metrics for
the dashboard tiles.

## 20. Valheim UI Agent (server plugin)

The agent is the manager's own BepInEx plugin (`plugin/`, C#, net472, BepInEx
5). It runs inside `valheim_server` and gives the manager what the log and the
query port cannot: live players with positions, day and weather, global keys,
and a command channel. Players install nothing; it is server-only and works
with crossplay. It is the foundation for the live map.

**Protocol.** The plugin serves HTTP on `127.0.0.1:<game port>` (TCP, so it
never collides with the game's UDP ports; `Port` in its config overrides).
Every request but `/v1/health` carries `Authorization: Bearer <token>`.

- `GET /v1/status`: `{agent_version, game_version, ready, world{name, seed,
  day, day_fraction, is_night, weather, time_seconds}, global_keys[],
  players[{uid, name, host, character_id, visible, position?}]}`, captured on
  the Unity main thread every 500 ms and served as an immutable snapshot.
- `GET /v1/events?since=N`: a 500-event ring for `player.join`,
  `player.leave`, and `command`, plus durable `player.death` events. Deaths
  are journaled as JSONL under `BepInEx/config/valheimui-agent/` before
  delivery. Responses page at about 1 MiB; `next` is the last returned
  sequence. The manager polls every two seconds, inserts deaths into SQLite
  with `(instance_id, run_id, source_seq)` deduplication, and only then
  advances `since`. The agent compacts acknowledged death records from the
  journal on the next poll, so retained history tracks undelivered events.
  Previously stored deaths remain in the manager database across restarts.
- `POST /v1/commands/{save|kick|ban|unban|broadcast|time|say|setkey|removekey|event|eventstop}`
  with query parameters or a text body: queued to the main thread, answered
  within 5 s as `{"ok","message"}` plus an optional `data` object. Broadcast
  uses the game's own `ShowMessage` routed RPC (how raids are announced),
  which is stable across chat protocol changes; `say` uses the players'
  `ChatMessage` RPC so the line lands in the chat window.
- `GET /v1/chat?since=N&limit=M`: recent shouts and normal chat (never
  whispers) with `next` to poll from; `GET /v1/catalog`: known global keys,
  the world's random events and the configured server chat name.

**Control contract (agent 1.11).** What the manager and UI build against:

| Verb | Parameters | `data` |
|---|---|---|
| `time` | one of `fraction=<0..1>` (time of day, forward only, next day if behind), `skip=morning` (the game's own skip, what sleeping does), `seconds=<1..86400>` | `{"day","day_fraction","time_seconds","settling"}`: the time the world settles at; `settling` is true for the morning skip, which glides the clock there over a few seconds |
| `say` | body = text (≤ 200); `?name=` (default: the game's server name, or `[Chat] ServerName` when set) | none; an in-game shout from that name |
| `setkey` / `removekey` | `key=<[A-Za-z0-9_]{1,64}>`; a world modifier name is refused | `{"global_keys":[…],"modifiers":{…}}` |
| `event` | `name=<catalog event>`, optional `x=&z=` (else a connected player's position; with nobody online and no `x`/`z` the command is refused, since events only spawn around players) | `{"event":{"name","remaining_seconds","position":{x,y,z}}}` |
| `eventstop` | none | `{"event":null}` |

`GET /v1/status` → `world.event` is the same object or `null`; `global_keys`
carries only plain progression keys and the new `modifiers` object carries
the world modifiers the game stores in the same list as `"name value"`
strings (`{"preset":"hard","playerdamage":"85",…}`), so a UI never offers
`playerdamage 85` as a removable key. `GET
/v1/chat` → `{"messages":[{"seq","at","type":"shout"|"normal","sender","text","position"}],"next"}`
(ring buffer of 500, memory only; the observer is the same routed-RPC prefix
that records pings, reading the sender name first and the text last so both
the plain-name and the `UserInfo` wire forms parse). `GET /v1/catalog` →
`{"global_keys":[…],"events":[{"name","duration_seconds"}],"server_name"}`,
keys from the game's `GlobalKeys` enum (by reflection) merged with a known
list and minus modifier names, events from `RandEventSystem.m_events`,
`server_name` the game's own server name (`-name`) unless `[Chat] ServerName`
overrides it, built on the main thread and refreshed every 30 s. Time and events are server-authoritative (`ZNet.
SetNetTime`, `RandEventSystem`), so every client follows; weather is not
(clients derive it from world time), which is why there is no weather verb.
`GET /v1/map/objects` `locations[]` carry `boss`, a display `label`
(`Eikthyrnir` → Eikthyr, `GDKing` → The Elder, `Dragonqueen` → Moder,
`GoblinKing` → Yagluth, `Mistlands_DvergrBossEntrance1` → The Queen,
`FaderLocation` → Fader, `StartTemple` → Sacrificial Stones, traders by
name) and include every boss altar the world generated (from
`ZoneSystem.GetLocationList`, which the icon list never included). A world
has several altars per boss and all of them work, so they are not
deduplicated: the UI draws each record that passes the explored/discovered
filter (the manager already strips the rest for viewers), keyed by position.
The Eikthyr altar nearest the start temple counts as `discovered` once
spawn is explored, matching the runestone there.

**Manager side** (`internal/agent`).

- `EnsureConfig` writes `BepInEx/config/se.jonasthim.valheimui.agent.cfg`
  (port, bind, a 32-byte random token) through the instance service's
  pre-start hook, so every start has a valid credential and the token never
  leaves the host.
- The poller asks each running instance with the plugin installed and BepInEx
  enabled for `/v1/status` every 2 s, publishes `agent.status` on the bus
  when something changed (players, positions, day, weather; at least every
  10 s while connected) and sets `agent_connected` on `InstanceStatus`.
  Positions of players who hide on the map are stripped from the bus and from
  viewer responses; operators get them from `GET /instances/{id}/agent`.
- Commands are forwarded by `POST /instances/{id}/agent/commands` (operator,
  audited as `agent.command` with the target, message, key or event). The
  manager validates each verb's arguments before the call, so a bad request is
  a `422` rather than an `OK=false` round-trip. `GET /instances/{id}/agent/catalog`
  (viewer) proxies the plugin's key and event pickers, and
  `GET /instances/{id}/agent/chat?since=&limit=` (viewer) proxies recent chat.
  All three require the agent installed and the instance running (`409`).

**Distribution.** CI builds the plugin against the real game assemblies
(anonymous SteamCMD download of the dedicated server, cached weekly) and
publishes `valheim-ui-agent.zip` (Thunderstore layout: `manifest.json`,
`plugins/ValheimUI.Agent.dll`) with every release; the release job also embeds
it into the manager binary (`internal/agent/assets`). The mods service installs
it as the managed mod `jonasthim-valheimui_agent` (source `bundled`) as part of
every BepInEx install, and offers `POST /instances/{id}/agent/install` for
instances that had BepInEx before, or after a manager upgrade shipped a newer
plugin (`AgentInfo.update_available`). Resolution order for the package:
`VALHEIM_UI_AGENT_ZIP` (development), the embedded copy, the matching GitHub
release asset verified against `SHA256SUMS`.

**Compatibility.** The plugin uses public game APIs (`ZNet` peers, `EnvMan`,
`ZoneSystem` global keys, `WorldGenerator`, `MessageHud` RPC) and binds the
optional ones (`GetBiomeHeight`, `GetForestFactor`, the ZDO table) by
reflection with fallbacks, so game patches rarely break it; when they do, the
fix ships with the next manager release and the UI offers the update. The
agent has read-only routed-RPC prefixes for Vegvisir discoveries and map
pings/chat. For deaths, it observes the player's replicated ZDO `dead` flag
on the dedicated server. A `Player.RPC_OnDeath` postfix can capture a death
when a Player component exists; the ZDO path covers dedicated servers that
do not instantiate one. Both paths deduplicate by character ZDO ID. The agent
derives the biome from the death position with `WorldGenerator.GetBiome`.
Neither server death signal carries the client's last hit details. The optional
`ValheimUI.SurvivalClient` plugin writes the fatal attacker's display name,
level, and `HitData.HitType` to the dying player's owned ZDO before Valheim
sets its `dead` flag. The server reads those values only when it observes the
confirmed death. Clients without the plugin leave killer and cause unknown;
environmental deaths can have a cause without a killer. The manager also
records changes to boss keys and world
modifiers as world milestones. Survival history is scoped to
an instance and world, and deleting an instance cascades to its history.

### 20.1 Live map

The map is drawn the way the game draws its own: from raw layers, styled by
a renderer, at any zoom.

**Layers (plugin).** `MapRenderer` samples the whole ±10 500 m world square
on a `Resolution`² grid (default 2048, the game's own map texture size;
256–4096; config section `[Map]`) into an RGBA PNG,
`BepInEx/cache/valheimui-agent/layers-<seed>-<size>.png`: `R` = terrain
mask nibble (high) and biome code (low: 1 Meadows, 2 Black Forest, 3 Swamp,
4 Mountain, 5 Plains, 6 Mistlands, 7 Ashlands, 8 Deep North, 9 Ocean, 15
off-world), `G:B` = height as `(h + 200) × 32` big endian, `A` = forest
factor × 100. Height and mask come from `GetBiomeHeight` (lava and mist
live in the mask), the forest from the static `GetForestFactor` (low values
are forest, as `InForest` defines it); both are bound by reflection into
delegates once per generator and degrade to `GetHeight` and "no forest" with
a logged warning. Sampling runs on the Unity main thread in slices bounded
by `RenderBudgetMs` (default 4 ms per frame); the PNG is streamed row by
row into the deflater on a worker thread. `AutoRender` starts it 15 s after
the world is ready.

- `GET /v1/map/layers` returns the layers PNG, or `202` with `{state,
  progress, seed, size, world_radius, playable_radius, sea_level, layers,
  layers_version}` while sampling. `GET /v1/map` answers `410` (agents before
  1.10 served a flat styled image there).
- `GET /v1/map/info` returns that state; `POST /v1/map/render?size=&force=`
  starts a sampling run.
- `GET /v1/map/objects` returns `{objects[{type, label, x, y, z, text,
  explored}], pins[{name, x, y, z, type, type_id, checked, author, source}],
  locations[{name, x, y, z, explored, discovered}], updated_at}` from one
  pass over the ZDO table every 15 s (accessor resolved by reflection; capped
  at 5 000 objects) plus the game's own location icons.

**Style (manager, `internal/agent/mapstyle`).** Everything visual is
procedural in world metres, so the same layers render sharp at every scale:
per-biome textures (meadows, black forest, swamp, mountain rock and snow,
plains, mistlands with mist, ashlands with lava, deep north), tree crowns
where the forest factor is low (a closed canopy at deep zoom, a mottled
darkening at overview scale, cross-faded between 1.5 and 3 m per pixel),
hill shading lit from the north-west with central differences on a bicubic
height field, depth-shaded water with a coastline stroke, shallows and a
beach line, snow above the tree line, and the darkened ring beyond the
playable radius. Height is sampled bicubically and forest, mask and biome
weights bilinearly, so coastlines and biome edges are smooth curves rather
than the layer grid's steps. `RenderRegion` draws any world rectangle at any
pixel size; `Render` is the full square. `mapstyle.Version` is part of every
cache name, so a restyle invalidates old images without a plugin update.
`MAPSTYLE_PREVIEW=<png> go test ./internal/agent/mapstyle -run
TestStylePreview` renders synthetic terrain (or a real `MAPSTYLE_LAYERS`
file) for a look check.

**Texture packs.** PNGs in `instances/<id>/map-textures/` named per role
(`parchment meadows blackforest forest_tree swamp mountain snow plains
mistlands mist ashlands lava deepnorth ocean shallows`, optional `pack.json`
with `metres_per_tile`) replace the builtin textures role by role; the
folder is fingerprinted on every poll and its fingerprint is part of the
cache names and of `image_version`, so a dropped file re-renders within a
poll. Problems are logged once per fingerprint.

**Whole map (manager, `internal/agent/mapcache.go`).** The manager fetches
the layers into `instances/<id>/cache/map/layers-<seed>-<size>.png`, styles
them into `styled-<seed>-<size>-v<style>-<pack>.png` (serialised per
instance; other styles or packs of the same world removed) and composites
the fog into `fogstyled-…` (§20.2). `GET /instances/{id}/map.png` serves the
fogged image (`?fog=0`, operators, the bare one); `GET /instances/{id}/map`
bundles render state, `layers_supported`, `style_version`, `image_version`,
`tiles`, objects, pins, locations (stripped of what lies under the fog for
viewers) and players. Agents before 1.10 still serve their flat
`map-<seed>-<size>.png`, which the manager fogs as before and flags with
`layers_supported: false`; the Map tab tells operators to update the agent.
Offline, cached layers are restyled when the style or pack changed. Image
pixel mapping: `u = (x + R) / 2R`, `v = (R - z) / 2R` with `R =
world_radius`, north up.

**Tiles (`internal/agent/maptiles.go`).** For deep zoom the manager serves a
pyramid: `GET /instances/{id}/map/tiles/{z}/{x}/{y}.png`, 256 px tiles, `2^z`
per side, `z = 0` the whole world and `z = 7` (0.64 m per pixel, about the
in-game map's deepest zoom) the limit. Tiles are rendered on demand with
`RenderRegion`, cached bare under `cache/map/tiles/<seed>-<size>-v<style>-
<pack>/z/x/y.png` (1 GB cap, oldest pruned), and fogged per request in
memory from the decoded mask, so fog progress never invalidates the cache.
Levels 0–4 are pre-rendered when a world's layers arrive. Each tile carries
an `ETag` and answers `304`; `InstanceMap.tiles` advertises tile size,
deepest zoom and a version (style, pack, mask version) to key URLs on. The
Map tab (`web/src/features/map/MapView.tsx`) picks the level whose tile
pixels match screen pixels, mounts only the tiles in view, keeps the previous
level underneath until the new one has loaded, and caps the zoom at the
pyramid's deepest level; markers sit in world fractions, counter-scaled.

**Icons and animation.** Markers are hand-drawn SVG glyphs in the game's
style (`MapIcons.tsx`): player portrait, portal, ship, cart, tombstone, bed,
sacrificial stones, boss skull, trader and the pin kinds, checked pins
crossed out; boss and place icons carry the game's uppercase caption, players
their name. Movement is layered on the client so nothing hidden shows: a
seamless cloud texture (`GET map/clouds.png`) drifts over the parchment,
masked by the fog mask; a faint shimmer scrolls over explored water, masked
by `GET map/water.png` (a 1024² mask that is zero under the fog); player
markers glide between status updates; map pings (the plugin records
`ChatMessage` RPCs of type Ping into `AgentStatus.pings`) appear as
expanding rings with the sender's name. An *Animate* chip switches it off,
and `prefers-reduced-motion` does so by default.

### 20.2 Fog of war

Exploration is client state in Valheim; the server never holds it. The agent
therefore reconstructs it (`plugin/ValheimUI.Agent/Exploration.cs`):

- every player position the server sees (peer reference positions, sampled
  with the status snapshot) reveals a disc of the game's own explore radius
  (100 m) on a 1024² grid over the same ±10 500 m square as the map image;
- the shared map of every cartography table in the world is imported: the
  table's `data` ZDO field is a gzip'd `ZPackage` (version, length-prefixed
  explored-map byte array, then pins from version 2). The square array's length
  determines the texture size (2048² by default, with 12 m pixels). This brings in what
  players explored before the agent existed, as long as someone wrote their
  map to a table. A table is re-read when its data changes; failed imports are
  logged and retried without changing the existing exploration or pins;
- the same table data carries, from format version 2, the pins the writers
  shared: owner id, name, position, `PinType`, checked flag and (version 3)
  author. `Exploration` keeps the pin list per table (a rewrite replaces
  it, so deleted pins go away) and `MapObjects` emits the distinct union as
  `pins` with a stable type name (`fire`, `house`, `mine`, `cave`, `death`,
  `bed`, `portal`, `boss`, `hildir`, `other`) and the author resolved to a
  connected player's name where the game stored a network user id;
- Vegvisir discoveries are caught as they happen
  (`plugin/ValheimUI.Agent/Discoveries.cs`): reading a runestone makes the
  client ask the server for the closest location of that kind, and the
  server answers with the routed RPC `DiscoverLocationResponse` (pin name,
  `PinType`, position). A Harmony prefix on
  `ZRoutedRpc.InvokeRoutedRPC(long, string, object[])` records that answer,
  read-only and by argument position so the game's parameter names do not
  matter, and the list is persisted per world as `discovered-<seed>.tsv`.
  Discoveries join `pins` with `source: vegvisir` (table pins carry
  `source: table`), and a boss pin from either source within 80 m of a
  location icon marks that location `discovered`, so it shows through the
  fog;
- the union is persisted per world at
  `BepInEx/cache/valheimui-agent/explored-<seed>-1024.bin` (once a minute
  when changed, and on shutdown).

`GET /v1/map/explored` serves the fog as a grey+alpha PNG (255 = unexplored,
both channels, so browsers masking by alpha or by luminance agree),
re-encoded on a worker thread when the exploration version changes, at most
every 3 s, kicked from the main-thread tick and the info endpoint rather
than only from mask requests (otherwise the mask version would stall until
someone fetched the mask, and with it the fogged image and the explored
percent); `/v1/map/explored/info` reports version, mask version and the
explored share. Objects and locations carry `explored` and are rescanned
every 15 s.

The manager caches the mask per instance (`cache/map/explored-<seed>.png`),
refetching when the agent's mask version moves
(`GET /instances/{id}/map/explored.png`, `InstanceMap.explored`,
`fog_supported`). The poller reads `explored/info` every 2 s alongside the
status and publishes it in `AgentInfo.explored` on the `agent.status` event,
so the Map tab swaps the mask as soon as the version changes without
waiting for its own poll.

The fog is applied on the server, not in the browser
(`internal/agent/fog.go`): `GET /instances/{id}/map.png` serves a composite
of the cached map and the cached mask, with unexplored pixels painted as
parchment (`mapstyle.Parchment`, the game's beige paper with soft blotches),
the mask sampled bilinearly and its threshold perturbed by slow noise for a
cloudy edge that can never expose an unexplored cell, and a faint shadow on
the explored side of the edge. Tiles get the same composite per request
(`compositeFogRect`). The bare
render is only served with `?fog=0`, which the handler restricts to
operators, so a viewer cannot obtain unexplored terrain by any request. The
composite is cached as `cache/map/fogmap-<seed>-<size>.png`, keyed on the
map's and mask's identity, and rebuilt in the background at most every
10 s while the mask keeps changing; the poll of `GET /instances/{id}/map`
schedules the rebuild and reports `image_version`, which the browser keys
the image URL on. The first request after a world load waits for the first
mask rather than serving the bare map. The same principle covers the JSON:
for viewers the handler strips objects and locations that lie under the
fog, so the Map tab hides nothing itself; boss altars appear only once
explored or discovered by a shared boss pin. Shared pins are drawn
regardless of the fog on their own layer; a boss pin that sits on a
location is merged into that location's marker. Players are
always drawn. Agents before 1.7.0 report no fog; the toggle explains why.

## 21. Valheim UI Gameplay (server plugin)

`ValheimUI.Gameplay` (`plugin/ValheimUI.Gameplay/`, C#, net472, BepInEx 5) is a
second, opt-in server plugin: small gameplay tweaks (autofeed, a raid filter)
that have nothing to do with the manager's own telemetry and control channel.
It ships separately from the agent (ADR-025) so a server owner can disable or
uninstall it without touching the live map, players panel or admin commands —
and so it can later stand on its own on Thunderstore. GUID
`se.jonasthim.valheimui.gameplay`, package `jonasthim-ValheimUI_Gameplay`
(manifest `name` `ValheimUI_Gameplay`), DLL `ValheimUI.Gameplay.dll`, config
`BepInEx/config/se.jonasthim.valheimui.gameplay.cfg`. Like the agent, it does
nothing on a game client (`SystemInfo.graphicsDeviceType !=
GraphicsDeviceType.Null` guard in `Awake()`) and never lets an exception
escape `Update()` or a Harmony patch.

**Config reference** (`Plugin.cs`'s `Config.Bind` calls; the manager's default
copy is `gameplayConfigBody` in `internal/agent/config.go`):

| Section | Key | Default | Range | Meaning |
|---|---|---|---|---|
| `Autofeed` | `Enabled` | `false` | — | Master switch for autofeed. |
| `Autofeed` | `SignPrefix` | `feed` | — | Case-insensitive prefix of a sign's text that marks a chest as a feed chest. Empty marks every chest in range. |
| `Autofeed` | `SignRadius` | `2.0` | 0.5–6 | Metres between the sign and the chest it marks. |
| `Autofeed` | `Range` | `20` | 1–100 | Metres between a feed chest and the animal it can feed. |
| `Autofeed` | `IntervalSeconds` | `30` | 5–600 | Seconds between scans for hungry animals. |
| `Autofeed` | `Debug` | `false` | — | Logs each individual feed (animal prefab, chest prefab, distance). Added automatically if missing, so a hand-written cfg still loads. |
| `Raids` | `Enabled` | `true` | — | Master switch for the raid filter. |
| `Raids` | `Disabled` | (empty) | — | Comma-separated random event names that never start by themselves, e.g. `army_eikthyr,wolves`. The event command still starts them. |

**Live reload.** A `FileSystemWatcher` on the cfg's directory (`ConfigReload.cs`)
watches Created/Changed/Renamed — the manager writes the file atomically
(tmp + rename), which surfaces as Renamed, not Changed — and marks the file
dirty; `GameplayPlugin.Update()` calls `ConfigReload.Poll()`, which calls
`Config.Reload()` on the main thread once the file has been quiet for 500 ms,
guarded against reload storms by ignoring events for one second after a
reload (BepInEx can touch the file itself). Because `FileSystemWatcher` is
not reliable under the dedicated server's Mono runtime, `Poll()` also stats
the file every 2 s (mtime and size) and marks it dirty on any change; the log
line says which path fired (`config reloaded (watcher|polled)`).
`Config.SettingChanged` then
re-applies both features' values; the handler does not try to tell which
entry moved and just re-applies everything, which is cheap.

**Raid filter.** `RandEventSystem` (server-only) picks random events two
ways, so the filter needs two Harmony patches (`RaidFilter.cs`):

1. The normal path calls the private `GetPossibleRandomEvents()` to build the
   candidate list, then picks one at random. A **postfix** on
   `GetPossibleRandomEvents()` removes entries whose `RandomEvent.m_name` is
   in `[Raids] Disabled` (case-insensitive) before anything is picked.
2. "Standalone" events (`RandomEvent.m_standaloneInterval > 0`) are started
   directly through the private `SetRandomEvent`, bypassing (1). A **prefix**
   on `SetRandomEvent` returns `false` (skips the call) for a disabled name —
   unless the call was forced by the public `SetRandomEventByName` (the
   manager's `event` command and the game's own console command), which a
   bypass flag (`_forced`, set by a prefix and always cleared by a
   `HarmonyFinalizer` on `SetRandomEventByName`, so it never gets stuck true)
   lets through regardless. Nothing is written to the world; a disabled raid
   can always still be started deliberately.

**Autofeed.** Tamed animals near players are simulated on the players'
clients, so the server cannot call `MonsterAI`/`Tameable` methods on them
directly. `Autofeed.cs` instead works on the ZDOs, the data the server owns
the authoritative copy of and syncs to every peer, as a small state machine
driven from `Update()`:

- **Idle** until `Enabled` and `IntervalSeconds` have elapsed since the last
  scan started.
- **Scanning**: walks a one-time snapshot of every ZDO (a live
  `Dictionary<ZDOID,ZDO>` is not safe to enumerate across frames) in slices
  bounded by a 2 ms per-`Update()` budget — the same convention as the
  agent's `MapRenderer.Step(budgetMs)` — bucketing each ZDO by its prefab's
  components into signs with non-empty text, chests (`Container`) not
  currently `InUse`, and tamed (`ZDOVars.s_tamed`) animals whose prefab has
  both `Tameable` and a `MonsterAI` with at least one consumable item.
- Once the snapshot is exhausted, **Match** and **Feed** run synchronously in
  that `Update()` call: feed chests are chests within `SignRadius` of a sign
  whose trimmed text starts with `SignPrefix` (every chest when `SignPrefix`
  is empty); hungry tames are the game's own rule, `Tameable.IsHungry()`,
  computed from the ZDO rather than the live component (most tamed animals in
  the world are not loaded as game objects on the server): the time since
  `ZDOVars.s_tameLastFeeding` exceeds `Tameable.m_fedDuration`. For each
  hungry tame, the *nearest* feed chest within `Range` that still holds a
  matching item (`Inventory` loaded once from `ZDOVars.s_items` via
  `new ZPackage(bytes)`, `Load`) loses one unit (`RemoveOneItem`); the tame's
  feeding timer is reset (`Set(ZDOVars.s_tameLastFeeding, …Ticks)`) and both
  ZDOs are force-sent (`ZDOMan.ForceSendZDO`) so every peer picks the change
  up at once. A chest's inventory is loaded once and saved once per scan even
  if several animals eat from it; at most 200 feeds happen per scan.
- Before matching, every candidate ZDO is re-validated against
  `ZDOMan.instance.GetZDO(id)` by reference equality (`IsLive`): the scan
  spans several frames, so an object destroyed meanwhile may have been
  released to the ZDO pool and recycled, and only objects the world table
  still maps to the same instance are used.
- **Revision lead (1.18.1).** The plugin never takes ownership of a ZDO. A
  peer applies an incoming ZDO update only when the packet's `DataRevision`
  is strictly greater than its own copy (`ZDOMan.RPC_ZDOData`:
  `if (num4 <= zDO.DataRevision) continue;`), and the owner of a wandering
  animal bumps its local revision on every position change
  (`InternalSetPosition` → `IncreaseDataRevision()` when `IsOwner()`), so the
  server's copy is normally behind. A plain `Set` (+1) from the server was
  therefore discarded by the owning client in 1.18.0: the chest lost the item
  while the animal stayed hungry. Every server-side write now adds
  `RevisionLead = 1000` to the ZDO's `DataRevision` before the force-send; the
  owner accepts it and resumes counting from the applied value, and
  `ZDOPeer.ShouldSend` (`>`) still forwards it to everyone else. The animal is
  written before any chest is saved, so a chest never loses food without the
  animal's write having been issued.

**Manager side** (`internal/agent`, `internal/mods/service.go`).

- **Bundling.** `plugin/build.sh` builds three plugin projects and packages
  `valheim-ui-agent.zip`, `valheim-ui-gameplay.zip`, and the optional
  `valheim-ui-survival-client.zip` (all Thunderstore layout). CI's `plugin`
  job uploads all three in one `agent-plugin` artifact. The release job
  embeds the two server plugins in `internal/agent/assets/`
  (`//go:embed assets/*`) and publishes all three as release assets with
  `SHA256SUMS`. Players install the client zip in their own game.
- `domain.BundledPlugin{Owner, Name, DLL, ConfigFile, Asset, Title,
  EnvOverride}` describes each plugin; `domain.BundledAgent` and
  `domain.BundledGameplay` are the two values. Env override
  `VALHEIM_UI_GAMEPLAY_ZIP` mirrors `VALHEIM_UI_AGENT_ZIP` for local
  development (`plugin/dist/*.zip` from `plugin/build.sh`), skipping the
  embedded copy and the release download.
- **Install.** `Service.installBundled(ctx, log, instanceID, plugin, bundle)`
  is shared by both plugins: fetch the zip, extract it under the instance's
  BepInEx directory, record it as a managed mod (source `bundled`). It runs
  right after BepInEx (`installBepInEx`) and from
  `EnqueueAgentInstall` (job type stays `agent_install`; job title "Install/
  update Valheim UI plugins" — it now covers both). The agent's failure fails
  the job; a missing or failing gameplay bundle is only a logged warning
  ("… was not installed: …(install it later from the Mods tab)"), never a
  failure of the agent install. After a successful gameplay install,
  `agent.EnsureGameplayConfig(paths)` writes the default cfg
  (`gameplayConfigBody`) atomically (tmp + rename) only if the file does not
  exist yet, so the Gameplay card works before the first start; a failure to
  write it is also only a warning.
- **API.** No new endpoints. The card reads and writes the plugin's cfg
  through the existing config-file endpoints (`GET`/`PUT
  /instances/{id}/mods/configs/{fileName}`) and reads install state from the
  mods overview (`mods[]` row `jonasthim-valheimui_gameplay`, `source:
  bundled`, `version`) plus `agent.bundled_version` for "update available",
  the same way the agent card does.

**UI.** `GameplayCard` (`web/src/features/gameplay/`) sits on the Mods tab
under the Mod loader card: header "Gameplay" with a pill (not installed /
installed vX / update available), an Install/Update button for operators
(reuses `useInstallAgent` and `openConfirmInstallAgent`, worded "plugins").
Once installed, `useModConfig`/`useSaveModConfig(..., { notify: false })`
back one form (`StickySaveBar`, `formId="gameplay-form"`,
`useUnsavedChanges`) covering both sections: Autofeed's switch, sign prefix,
sign radius, range and interval, and Raids' master switch plus a `DataTable`
of raid names with a per-row "Allowed" `Switch`. The raid list comes from
`useAgentCatalog` (connected agent, the world's real events) or the built-in
`VANILLA_RAIDS` fallback (`web/src/features/gameplay/raids.ts`) when the agent
is offline; `mergeRaidNames` (`gameplayConfig.ts`) keeps any name already in
`Disabled` as a row even if it is unknown to either list, so nothing already
switched off is lost from view. Saving shows "Gameplay settings saved,
applied live". Viewers get the same controls disabled.

**Testing.** Go: `internal/agent/agent_test.go`
(`TestBundle_GameplayPluginIndependent`,
`TestEnsureGameplayConfig_WritesDefaultOnceAndLeavesExistingFileAlone`) and
`internal/mods/agent_test.go`
(`TestInstallBepInEx_AlsoInstallsTheGameplayPluginAndDefaultCfg`,
`TestInstallBepInEx_FailingGameplayBundleIsOnlyAWarning`, and an update-path
case), all table-driven against a fake bundle, no network. Frontend:
`gameplayConfig.test.ts` covers the pure cfg-entry mapping
(`fromEntries`/`toUpdates`/`mergeRaidNames`) with Node's own test runner
(`node --experimental-strip-types --test
web/src/features/gameplay/gameplayConfig.test.ts`), since the e2e fake agent
only reaches the "not installed" state. In-game: the plugin README's
validation protocol (place a signed feed chest, tame animals nearby, toggle
Autofeed from the manager, confirm the chest empties, the animals stop
showing hungry, and a wrongly-signed or out-of-range chest/animal is left
alone) is the check for the ZDO-ownership caveat above; it has not yet been
run against a live server.
