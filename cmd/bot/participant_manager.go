package main

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Thiht/transactor"
	"github.com/benjamonnguyen/pomomo-go"
	"github.com/benjamonnguyen/pomomo-go/cmd/bot/models"
	"github.com/benjamonnguyen/pomomo-go/sqlite"
	"github.com/charmbracelet/log"
)

type ParticipantsRepo interface {
	InsertParticipant(context.Context, pomomo.ParticipantRecord) (pomomo.ExistingParticipantRecord, error)
	UpdateParticipant(context.Context, pomomo.ParticipantID, pomomo.ParticipantRecord) (pomomo.ExistingParticipantRecord, error)
	DeleteParticipant(context.Context, pomomo.ParticipantID) (pomomo.ExistingParticipantRecord, error)
	GetAllParticipants(context.Context) ([]pomomo.ExistingParticipantRecord, error)
	GetParticipantByUser(ctx context.Context, guildID, userID string) (pomomo.ExistingParticipantRecord, error)
	DetachOrphanedParticipants(context.Context) (int64, error)
	DeleteDetachedParticipants(ctx context.Context, before time.Time) ([]pomomo.ExistingParticipantRecord, error)
}

// ParticipantsManager adds caching and event hooks on top PartcipantsRepo
type ParticipantsManager interface {
	// AcquireVoiceChannelLock returns unlockFn that caller is responsible for calling
	AcquireVoiceChannelLock(pomomo.VoiceChannelID) func()

	// CRUD operations

	Insert(context.Context, pomomo.ParticipantRecord) (models.Participant, error)
	Delete(context.Context, pomomo.ParticipantID) error
	UpdateVoiceState(ctx context.Context, gid, uid string, cid pomomo.VoiceChannelID, vs pomomo.VoiceState) (models.Participant, error)
	DetachFromChannel(ctx context.Context, gid, uid string, cid pomomo.VoiceChannelID) (models.Participant, error)
	// Get returns the participant or a zero value; cid "" looks up detached participants
	Get(gid, uid string, cid pomomo.VoiceChannelID) models.Participant
	GetAll(pomomo.VoiceChannelID) []models.Participant
	GetVoiceChannelIDs() []pomomo.VoiceChannelID

	// RestoreCache fetches active participants from repo; should be called after init
	RestoreCache(context.Context) error
	// PruneDetached deletes participants detached for longer than maxAge, e.g. users who never rejoined voice
	PruneDetached(ctx context.Context, maxAge time.Duration) (int, error)
}

type participantsMgr struct {
	cache *participantsCache
	repo  ParticipantsRepo
	tx    transactor.Transactor
	l     log.Logger
}

func NewParticipantManager(repo ParticipantsRepo, tx transactor.Transactor, l log.Logger) ParticipantsManager {
	return &participantsMgr{
		cache: &participantsCache{
			store: make(map[pomomo.VoiceChannelID][]*models.Participant),
			locks: make(map[pomomo.VoiceChannelID]*sync.Mutex),
		},
		repo: repo,
		tx:   tx,
		l:    l,
	}
}

type participantsCache struct {
	store map[pomomo.VoiceChannelID][]*models.Participant
	locks map[pomomo.VoiceChannelID]*sync.Mutex
	mu    sync.RWMutex
}

func (c *participantsCache) add(p *models.Participant) error {
	log.Debug("participantsCache add", "pid", p.ID)
	if existing := c.get(p.Record.VoiceCID, p.Record.GuildID, p.Record.UserID); existing != nil {
		return fmt.Errorf("cache already contains participant with userID %s", p.Record.UserID)
	}
	c.store[p.Record.VoiceCID] = append(c.store[p.Record.VoiceCID], p)
	return nil
}

func (c *participantsCache) remove(cid pomomo.VoiceChannelID, gid, uid string) (models.Participant, error) {
	participants := c.store[cid]
	i := slices.IndexFunc(participants, matchParticipant(gid, uid))

	if i == -1 {
		return models.Participant{}, fmt.Errorf("participant not found for cid %s, gid %s, uid %s", cid, gid, uid)
	}

	removed := participants[i]
	c.store[cid] = slices.Delete(participants, i, i+1)

	if len(c.store[cid]) == 0 {
		delete(c.store, cid)
	}
	return *removed, nil
}

func (c *participantsCache) get(cid pomomo.VoiceChannelID, gid, uid string) *models.Participant {
	participants := c.store[cid]
	i := slices.IndexFunc(participants, matchParticipant(gid, uid))

	if i == -1 {
		return nil
	}
	return participants[i]
}

// matchParticipant matches on guild too, since detached participants of every guild share the "" channel
func matchParticipant(gid, uid string) func(*models.Participant) bool {
	return func(p *models.Participant) bool {
		return p.Record.GuildID == gid && p.Record.UserID == uid
	}
}

func (pm *participantsMgr) DetachFromChannel(ctx context.Context, gid, uid string, cid pomomo.VoiceChannelID) (models.Participant, error) {
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()

	participant := pm.cache.get(cid, gid, uid)
	if participant == nil {
		return models.Participant{}, fmt.Errorf("participant not found for voice channel %s, user %s", cid, uid)
	}

	update := participant.Record
	update.VoiceCID = ""
	updated, err := pm.repo.UpdateParticipant(ctx, participant.ID, update)
	if err != nil {
		return models.Participant{}, err
	}
	participant.Record = updated.ParticipantRecord

	_, _ = pm.cache.remove(cid, gid, uid)
	if err := pm.cache.add(participant); err != nil {
		return models.Participant{}, err
	}

	return *participant, nil
}

func (pm *participantsMgr) AcquireVoiceChannelLock(cid pomomo.VoiceChannelID) func() {
	pm.cache.mu.Lock()
	// create if not exists
	if _, exists := pm.cache.locks[cid]; !exists {
		var lock sync.Mutex
		pm.cache.locks[cid] = &lock
	}
	l := pm.cache.locks[cid]
	// don't hold cache.mu while waiting - the lock holder needs it for Get/GetAll/Insert/Delete
	pm.cache.mu.Unlock()

	l.Lock()
	return l.Unlock
}

func (pm *participantsMgr) Insert(ctx context.Context, r pomomo.ParticipantRecord) (models.Participant, error) {
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()

	var existingRecord pomomo.ExistingParticipantRecord
	var stale *pomomo.ExistingParticipantRecord
	err := pm.tx.WithinTransaction(ctx, func(ctx context.Context) error {
		existing, err := pm.repo.GetParticipantByUser(ctx, r.GuildID, r.UserID)
		switch {
		case err == sqlite.ErrNotFound:
		case err != nil:
			return err
		case existing.SessionID == r.SessionID:
			return fmt.Errorf("user %s is already a participant of session %s", r.UserID, r.SessionID)
		default:
			// Leftover from a previous session (one session per guild), e.g. a participant
			// detached because their voice state couldn't be restored. Replace it, carrying
			// over the original voice state so it's still restored when this session ends.
			if _, err := pm.repo.DeleteParticipant(ctx, existing.ID); err != nil {
				return err
			}
			r.IsMuted, r.IsDeafened = existing.IsMuted, existing.IsDeafened
			stale = &existing
		}

		existingRecord, err = pm.repo.InsertParticipant(ctx, r)
		return err
	})
	if err != nil {
		return models.Participant{}, err
	}
	if stale != nil {
		pm.l.Info("replaced stale participant", "uid", r.UserID, "gid", r.GuildID, "staleSid", stale.SessionID, "sid", r.SessionID)
		_, _ = pm.cache.remove(stale.VoiceCID, stale.GuildID, stale.UserID) // may not be cached
	}

	participant := models.Participant{
		ID:                existingRecord.ID,
		Record:            existingRecord.ParticipantRecord,
		StartedIntervalAt: existingRecord.CreatedAt,
	}

	if err := pm.cache.add(&participant); err != nil {
		return models.Participant{}, err
	}

	return participant, nil
}

func (pm *participantsMgr) RestoreCache(ctx context.Context) error {
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()

	// a row left attached after its session ended would be shushed and credited by the channel's next session
	var records []pomomo.ExistingParticipantRecord
	err := pm.tx.WithinTransaction(ctx, func(ctx context.Context) error {
		orphans, err := pm.repo.DetachOrphanedParticipants(ctx)
		if err != nil {
			return err
		}
		if orphans > 0 {
			pm.l.Warn("detached orphaned participants", "cnt", orphans)
		}
		records, err = pm.repo.GetAllParticipants(ctx)
		return err
	})
	if err != nil {
		return err
	}

	for _, record := range records {
		// cache participant
		participant := &models.Participant{
			ID:                record.ID,
			Record:            record.ParticipantRecord,
			StartedIntervalAt: time.Now(),
		}
		pm.cache.store[record.VoiceCID] = append(pm.cache.store[record.VoiceCID], participant)
	}
	log.Info("restored participantMgr cache", "cnt", len(records))

	return nil
}

func (pm *participantsMgr) PruneDetached(ctx context.Context, maxAge time.Duration) (int, error) {
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()

	var expired []pomomo.ExistingParticipantRecord
	err := pm.tx.WithinTransaction(ctx, func(ctx context.Context) error {
		var err error
		expired, err = pm.repo.DeleteDetachedParticipants(ctx, time.Now().Add(-maxAge))
		return err
	})
	if err != nil {
		return 0, err
	}
	for _, p := range expired {
		_, _ = pm.cache.remove("", p.GuildID, p.UserID) // may not be cached
	}
	return len(expired), nil
}

func (pm *participantsMgr) Delete(ctx context.Context, id pomomo.ParticipantID) error {
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()

	existing, err := pm.repo.DeleteParticipant(ctx, id)
	if err != nil {
		return err
	}
	_, err = pm.cache.remove(existing.VoiceCID, existing.GuildID, existing.UserID)
	return err
}

func (pm *participantsMgr) UpdateVoiceState(ctx context.Context, gid, uid string, cid pomomo.VoiceChannelID, vs pomomo.VoiceState) (models.Participant, error) {
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()

	participant := pm.cache.get(cid, gid, uid)
	if participant == nil {
		return models.Participant{}, fmt.Errorf("participant not found for voice channel %s, user %s", cid, uid)
	}

	newRecord := participant.Record
	newRecord.IsMuted = vs.Mute
	newRecord.IsDeafened = vs.Deaf
	updated, err := pm.repo.UpdateParticipant(ctx, participant.ID, newRecord)
	if err != nil {
		return models.Participant{}, err
	}
	participant.Record = updated.ParticipantRecord

	return *participant, nil
}

func (pm *participantsMgr) Get(gid, uid string, cid pomomo.VoiceChannelID) models.Participant {
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()

	if p := pm.cache.get(cid, gid, uid); p != nil {
		return *p
	}
	return models.Participant{}
}

func (pm *participantsMgr) GetAll(cid pomomo.VoiceChannelID) []models.Participant {
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()

	var res []models.Participant
	for _, p := range pm.cache.store[cid] {
		res = append(res, *p)
	}
	return res
}

func (pm *participantsMgr) GetVoiceChannelIDs() []pomomo.VoiceChannelID {
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()

	var res []pomomo.VoiceChannelID
	for cid := range pm.cache.store {
		res = append(res, cid)
	}
	return res
}
