# Configuration Reference

Capstan is configured entirely through environment variables, read once at
startup by `backend/internal/config/config.go` (`Load()`). 16 of them —
Git and backup/cloud-sync settings — additionally have a database layer
(Settings → Git and Settings → Backup in the UI) that takes precedence over
the environment variable at runtime; the env var there is a fallback for
scripted or headless deployments, not the only way to set them. Every other
variable is env-only: read once at startup, with no UI or database override.

Precedence, for the 16 that have a database layer: **DB setting →
environment variable → hard-coded default**.

> **If a variable you set in `docker-compose.yaml`/`.env` doesn't seem to be
> taking effect:** check whether it's one of the 16 DB-backed variables below
> (marked **DB-overridable** in each affected section) and whether it's also
> been set through the corresponding Settings page. Once saved through the
> UI, the database value wins on every subsequent read, including after a
> container restart — the env var isn't ignored, it's just outranked. There
> is no log line or UI indicator that surfaces this; the only way to tell is
> to check the Settings page itself. Clear/reset the field there to fall
> back to the env var again.

> **Before a production deploy, at minimum change:** `JWT_SECRET` (required,
> generate with `openssl rand -hex 32`) and `STORAGE_KEY` (strongly
> recommended, same generation command). Review `PUID`/`PGID` against the
> host user that owns your stacks directory, and `HOST_STACKS_DIR` if
> `STACKS_DIR` differs inside and outside the container.

> **Secrets — never commit these, never log them:** `JWT_SECRET`,
> `STORAGE_KEY`, `RESTIC_PASSWORD`, `GIT_HTTPS_TOKEN`, and the contents of
> whatever file `GIT_SSH_KEY` points at.

## Server & logging

**Env-only** — read once at startup, no UI or database override.

| Name | Default | Required | What it does |
| --- | --- | --- | --- |
| `PORT` | `5001` | No | TCP port the server listens on. Must parse as a number between 1 and 65535, checked at startup (`config.go`'s `validate`). |
| `LOG_LEVEL` | `info` | No | Log verbosity. Validated against `logging.ParseLevel`; an unrecognised value fails startup rather than silently falling back, so a typo is caught immediately instead of during an incident. |
| `LOG_FORMAT` | `text` | No | `text` or `json`. Validated the same way as `LOG_LEVEL`. |

## Auth & secrets

**Env-only** — read once at startup, no UI or database override.

| Name | Default | Required | What it does |
| --- | --- | --- | --- |
| `JWT_SECRET` | none | **Yes**, unless `AUTH_DISABLED=true` | Signs session JWTs. Must be at least 32 characters and must not be the literal placeholder `change-this-secret-in-production` — both enforced as hard startup failures. Rotating it logs every session out. |
| `STORAGE_KEY` | falls back to `JWT_SECRET` | No | Derives the at-rest encryption key (via HKDF) for stored secrets — git tokens, restic password — independently of `JWT_SECRET`. If set but shorter than 32 characters, the server logs a startup warning and boots anyway (rotating it would make already-encrypted data unreadable, so this is a warning, not a hard failure, unlike `JWT_SECRET`). If unset, it inherits `JWT_SECRET`'s strength. |
| `AUTH_DISABLED` | `false` | No | Set to exactly `true` to skip authentication entirely (e.g. for local development). When `true`, `JWT_SECRET` is not required. |
| `AUTH_DISABLED_ALLOWED_NETWORKS` | loopback only | No | Comma-separated CIDRs, beyond loopback, permitted to use the `AUTH_DISABLED` bypass. Kept deliberately separate from `TRUSTED_NETWORKS`: that value is Gin's trusted-proxy list, and reusing it here would let trusting a reverse proxy for IP attribution silently widen who can skip authentication. |
| `ALLOWED_HOSTS` | `localhost`, `127.0.0.1`, `[::1]` only | No, unless `AUTH_DISABLED=true` and you reach Capstan by another name | Comma-separated hostnames or IPs, beyond the loopback names, that a request's `Host` header may carry while `AUTH_DISABLED=true`. Any other `Host` gets `403` naming this variable, on every route including WebSockets. The port is ignored and matching is case-insensitive. This blocks DNS rebinding, where a web page on an attacker's domain re-points that domain at `127.0.0.1` and so arrives from loopback, which `AUTH_DISABLED_ALLOWED_NETWORKS` always admits. Set it to the name or address in your browser bar, e.g. `ALLOWED_HOSTS=capstan.lan,192.168.1.10`; behind a reverse proxy, to the name the proxy forwards as `Host`. Ignored when authentication is on. |
| `TRUSTED_NETWORKS` | none | No | Comma-separated CIDRs Gin trusts for `X-Forwarded-For` client-IP attribution (affects rate limiting). Unset means loopback only, and the bundled `docker-compose.yaml` leaves it unset. Set it to your reverse proxy's own address (e.g. `172.20.0.5/32`), not a whole private range. |
| `HEALTH_ALLOWED_NETWORKS` | loopback only | No | Comma-separated CIDRs, beyond loopback, permitted to reach `/health` and `/health/ready`. Deliberately separate from `TRUSTED_NETWORKS` so granting an uptime monitor health access doesn't also grant it `X-Forwarded-For` spoofing. |
| `RATE_LIMIT_API_PER_MIN` | `300` | No | Per-caller budget for the authenticated API, in requests per rolling minute. Each caller keys on their user ID when authenticated and on the client IP otherwise, so with `AUTH_DISABLED=true` every request shares one bucket. Raise it only where that aggregation is the point, such as an end-to-end test run driving a whole suite through one address; the CI workflow sets `2000`. A non-numeric or non-positive value is a hard startup failure rather than a silent fallback. Login endpoints have their own fixed budgets and are not affected. |
| `CORS_ORIGINS` | none (no cross-origin access) | No | Comma-separated list of allowed CORS origins. Trimmed and split via `config.NormalizeOrigins`; empty entries are dropped. |

## Paths, volumes & container user

**Env-only** — read once at startup (`PUID`/`PGID` even earlier, by the
entrypoint script before the server process starts); no UI or database
override, with one exception: which configured stacks directory is the
default (see "Default stacks directory" below the table).

| Name | Default | Required | What it does |
| --- | --- | --- | --- |
| `STACKS_DIR` | `/opt/stacks` | No | Where Capstan reads/writes managed stacks. Must be identical inside and outside the container (bind mount) for Docker Compose operations issued from inside Capstan to resolve correctly on the host. Normally the default (primary) stacks directory; a default saved in Settings → Directories takes precedence at startup, see below. |
| `DOCKGE_STACKS_DIR` | — | No | Fallback for `STACKS_DIR` when `STACKS_DIR` is unset, for compatibility with a prior Dockge stacks directory. Ignored if `STACKS_DIR` is set. |
| `HOST_STACKS_DIR` | none (empty) | No | The host-side path matching `STACKS_DIR`, used only to verify volume path identity at startup. Left unset, the server logs a warning on every boot; set but mismatched from `STACKS_DIR`, it also warns. Separately, at startup the server reads its own mounts from `/proc/self/mountinfo`: if the directory mounted at `STACKS_DIR` cannot be the same host path, it logs an `ERROR` naming both paths. Where the mount source is on a separate host filesystem it can only be shown consistent, not proven, and logs that at `INFO`. With no bind mount found it falls back to comparing the two variables and says so. None of these block startup. `docker-compose.prod.yaml` sets both variables from `STACKS_DIR`. |
| `EXTRA_STACKS_DIRS` | none | No | Comma-separated list of additional stack directories beyond `STACKS_DIR`, whitespace-trimmed, empty entries dropped. |
| `DATA_DIR` | `/app/data` | No | Where Capstan stores its SQLite database, keys, and (by default) the restic backup repository. |
| `PUID` | `1000` | No | Host UID the container's `appuser` is remapped to at startup by `docker/entrypoint.sh`. Not read by the Go binary — set as a container environment variable and consumed by the entrypoint script before the server process starts. Match it to the host user that owns your `stacks`/`data` directories. |
| `PGID` | `1000` | No | Host GID counterpart to `PUID`, same remapping mechanism. |
| `TZ` | `UTC` | No | IANA zone name the container's clock runs in. Not read by the Go binary either — the runtime resolves it through `tzdata` into Go's `time.Local`, which is what clock-time schedules are interpreted against. `tzdata` ships in the image (`docker/Dockerfile:171`, installed explicitly on top of `debian:trixie-slim`), so any IANA name resolves as-is and there is no need to bind-mount `/etc/localtime` or `/usr/share/zoneinfo` from the host. This is the one setting that decides *when* scheduled updates and backups actually fire: a schedule saved as `03:00` means 03:00 in this zone, so leaving it at `UTC` gives an operator in `Europe/Amsterdam` a 05:00 local run in summer and 04:00 in winter, with no error anywhere to say so. Both bundled compose files set it as `TZ=${TZ:-UTC}`, so exporting `TZ` or putting it in `.env` is enough. The resolved zone and offset are shown beside the schedule fields in Settings → Backup and Settings → Updates. |

### Default stacks directory

The default stacks directory is where new stacks are created and the root
whose stack IDs carry no fingerprint. Precedence, applied once at startup:

1. The default saved in Settings → Directories (database setting
   `default_stacks_dir`).
2. `STACKS_DIR`.
3. `DOCKGE_STACKS_DIR`, then `/opt/stacks`.

The saved value can only be one of the configured roots (`STACKS_DIR` or an
`EXTRA_STACKS_DIRS` entry, compared after resolving symlinks). It picks which
of them is the default; it never adds or removes a root. At startup the server
moves the saved root to the front and the `STACKS_DIR` root becomes an extra
root, so every root is still scanned, and logs `INFO` naming both. If the saved
value no longer matches any configured root (the environment changed since it
was saved), the server logs a `WARN` and uses `STACKS_DIR`.

Saving a new default does not change the running server: it takes effect after
a restart, and Settings → Directories shows the directory in use now beside the
one the next start will use. The startup volume-path identity check above
always inspects `STACKS_DIR`, not the saved default.

Stack IDs carry the root's directory name as a prefix. Changing which root is
the default changes stack IDs only when two configured roots share a directory
name: the default keeps the bare name, the others get a fingerprint suffix.

## Git integration

**DB-overridable.** Settings → Git (`GetGitSettings`/`UpdateGitSettings` in
`backend/internal/handlers/settings.go`) reads/writes these in the database
ahead of the env var below, same DB → env → default precedence as the
backup settings further down this page. Set the env var for a scripted or
headless deployment; once a value is saved through Settings → Git, that
value wins until cleared there.

| Name | Default | Required | What it does |
| --- | --- | --- | --- |
| `GIT_SSH_KEY` | `$HOME/.ssh/id_rsa` | No | Path to the SSH private key used for git operations over SSH. `$HOME` here is the OS-provided environment variable inside the container, not a Capstan setting in its own right — it only supplies this default. If the path is this built-in default and no file is there, it is treated as not set. |
| `GIT_HTTPS_TOKEN` | none | No | Token used for git operations over HTTPS. |
| `GIT_HTTPS_USER` | `git` | No | Username paired with `GIT_HTTPS_TOKEN` for HTTPS git operations. |

## Backups & restic

**DB-overridable.** These are environment-variable fallbacks, not the last
word: the Settings → Backup UI writes to the database, and
`resolveBackupConfig` (`backend/internal/services/backup_config.go`) always
checks the database first, then the env var, then the hard-coded default —
on every read, not just at startup, so a UI change takes effect without a
restart. Concretely: set `BACKUP_KEEP_DAILY=30` here, save a retention value
in Settings → Backup, restart the container, and you'll still see the
database's value, not 30 — the env var isn't broken, it's just outranked.
Set these if you prefer environment-level configuration to the UI, or for
scripted/headless deployments where nothing has touched Settings → Backup
yet.

| Name | Default | Required | What it does |
| --- | --- | --- | --- |
| `RESTIC_REPOSITORY` | `{DATA_DIR}/restic-repo` | No | Path to the local restic repository. |
| `RESTIC_PASSWORD` | none | No, but backups will fail without one (DB or env) | Restic repository encryption password. Never logged. |
| `BACKUP_KEEP_DAILY` | `7` | No | Daily snapshots to retain (`restic forget --keep-daily`). Retention runs after every backup. `0` leaves that `--keep-*` flag off; with all four `BACKUP_KEEP_*` at `0`, no `forget` runs and nothing is removed. Non-numeric values are ignored and fall back to the default. |
| `BACKUP_KEEP_WEEKLY` | `4` | No | Weekly snapshots to retain. |
| `BACKUP_KEEP_MONTHLY` | `6` | No | Monthly snapshots to retain. |
| `BACKUP_KEEP_YEARLY` | `0` | No | Yearly snapshots to retain. |
| `BACKUP_AUTO_PRUNE` | `true` | No | Whether `--prune` is appended to the retention `forget` command. Without it, snapshots still leave the list after every backup, but their disk space is only freed by a manual prune. Only the literal string `true` (case-sensitive) is treated as true. |
| `BACKUP_SCHEDULE_ENABLED` | `false` | No | Whether scheduled backups run, at `BACKUP_SCHEDULE_TIME` on `BACKUP_SCHEDULE_DAYS`. `true` (any case) turns them on. The switch saved in Settings → Backup wins over it. |
| `BACKUP_SCHEDULE_TIME` | `02:00` | No | Time of day scheduled backups run, as 24-hour zero-padded `HH:MM`, read against [`TZ`](#paths-volumes--container-user), which defaults to `UTC`. An unparseable value runs them at `02:00` every day instead, with a logged error, so backups keep running. |
| `BACKUP_SCHEDULE_DAYS` | `0,1,2,3,4,5,6` | No | Weekdays scheduled backups run on, comma-separated, `0` is Sunday through `6` is Saturday. An empty or invalid list runs them at `02:00` every day instead, with a logged error. |
| `BACKUP_SCHEDULE_INTERVAL` | (none) | No | Retired: backups no longer run every N minutes. Read only when neither the saved switch nor `BACKUP_SCHEDULE_ENABLED` is set: a value above `0` turns scheduled backups on. Logs a warning at startup. |
| `BACKUP_SCHEDULE_MODE` | (none) | No | Retired, like `BACKUP_SCHEDULE_INTERVAL`: `scheduled` turns scheduled backups on when nothing else says. Logs a warning at startup. |
| `BACKUP_SYNC_AFTER` | `false` | No | Whether an rclone sync runs automatically after each local backup. Only the literal string `true` is treated as true. |
| `BACKUP_HOSTNAME` | `capstan` | No | Host name passed as `--host` to restic `backup`. Keep it fixed: restic picks a backup's parent snapshot per host. Retention does not filter by host; it groups each stack's snapshots by path. |

## Cloud sync & rclone

**DB-overridable**, same DB → env → default precedence as Backups & restic
above; used for Stage 2 / disaster-recovery sync of the restic repository to
a remote.

| Name | Default | Required | What it does |
| --- | --- | --- | --- |
| `RCLONE_REMOTE` | none | No | Name of the configured rclone remote to sync the restic repository to. Sync is skipped if unset. |
| `RCLONE_PATH` | none | No | Destination path within the rclone remote. |
| `RCLONE_TRANSFERS` | `4` | No | Number of parallel file transfers rclone uses during sync. |

## Child-process timeouts

**Env-only** — read once at startup, no UI or database override.

Each value is a Go duration: a number with a unit, such as `90s`, `10m` or `1h30m`. A value without a unit, or one that is zero or negative, fails startup rather than falling back to the default. Each timeout bounds one child process. When it passes, the process is killed and the operation reports a failure naming the timeout, for example `docker compose up timed out after 10m0s`. Lifecycle operations hold the stack's operation lock while their command runs, so before these bounds existed a single hung command blocked every later operation on that stack until the server restarted. The interactive terminal (`docker exec -it`) and the followed log stream have no timeout: the browser session sets their lifetime.

| Name | Default | Required | What it does |
| --- | --- | --- | --- |
| `CAPSTAN_COMPOSE_TIMEOUT` | `10m` | No | Limit for one `docker compose` command run by Capstan: start (`up -d`), stop (`down`), pull, delete (`down -v`), the status read (`ps`) and the one-shot log read (`logs --tail`). Restart is a stop followed by a start, so each half gets its own limit. A streamed operation started from the stack page keeps running if the browser tab closes and is still bound by this limit. Raise it if image pulls on a slow registry are being cut off. |
| `CAPSTAN_GIT_TIMEOUT` | `2m` | No | Limit for one `git` command: status, log, diff, fetch, pull and the probes a failed pull runs afterwards to explain the failure. It applies to each command separately, so a failed pull followed by its diagnostic probes can take several multiples of it in total. |
| `CAPSTAN_UPDATE_TIMEOUT` | `15m` | No | Limit for one manual container or compose-service update job, image pull included, counted from when the job starts running rather than from when it was queued. Jobs run one at a time, so this also bounds how long one stuck job can hold up the jobs queued behind it. Scheduled automatic updates have their own fixed 10-minute limit and do not read this value. |

## Database & migrations

**Env-only** — read once at startup, no UI or database override.

| Name | Default | Required | What it does |
| --- | --- | --- | --- |
| `CAPSTAN_ALLOW_SCHEMA_DOWNGRADE` | unset (refuse) | No | Escape hatch for the forward-version guard in `RunMigrations` (`backend/internal/database/migrations.go`): if the database schema version is newer than the running binary understands, startup fails fatally unless this is set to exactly `1`, which downgrades the refusal to a warning and continues. This only affects the forward-version check — it runs no down-migration and does not by itself make a rollback safe. Set it only after confirming the specific rollback is safe; see [Rolling back](../how-to/upgrade-and-roll-back.md#rolling-back) for the full procedure this supports. |

## Not covered here

`HOME` is read (via `os.Getenv("HOME")`) only to build `GIT_SSH_KEY`'s default
path; it is OS/container-provided, not a Capstan setting, and isn't listed as
one above.

---

[← Documentation index](../../README.md#documentation)
