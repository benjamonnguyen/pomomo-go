package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Thiht/transactor"
	"github.com/benjamonnguyen/pomomo-go"
	"github.com/benjamonnguyen/pomomo-go/cmd/bot/models"
	"github.com/charmbracelet/log"
)

var updateTickRate = 20 * time.Second

type startSessionRequest struct {
	guildID, textCID, voiceCID, messageID string
	settings                              pomomo.SessionSettingsRecord

	// user that is starting the session to be joined as participant
	user struct {
		id         string
		mute, deaf bool
	}
}

type SessionRepo interface {
	InsertSession(context.Context, pomomo.SessionRecord) (pomomo.ExistingSessionRecord, error)
	UpdateSession(context.Context, pomomo.SessionID, pomomo.SessionRecord) (pomomo.ExistingSessionRecord, error)
	TouchSession(context.Context, pomomo.SessionID) error
	DeleteSession(context.Context, pomomo.SessionID) (pomomo.ExistingSessionRecord, error)
	GetSession(context.Context, pomomo.SessionID) (pomomo.ExistingSessionRecord, error)
	GetSessionsByStatus(context.Context, ...pomomo.SessionStatus) ([]pomomo.ExistingSessionRecord, error)

	// settings
	InsertSettings(context.Context, pomomo.SessionSettingsRecord) (pomomo.ExistingSessionSettingsRecord, error)
	GetSettings(context.Context, pomomo.SessionID) (pomomo.ExistingSessionSettingsRecord, error)
	DeleteSettings(context.Context, pomomo.SessionID) (pomomo.ExistingSessionSettingsRecord, error)
}

// FocusIntervalRepo records completed pomodoros for stats
type FocusIntervalRepo interface {
	InsertFocusIntervals(context.Context, ...pomomo.FocusIntervalRecord) error
}

type SessionManager interface {
	HasSession(textCID string) bool
	GetSession(cid pomomo.TextChannelID) (models.Session, error)
	StartSession(context.Context, startSessionRequest) (models.Session, error)
	EndSession(ctx context.Context, cid pomomo.TextChannelID) (models.Session, error)
	EndGuildSessions(ctx context.Context, gid string) error
	SkipInterval(ctx context.Context, cid pomomo.TextChannelID) (models.Session, error)
	RestoreSessions(context.Context) error

	//
	HasVoiceSession(voiceCID string) bool
	GuildSessionCnt(gid string) int

	// lifecycle hooks
	AfterUpdate(func(ctx context.Context, before, curr models.Session))

	//
	Shutdown() error
}

// Lock order: a session's lock (sessionCache.Get/Hold), then a voice channel lock
// (ParticipantsManager.AcquireVoiceChannelLock), then participantsCache.mu and sessionCache.cacheMu.
// The last two are only held briefly and never while acquiring another lock, so they can be taken under
// either of the others. Never wait on a session lock while holding a voice channel lock: SkipInterval
// runs afterUpdate, which takes the voice channel lock, while holding the session lock.
type sessionManager struct {
	repo      SessionRepo
	stats     FocusIntervalRepo
	tx        transactor.Transactor
	cache     *sessionCache
	wg        sync.WaitGroup
	parentCtx context.Context
	pm        ParticipantsManager

	afterUpdate func(ctx context.Context, before, curr models.Session)
}

func NewSessionManager(ctx context.Context, repo SessionRepo, stats FocusIntervalRepo, pm ParticipantsManager, tx transactor.Transactor) SessionManager {
	cache := sessionCache{
		sessions:         make(map[pomomo.TextChannelID]*models.Session),
		locks:            make(map[pomomo.TextChannelID]*sync.Mutex),
		cancelFuncs:      make(map[pomomo.TextChannelID]func()),
		guildSessionCnts: make(map[string]int),
		voiceChannels:    make(map[pomomo.VoiceChannelID]struct{}),
	}

	return &sessionManager{
		cache:     &cache,
		repo:      repo,
		stats:     stats,
		pm:        pm,
		tx:        tx,
		parentCtx: ctx,
	}
}

func (m *sessionManager) HasVoiceSession(voiceCID string) bool {
	m.cache.cacheMu.RLock()
	defer m.cache.cacheMu.RUnlock()
	_, exists := m.cache.voiceChannels[pomomo.VoiceChannelID(voiceCID)]
	return exists
}

func (m *sessionManager) GuildSessionCnt(gid string) int {
	m.cache.cacheMu.RLock()
	defer m.cache.cacheMu.RUnlock()
	return m.cache.guildSessionCnts[gid]
}

func (m *sessionManager) RestoreSessions(ctx context.Context) error {
	var toRestore []*models.Session
	var toEnd []models.Session
	err := m.tx.WithinTransaction(ctx, func(ctx context.Context) error {
		pendingSessionRecords, err := m.repo.GetSessionsByStatus(ctx, pomomo.SessionRunning, pomomo.SessionPaused)
		if err != nil {
			return err
		}

		for _, r := range pendingSessionRecords {
			existingSettings, err := m.repo.GetSettings(ctx, r.ID)
			if err != nil {
				return err
			}
			session := models.SessionFromExistingRecords(r, existingSettings)
			// updated_at is touched every tick while the bot runs
			if downtime := time.Since(r.UpdatedAt); downtime > 0 {
				session.Record.Downtime += downtime.Truncate(time.Second)
			}
			if session.TimeRemaining() < (-1 * time.Hour) {
				// bot has been down for over an hour
				toEnd = append(toEnd, session)
				continue
			}
			for session.TimeRemaining() <= 0 {
				session.GoNextInterval(true)
			}
			// persist the downtime now, or another restart before the next interval would lose it
			if _, err := m.repo.UpdateSession(ctx, session.ID, session.Record); err != nil {
				return err
			}
			toRestore = append(toRestore, &session)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// end stale sessions
	for _, s := range toEnd {
		ended, err := m.endSession(m.parentCtx, s)
		if err != nil {
			log.Error("failed ending stale session", "sessionID", s.ID, "err", err)
			continue
		}
		if m.afterUpdate != nil {
			// parentCtx since participant cleanup can outlast the init timeout
			m.afterUpdate(m.parentCtx, s, ended)
		}
		log.Info("ended stale session", "sessionID", s.ID)
		continue
	}

	//
	sessionCtxs := m.cache.Add(m.parentCtx, toRestore...)
	for i, sessionCtx := range sessionCtxs {
		session := *toRestore[i]
		if m.afterUpdate != nil {
			// parentCtx since voice alerts can outlast the init timeout; async so startup doesn't wait on voice
			go m.afterUpdate(m.parentCtx, models.Session{}, session)
		}
		m.startUpdateLoop(sessionCtx, session.Record.TextCID)
	}
	log.Info("restored pending sessions", "count", len(toRestore))
	return nil
}

func (m *sessionManager) HasSession(textCID string) bool {
	return m.cache.Has(pomomo.TextChannelID(textCID))
}

func (m *sessionManager) GetSession(cid pomomo.TextChannelID) (models.Session, error) {
	s, unlock := m.cache.Get(cid)
	if s == nil {
		return models.Session{}, fmt.Errorf("session not found for textCID: %v", cid)
	}
	defer unlock()
	return *s, nil
}

func (m *sessionManager) AfterUpdate(handler func(ctx context.Context, before, curr models.Session)) {
	m.afterUpdate = handler
}

func (m *sessionManager) updateSession(ctx context.Context, s *models.Session) error {
	if s.TimeRemaining() > 0 {
		// heartbeat for measuring downtime on restore - not worth skipping the tick over
		if err := m.repo.TouchSession(ctx, s.ID); err != nil {
			log.Warn("failed to touch session", "sid", s.ID, "err", err)
		}
		return nil
	}
	// credit before advancing, while the completed pomodoro is still current
	var credits []pomomo.FocusIntervalRecord
	if s.Record.CurrentInterval == pomomo.PomodoroInterval {
		credits = m.focusIntervals(*s)
	}
	s.GoNextInterval(true)
	return m.tx.WithinTransaction(ctx, func(ctx context.Context) error {
		if _, err := m.repo.UpdateSession(ctx, s.ID, s.Record); err != nil {
			return err
		}
		if len(credits) == 0 {
			return nil
		}
		return m.stats.InsertFocusIntervals(ctx, credits...)
	})
}

// focusIntervals credits the current pomodoro to participants attached to the session's voice channel.
// Restore catch-up and skips don't go through updateSession, so they aren't credited.
func (m *sessionManager) focusIntervals(s models.Session) []pomomo.FocusIntervalRecord {
	if s.Settings.Pomodoro <= 0 {
		return nil
	}
	completedAt := s.Record.IntervalStartedAt.Add(s.Record.TimeRemainingAtStart)
	var credits []pomomo.FocusIntervalRecord
	for _, p := range m.pm.GetAll(s.Record.VoiceCID) {
		credits = append(credits, pomomo.FocusIntervalRecord{
			GuildID:     s.Record.GuildID,
			UserID:      p.Record.UserID,
			SessionID:   s.ID,
			Pomodoro:    s.Record.CompletedPomodoros + 1,
			Duration:    s.Settings.Pomodoro,
			CompletedAt: completedAt,
		})
	}
	return credits
}

func (m *sessionManager) startUpdateLoop(ctx context.Context, cid pomomo.TextChannelID) {
	m.wg.Go(func() {
		var updateMu sync.Mutex
		ticker := time.NewTicker(updateTickRate)
		for {
			// select may pick a pending tick over ctx.Done
			if ctx.Err() != nil {
				return
			}
			func() {
				s, unlock := m.cache.Get(cid)
				defer unlock()
				if s == nil {
					log.Error("UNEXPECTED - ending update loop - session not found", "textCID", cid)
					return
				}

				before := *s
				if err := m.updateSession(ctx, s); err != nil {
					log.Error("failed to update session interval in timer", "sessionID", s.ID, "err", err)
					return
				}
				// copy while locked - s is only safe to read under the session lock
				curr := *s

				if m.afterUpdate != nil {
					// can't rely on onSessionUpdate to handle ctx timeout - if still locked, skip call
					go func() {
						if updateMu.TryLock() {
							defer updateMu.Unlock()
							m.afterUpdate(ctx, before, curr)
						}
					}()
				}
			}()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				continue
			}
		}
	})
}

func (m *sessionManager) StartSession(ctx context.Context, req startSessionRequest) (models.Session, error) {
	session := models.NewSession("", req.guildID, req.textCID, req.voiceCID, req.messageID, req.settings)

	if m.cache.Has(session.Record.TextCID) {
		return models.Session{}, fmt.Errorf("session already exists for guild %s channel %s", req.guildID, req.textCID)
	}

	// Execute transaction
	release := m.cache.Hold(session.Record.TextCID)
	err := m.tx.WithinTransaction(ctx, func(ctx context.Context) error {
		// Insert session record
		inserted, err := m.repo.InsertSession(ctx, session.Record)
		if err != nil {
			return fmt.Errorf("failed to insert session: %w", err)
		}

		// Insert session settings record
		req.settings.SessionID = inserted.ID
		_, err = m.repo.InsertSettings(ctx, req.settings)
		if err != nil {
			return fmt.Errorf("failed to insert session settings: %w", err)
		}

		session.ID = inserted.ID
		session.StartedAt = inserted.CreatedAt
		return nil
	})
	release()
	if err != nil {
		return models.Session{}, fmt.Errorf("failed to start session: %w", err)
	}
	sessionCtxs := m.cache.Add(m.parentCtx, &session)

	// user that starts session is automatically joined as a participant
	unlock := m.pm.AcquireVoiceChannelLock(session.Record.VoiceCID)
	_, err = m.pm.Insert(ctx, pomomo.ParticipantRecord{
		SessionID:  session.ID,
		GuildID:    session.Record.GuildID,
		VoiceCID:   session.Record.VoiceCID,
		UserID:     req.user.id,
		IsMuted:    req.user.mute,
		IsDeafened: req.user.deaf,
	})
	// before Remove, which takes the session lock (see lock order)
	unlock()
	if err != nil {
		// without a participant, the first tick would silently end the session as empty
		if _, endErr := m.endSession(ctx, session); endErr != nil {
			log.Error("failed to end session without participants", "sid", session.ID, "err", endErr)
		}
		m.cache.Remove(session.Record.TextCID)
		return models.Session{}, fmt.Errorf("failed to insert original participant: %w", err)
	}

	// copy before the update loop starts writing to the cached session
	started := session
	m.startUpdateLoop(sessionCtxs[0], session.Record.TextCID)
	return started, nil
}

func (m *sessionManager) SkipInterval(ctx context.Context, cid pomomo.TextChannelID) (models.Session, error) {
	s, unlock := m.cache.Get(cid)
	if s == nil {
		return models.Session{}, fmt.Errorf("session not found for textCID: %v", cid)
	}
	defer unlock()

	before := *s
	s.GoNextInterval(false)
	// TODO GoNextInterval codesmell
	s.Record.IntervalStartedAt = time.Now()
	s.Record.Skips += 1

	// Update database with new interval state
	err := m.tx.WithinTransaction(ctx, func(ctx context.Context) error {
		_, err := m.repo.UpdateSession(ctx, s.ID, s.Record)
		return err
	})
	if err != nil {
		return models.Session{}, fmt.Errorf("failed to skip interval: %w", err)
	}

	if m.afterUpdate != nil {
		m.afterUpdate(ctx, before, *s)
	}
	return *s, nil
}

func (m *sessionManager) endSession(ctx context.Context, s models.Session) (models.Session, error) {
	s.Record.Status = pomomo.SessionEnded
	err := m.tx.WithinTransaction(ctx, func(ctx context.Context) error {
		_, err := m.repo.UpdateSession(ctx, s.ID, s.Record)
		if err != nil {
			return fmt.Errorf("failed to update session status: %w", err)
		}

		if _, err := m.repo.DeleteSettings(ctx, s.ID); err != nil {
			return fmt.Errorf("failed to delete session settings: %w", err)
		}
		return nil
	})
	return s, err
}

func (m *sessionManager) EndSession(ctx context.Context, cid pomomo.TextChannelID) (models.Session, error) {
	s, unlock := m.cache.Get(cid)
	if s == nil {
		return models.Session{}, fmt.Errorf("session not found for textCID: %v", cid)
	}

	ended, err := m.endSession(ctx, *s)
	unlock()
	if err != nil {
		return models.Session{}, fmt.Errorf("failed to end session: %w", err)
	}

	m.cache.Remove(cid)
	if m.afterUpdate != nil {
		m.afterUpdate(ctx, *s, ended)
	}
	return ended, nil
}

func (m *sessionManager) EndGuildSessions(ctx context.Context, gid string) error {
	m.cache.cacheMu.RLock()
	var cids []pomomo.TextChannelID
	for cid, s := range m.cache.sessions {
		if s.Record.GuildID == gid {
			cids = append(cids, cid)
		}
	}
	m.cache.cacheMu.RUnlock()

	var errs []error
	for _, cid := range cids {
		ended, err := m.EndSession(ctx, cid)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		log.Info("ended guild session", "sid", ended.ID, "gid", gid)
	}
	return errors.Join(errs...)
}

func (m *sessionManager) Shutdown() error {
	m.cache.cacheMu.Lock()
	for _, c := range m.cache.cancelFuncs {
		c()
	}
	// update loops need cacheMu to exit
	m.cache.cacheMu.Unlock()

	// Wait for all timer goroutines to exit
	m.wg.Wait()
	return nil
}

// Cache

type sessionCache struct {
	cacheMu          sync.RWMutex
	sessions         map[pomomo.TextChannelID]*models.Session
	locks            map[pomomo.TextChannelID]*sync.Mutex
	cancelFuncs      map[pomomo.TextChannelID]func()
	voiceChannels    map[pomomo.VoiceChannelID]struct{}
	guildSessionCnts map[string]int
}

// Add returns cancellable session contexts
func (c *sessionCache) Add(ctx context.Context, sessions ...*models.Session) []context.Context {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	sessionCtxs := make([]context.Context, 0, len(sessions))
	for _, s := range sessions {
		s.Greeting = getGreeting() // so that greeting doesn't change between updates
		key := s.Record.TextCID
		_, exists := c.locks[key] // checks locks instead of sessions in case of Hold()
		if exists {
			panic("session already exists for key: " + key)
		}
		c.locks[key] = &sync.Mutex{}
		c.sessions[key] = s
		sessionCtx, cancel := context.WithCancel(ctx)
		c.cancelFuncs[key] = cancel
		sessionCtxs = append(sessionCtxs, sessionCtx)
		c.voiceChannels[s.Record.VoiceCID] = struct{}{}
		c.guildSessionCnts[s.Record.GuildID] += 1
	}

	return sessionCtxs
}

func (c *sessionCache) Remove(cid pomomo.TextChannelID) {
	s, unlock := c.Get(cid)
	if s == nil {
		log.Debug("session not found in cache", "textCID", cid)
		return
	}
	// waiters re-check the cache after acquiring the lock
	defer unlock()

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	c.cancelFuncs[cid]()
	delete(c.cancelFuncs, cid)
	delete(c.sessions, cid)
	delete(c.locks, cid)
	delete(c.voiceChannels, s.Record.VoiceCID)
	c.guildSessionCnts[s.Record.GuildID] -= 1
}

func (c *sessionCache) Get(cid pomomo.TextChannelID) (*models.Session, func()) {
	c.cacheMu.RLock()
	l, exists := c.locks[cid] // checks locks instead of sessions in case of Hold()
	c.cacheMu.RUnlock()
	if !exists {
		return nil, nil
	}

	// don't hold cacheMu while waiting, the lock holder may need it
	l.Lock()
	c.cacheMu.RLock()
	defer c.cacheMu.RUnlock()
	s := c.sessions[cid]
	if s == nil || c.locks[cid] != l {
		// removed or released from Hold() while waiting
		l.Unlock()
		return nil, nil
	}
	return s, l.Unlock
}

func (c *sessionCache) Has(cid pomomo.TextChannelID) bool {
	c.cacheMu.RLock()
	defer c.cacheMu.RUnlock()

	_, exists := c.locks[cid] // checks locks instead of sessions in case of Hold()
	return exists
}

func (c *sessionCache) Hold(cid pomomo.TextChannelID) func() {
	c.cacheMu.Lock()
	if l := c.locks[cid]; l != nil {
		c.cacheMu.Unlock()
		l.Lock()
		return l.Unlock
	}
	defer c.cacheMu.Unlock()

	mu := &sync.Mutex{}
	mu.Lock()
	c.locks[cid] = mu
	return func() {
		c.cacheMu.Lock()
		defer c.cacheMu.Unlock()
		delete(c.locks, cid)
		mu.Unlock()
	}
}
