# TODO

Remaining work as of 2026-12-01. Nothing is blocking: both bots are up on 4 shards and all of the 2026-12-01 fixes are deployed.

## 1. Check in Discord

None of these have been tested in Discord yet.

- [ ] **Voice through the new sharding setup (urgent):** start a session on a server served by each bot (bot0 runs shards 0 and 2, bot1 runs 1 and 3). Confirm the alert sound plays and mute/unmute work. Every voice operation now goes through disgo's ShardManager.
- [ ] **Join while a session is ending (2026-12-01 fix):** press Join just as a session ends. The user should end up neither muted nor stuck in a session that has ended.
- [ ] **M03 FOLLOWUP-01 V01–V09:** the `/stats` card, how it looks on mobile and in light theme, a user with no stats yet, `/stats scope:server`, and the text fallback.
- [ ] **M02 FOLLOWUP-01 V03–V10:** credit for pomodoros, the interval count surviving a restart, the end message, skips not being credited, and the 🔥 streak markers.
- [ ] **M01 FOLLOWUP-01:** V18 (gateway reconnect, the original outage); V06, V08 and V09 (voice alert across the encrypted-voice/DAVE cases); V15–V17 and V20–V25.

## 2. Bugs and robustness

- [ ] **No SQLite `busy_timeout`** (open since M02). A Join or Skip that lands at the same moment as a timer tick fails with `SQLITE_BUSY`. Fix: `_pragma=busy_timeout(5000)` in the DB URL or in deadsimple's `Open`.
- [ ] **End-of-session cleanup deletes the row even when unmuting fails.** The cleanup in `cmd/bot/main.go` calls `pm.Delete` after `restoreVoiceState` fails, so the user stays muted and nothing is left to restore from. Detach the row instead, as `RemoveParticipantOnVoiceChannelLeave` does.
- [ ] **Defensive: detach orphans in `RestoreCache`.** A voice channel has at most one live session (`HasVoiceSession` check), so participant lookup by voice channel is fine. It only goes wrong for an orphan (a row whose `voice_channel_id` is still set but whose session has ended): the next session in that channel would shush and credit it. The join race that created orphans was fixed on 2026-12-01, but a failed `pm.Delete` during end-of-session cleanup can still leave one. In `RestoreCache`, detach rows whose session isn't running or paused.
- [ ] **Lock-ordering audit.** M01 flagged `participantsMgr.AcquireVoiceChannelLock` and `sessionCache.Get`; the first was fixed on 2026-12-01. `SkipInterval` still takes the session lock and then the voice-channel lock. Check every place that takes both.
- [ ] **Startup races.** After a restart, autoshush can run before Discord has sent voice states: `voice state not found` / `guild … not loaded` is logged at ERRO and should be Debug or Warn. Interactions that arrive while sessions are still restoring get "session not found".

## 3. Ops

- [ ] **Detached participants never expire** (3 on bot0 and 8 on bot1 as of 2026-12-01). A user who never rejoins voice in that server keeps their row forever. Add a cleanup that removes them after about 30 days.
- [ ] **Shard headroom.** Discord recommends 5 shards and prod runs 4. If shards approach 2,500 servers again, 8 shards keeps the same DB mapping (old shard s → {s, s+2, s+4, s+6}).
- [ ] **Image and build.** `ffmpeg` is still in the runtime image but unused (sounds are pre-encoded `.dca`). Use a minimal build context (just `pomomo-go/` and `deadsimple/`) or add a parent-level `.dockerignore`.
- [ ] **Report generator.** bot1's "0 sessions started" in the logs was the deadlock, not a collector bug. Check that the next daily reports match the DB.

## 4. Product gaps (lower priority)

- [ ] The session duration on restored sessions includes time the bot was down (`StartedAt` comes from `created_at`).
- [ ] The update loop gives credit for pomodoros it catches up on after lagging (e.g. after the host was suspended).
- [ ] `pomodoro:0` sessions are never credited.
- [ ] No retention: stats are never deleted, even after the bot leaves a server, and there's no way to delete a user's stats.
- [ ] Weeks reset at Monday 00:00 UTC (the card doesn't say UTC), and the 🔥 streak uses a rolling window while the card's bars use the Monday week, so a Monday can show 🔥 with a single bar.
