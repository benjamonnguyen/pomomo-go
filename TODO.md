# TODO

Remaining work as of 2026-12-01. Everything below is implemented on top of `main` (jj changes `xwsssnky`..`wrwysyuz`) and deployed to prod on 2026-12-01 at 17:16 UTC (see `milestones/STATE.md`).

## 2. Bugs and robustness

- [x] **No SQLite `busy_timeout`.** `busy_timeout = 5000` is set on every connection through a modernc connection hook (`cmd/bot/main.go` `init`), since deadsimple's `Open` uses the URL as a file path.
- [x] **End-of-session cleanup deletes the row even when unmuting fails.** It now detaches the row instead. Detached rows are matched by guild too, since every guild's detached rows share the `""` channel.
- [x] **Defensive: detach orphans in `RestoreCache`.** Rows still attached to a voice channel whose session isn't running or paused are detached on startup (logged at WARN).
- [x] **Lock-ordering audit.** The order is documented on `sessionManager`. The one inversion was StartSession's failure path, which called `Remove` (session lock) under the voice-channel lock; it's fixed. Also fixed a data race in the update loop (`*s` read after unlock).
- [x] **Startup races.** Startup waits up to 30s for guilds to load before restoring. Voice-state and guild-leave events wait for the restore; interactions get "Pomomo is starting up" until then (`/stats` isn't held back). `guild not loaded` in autoshush is now WARN.

## 3. Ops

- [x] **Detached participants never expire.** They're pruned after 30 days, at startup and then daily.
- [x] **Shard headroom.** Moving to 6 shards (bot0 `0,2,4`, bot1 `1,3,5`); any even count keeps the DB mapping.
- [x] **Image and build.** ffmpeg is gone from the runtime image (33.1MB). `cmd/bot/Dockerfile.dockerignore` limits the parent build context to `deadsimple/` and `pomomo-go/`.

## 4. Product gaps (lower priority)

- [x] Restored sessions' duration excludes downtime: a per-tick heartbeat on `sessions.updated_at` plus a new `downtime` column (migration 000006).
- [x] `pomodoro:0`: `MinValue` is now 1 and the handler rejects 0. Needs a `cmd/register` run.
