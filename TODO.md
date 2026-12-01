# TODO

Remaining work as of 2026-12-01. Nothing is blocking: both bots are up on 4 shards and all of the 2026-12-01 fixes are deployed.

## 2. Bugs and robustness

- [o] **No SQLite `busy_timeout`** (open since M02). A Join or Skip that lands at the same moment as a timer tick fails with `SQLITE_BUSY`. Fix: `_pragma=busy_timeout(5000)` in the DB URL or in deadsimple's `Open`.
- [o] **End-of-session cleanup deletes the row even when unmuting fails.** The cleanup in `cmd/bot/main.go` calls `pm.Delete` after `restoreVoiceState` fails, so the user stays muted and nothing is left to restore from. Detach the row instead, as `RemoveParticipantOnVoiceChannelLeave` does.
- [o] **Defensive: detach orphans in `RestoreCache`.** A voice channel has at most one live session (`HasVoiceSession` check), so participant lookup by voice channel is fine. It only goes wrong for an orphan (a row whose `voice_channel_id` is still set but whose session has ended): the next session in that channel would shush and credit it. The join race that created orphans was fixed on 2026-12-01, but a failed `pm.Delete` during end-of-session cleanup can still leave one. In `RestoreCache`, detach rows whose session isn't running or paused.
- [o] **Lock-ordering audit.** M01 flagged `participantsMgr.AcquireVoiceChannelLock` and `sessionCache.Get`; the first was fixed on 2026-12-01. `SkipInterval` still takes the session lock and then the voice-channel lock. Check every place that takes both.
- [o] **Startup races.** After a restart, autoshush can run before Discord has sent voice states: `voice state not found` / `guild … not loaded` is logged at ERRO and should be Debug or Warn. Interactions that arrive while sessions are still restoring get "session not found".

## 3. Ops

- [o] **Detached participants never expire** (3 on bot0 and 8 on bot1 as of 2026-12-01). A user who never rejoins voice in that server keeps their row forever. Add a cleanup that removes them after about 30 days.
- [o] **Shard headroom.** Discord recommends 5 shards and prod runs 4. If shards approach 2,500 servers again, 8 shards keeps the same DB mapping (old shard s → {s, s+2, s+4, s+6}).
- [o] **Image and build.** `ffmpeg` is still in the runtime image but unused (sounds are pre-encoded `.dca`). Use a minimal build context (just `pomomo-go/` and `deadsimple/`) or add a parent-level `.dockerignore`.

## 4. Product gaps (lower priority)

- [o] The session duration on restored sessions includes time the bot was down (`StartedAt` comes from `created_at`).
- [o] `pomodoro:0` sessions are never credited.
