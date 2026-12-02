# State

**Current milestone:** none. M01–M03 and all of their follow-ups are treated as verified, as of 2026-12-01.
**Position:** the 2026-12-02 stack (`snysrxqu` skip shush without permission, `qsomwysq` golibdave/libdave v1.1.0, `oxktlttl` 1s lead-in silence on a fresh voice conn) was deployed on 2026-12-02 at 17:29 UTC, on top of the 2026-12-01 TODO stack, still on 6 shards. bot0 loaded 2,506 guilds (3.3s) and restored 0 sessions; bot1 loaded 2,484 (2.6s) and restored 1. There were no startup errors. Everything through `oxktlttl` is pushed to `main`. The image was shipped with `docker save | ssh docker load` and not pushed to ghcr, whose `:latest` is still `:restore-timeout-2026-12-01`.

## TODO stack (deployed 2026-12-01 17:16 UTC)

- `xwsssnky` busy_timeout (5s, through a modernc connection hook) · `smrlqylv` detach instead of delete when session-end unmute fails, and detached rows matched per guild (`Get`, `DetachFromChannel` and `UpdateVoiceState` now take `gid`) · `xrxpmlvm` `RestoreCache` detaches orphans · `wpuxwumu` prune detached participants after 30 days (startup, then daily) · `uosummuz` lock order documented, StartSession failure-path inversion and update-loop race fixed · `ztzkstpv` wait ≤30s for guilds before restoring, and hold events and interactions until restored · `otpswvmr` restored sessions' duration excludes downtime (heartbeat on `updated_at`, plus a `downtime` column) · `tztxkumy` pomodoro min 1 · `novtynvu` no ffmpeg, `Dockerfile.dockerignore` · `wrwysyuz` 6 shards.
- Shards: `POMOMO_SHARD_COUNT=6`; `.env.prod0` = `0,2,4`, `.env.prod1` = `1,3,5`. The count must stay even, or the guilds get split across the two DBs. Start bot-0, wait for `opened shards`, then start bot-1.

## 2026-12-02 stack (deployed 2026-12-02 17:29 UTC; to verify)

- `snysrxqu` (2026-12-02): `/start` checks Mute/Deafen Members in the voice channel (3 REST calls), forces `NoMute`/`NoDeafen` when missing, and sends the starter an ephemeral notice. `Adapter.UpdateVoiceState` only sends fields that differ from the cached voice state and skips no-ops, so restores no longer 50013 → detach in guilds without permissions. To verify: `/start` in a guild without Mute Members (expect the notice, and no `failed to shush` / `failed to restore voice state` lines).
- `qsomwysq` (2026-12-02): DAVE switched from dave-go to golibdave (Discord's libdave v1.1.0 through cgo), with no fallback. This followed dave-go's MLS group looping at epoch 1 in one channel (bot0, 2026-12-02 07:55–12:18) and the `dave ready: false` alert failures. `disgo.DaveSessionCreateFunc(golibdave.NewSession)` keeps Ready true on protocol 0 (passthrough). The image is now trixie (115MB), because the prebuilt libdave.so needs glibc 2.38 and GLIBCXX_3.4.32. To verify: alerts are audible in a DAVE channel, including after a second user joins or leaves (FOLLOWUP-01 V06/V09), and there are no `dave ready: false` lines.
- `oxktlttl` (2026-12-02): when `Adapter.conn` opens a new voice conn, `SendOpusAudio` prepends `leadInSilence` (1s) of silence frames. Listeners were dropping the first frames (DAVE key and SSRC not yet set up on their side), which cut off the start of a session's first chime. To verify: the start chime is heard in full; tune `leadInSilence` if not.

## Deploy / rollback

- Running: starling's local `:latest` = `:dave-2026-12-02` (starling ID fcb944f560af), built from jj `oxktlttl`. There are no migrations or env changes since `:todo-2026-12-01`. DB backups were taken with the bots stopped: `backups/bot{0,1}-2026-12-02-1729-pre-dave.db`.
- Rollback to `:todo-2026-12-01` (70ac14cc0813, dave-go) needs no DB restore: `docker tag …:todo-2026-12-01 …:latest`, then start bot-0, wait for `opened shards`, and start bot-1. Going back further than `:todo-2026-12-01` needs the pre-todo DBs (`backups/bot{0,1}-2026-12-01-1716-pre-todo.db`, migration 000006) and the 4-shard env files (`backups/env.prod{0,1}-2026-12-01-1716`).
- Previous: `:restore-timeout-2026-12-01` (b7853e8651c6, 4-shard env, also ghcr's `:latest`), `:shard4-2026-12-01` (7ed37c3be1ec, same env), `:fix-2026-11-30` (a1c75b47e887, 2-shard env) and `:m03-2026-11-23` (3f5c15bc60c0). An image older than `:shard4` needs the old env files (`POMOMO_SHARD_ID`) and can't run shard 0 at all anymore. There are no migrations, so rolling back needs no DB restore; DB backups `*-pre-shard4.db` are also in `backups/`.
- Rollback options on starling:
  - `:m02-2026-11-23` (6c391cd590d8, the previous prod; no DB restore needed, because M03 has no migrations);
  - `:m01-fixes-2026-11-20` (45ec3168ffdb), `:m01-disgo` (b304a023a2fa) or `:pre-m01` (02e698df90b5).
  - To roll back: `docker tag …:<tag> …:latest && docker compose up -d` in `~/stacks/pomomo-bot`. Don't `pull`.
- DB backups: `backups/bot{0,1}-2026-11-23-2231-pre-m03.db` and `*-2026-11-23-1903-pre-m02.db` (both taken with the bots stopped; the pre-M02 one is needed for any rollback past M02), plus the earlier `*-2026-11-20-1931-pre-m01-fixes.db` and `*-2026-11-19-1938-pre-m01.db`.
- Registering commands: bot0 and bot1 are shards of one Discord app, so one `cmd/register` run covers both. To keep the tokens on starling, build `cmd/register` for linux, scp it there, and run it with `POMOMO_CONFIG_PATH=~/stacks/pomomo-bot/.env.prod0`.
- **M02 adds migrations 000004 and 000005.** An older image refuses to start on a migrated DB, because golang-migrate can't find the DB's version in its source. So rolling back past M02 also means restoring the pre-deploy DB backup. Back up with the bots stopped before deploying.

## Decisions

- M01: disgo v0.20.0, `go` 1.26.0; adapter package `disgo/`; async event dispatch; one voice conn per guild per session.
- 2026-12-02: DAVE via golibdave v0.3.0 + libdave v1.1.0 (pinned to godave's `release.txt`; v1.3.0 changes the C API's memory ownership to `daveFree`). Builds need `CGO_ENABLED=1` and `golang:1.26-trixie` / `debian:trixie-slim`.
- M02 (details in `M02/PLAN.md`):
  - Stats are per server. A user gets credit only for full pomodoros completed while attached to the session's voice channel.
  - Active days are UTC days; windows are rolling 7/30/90 days.
  - Streak tiers: 🔥 at 4+ days in the week, 🔥🔥 at 16+ in the month, 🔥🔥🔥 at 64+ in the quarter.
  - `/stats me` is ephemeral; `/stats server` is a public weekly top 5 with server display names (no mentions), and departed members are omitted.
  - The end message shows duration, pomodoros, and the leaderboard. There's no per-participant message (Discord can't send unsolicited ephemerals).

- M03 (details in `M03/PLAN.md`):
  - Weekly stats use Monday–Sunday UTC weeks and calendar months: the leaderboard ranking, the server total (compared with last week up to the same point), and the card. 🔥 streaks stay rolling.
  - `/stats me` is an ephemeral PNG card, `Your Pomomo Stats`, drawn by the root-level `image` package (imported as `pomoimage`). It has no name, avatar, tiles, streak caption or footer; fires fill from the left; there's no "UTC" in date ranges; and the panel reads `TOTAL FOCUS TIME`.
  - Text fallback: title with fires, date range, and This week · This month · Lifetime.

## Blockers

- None.

## Context

- Unexplained 2026-11-19 ops events (double start at 20:27, ungraceful recreate at 20:37) were never root-caused. Check `docker logs` and `journalctl -u docker` on starling if they recur.
- Local test image `pomomo-bot:m01-test` exists (not pushed); safe to `docker rmi`.
- The sandbox's Go build cache is read-only: use `GOCACHE=$TMPDIR/gocache`. `go mod tidy` needs the sandbox disabled, because the module cache is read-only.
- Local `go build`/`go test ./cmd/bot` needs cgo and libdave: point `PKG_CONFIG_PATH` at a `dave.pc` (`libdave_install.sh v1.1.0` from godave installs one to `~/.local`). `disgo/` stays pure Go.
- `docker build` needs the sandbox disabled (docker socket). Build from the parent dir: `docker build -f pomomo-go/cmd/bot/Dockerfile .`
