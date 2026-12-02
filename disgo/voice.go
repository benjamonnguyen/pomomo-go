package disgo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/benjamonnguyen/pomomo-go"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
	"github.com/disgoorg/omit"
	"github.com/disgoorg/snowflake/v2"
)

const (
	voiceOpenTimeout  = 10 * time.Second
	voiceCloseTimeout = 5 * time.Second
	// daveReadyTimeout bounds how long an alert waits on top of its own length,
	// since the audio sender doesn't pull frames until the DAVE session is ready.
	daveReadyTimeout = 10 * time.Second
	// leadInSilence plays before audio on a fresh voice conn. Listeners drop the first frames
	// until they've executed the DAVE transition with the bot's key and mapped its SSRC,
	// which cut off the start of a session's first alert.
	leadInSilence = time.Second
)

// ErrVoiceStateNotFound means the member isn't connected to voice in a loaded guild.
var ErrVoiceStateNotFound = errors.New("voice state not found")

// ErrGuildNotLoaded means the guild's GUILD_CREATE (with its voice states) hasn't arrived yet, e.g. right after startup.
var ErrGuildNotLoaded = errors.New("guild not loaded")

// Adapter implements voice state and audio operations on disgo.
// Voice connections are kept per guild and reused across alerts.
type Adapter struct {
	rest   rest.Rest
	caches cache.Caches
	vm     voice.Manager

	mu         sync.Mutex
	guildLocks map[snowflake.ID]*sync.Mutex
}

func NewAdapter(r rest.Rest, caches cache.Caches, vm voice.Manager) *Adapter {
	return &Adapter{
		rest:       r,
		caches:     caches,
		vm:         vm,
		guildLocks: make(map[snowflake.ID]*sync.Mutex),
	}
}

// UpdateVoiceState server mutes/deafens a member, sending only the fields that differ from the cached voice state,
// so a session that never shushed (e.g. missing permissions) doesn't need Mute/Deafen Members to restore.
func (a *Adapter) UpdateVoiceState(gid, uid string, mute, deaf bool) error {
	ids, err := ParseIDs(gid, uid)
	if err != nil {
		return err
	}
	update := discord.MemberUpdate{
		Mute: &mute,
		Deaf: &deaf,
	}
	if vs, ok := a.caches.VoiceState(ids[0], ids[1]); ok {
		if vs.GuildMute == mute {
			update.Mute = nil
		}
		if vs.GuildDeaf == deaf {
			update.Deaf = nil
		}
		if update.Mute == nil && update.Deaf == nil {
			return nil
		}
	}
	_, err = a.rest.UpdateMember(ids[0], ids[1], update)
	return err
}

// ShushPermissions reports whether the bot can server mute and deafen members in voice channel cid.
func (a *Adapter) ShushPermissions(gid string, cid pomomo.VoiceChannelID) (mute, deafen bool, err error) {
	ids, err := ParseIDs(gid, string(cid))
	if err != nil {
		return false, false, err
	}
	self, ok := a.caches.SelfUser()
	if !ok {
		return false, false, errors.New("self user not cached")
	}
	ch, err := a.rest.GetChannel(ids[1])
	if err != nil {
		return false, false, err
	}
	gch, ok := ch.(discord.GuildChannel)
	if !ok {
		return false, false, fmt.Errorf("channel %s isn't a guild channel", cid)
	}
	member, err := a.rest.GetMember(ids[0], self.ID)
	if err != nil {
		return false, false, err
	}
	roles, err := a.rest.GetRoles(ids[0])
	if err != nil {
		return false, false, err
	}
	perms := channelPermissions(gch, *member, roles)
	return perms.Has(discord.PermissionMuteMembers), perms.Has(discord.PermissionDeafenMembers), nil
}

// channelPermissions resolves member's permissions in channel, reusing disgo's cache logic on a throwaway role cache.
// The bot is never the guild owner, so the guild itself isn't needed.
func channelPermissions(channel discord.GuildChannel, member discord.Member, roles []discord.Role) discord.Permissions {
	c := cache.New(cache.WithCaches(cache.FlagRoles))
	for _, r := range roles {
		r.GuildID = member.GuildID
		c.AddRole(r)
	}
	return c.MemberPermissionsInChannel(channel, member)
}

// MoveMember moves a member into the voice channel cid.
func (a *Adapter) MoveMember(gid, uid string, cid pomomo.VoiceChannelID) error {
	ids, err := ParseIDs(gid, uid, string(cid))
	if err != nil {
		return err
	}
	_, err = a.rest.UpdateMember(ids[0], ids[1], discord.MemberUpdate{
		ChannelID: omit.NewPtr(ids[2]),
	})
	return err
}

// GetVoiceState returns the member's cached voice state; errors if they aren't in a voice channel.
func (a *Adapter) GetVoiceState(gid, uid string) (pomomo.VoiceState, error) {
	ids, err := ParseIDs(gid, uid)
	if err != nil {
		return pomomo.VoiceState{}, err
	}
	// voice states only arrive with GUILD_CREATE - don't report a member as out of voice before then
	if _, ok := a.caches.Guild(ids[0]); !ok || a.caches.IsGuildUnready(ids[0]) || a.caches.IsGuildUnavailable(ids[0]) {
		return pomomo.VoiceState{}, fmt.Errorf("%w: %s", ErrGuildNotLoaded, gid)
	}
	vs, ok := a.caches.VoiceState(ids[0], ids[1])
	if !ok || vs.ChannelID == nil {
		return pomomo.VoiceState{}, fmt.Errorf("%w for guild %s, user %s", ErrVoiceStateNotFound, gid, uid)
	}
	return pomomo.VoiceState{
		ChannelID: FormatID[pomomo.VoiceChannelID](*vs.ChannelID),
		Mute:      vs.GuildMute,
		Deaf:      vs.GuildDeaf,
	}, nil
}

func (a *Adapter) guildLock(gid snowflake.ID) *sync.Mutex {
	a.mu.Lock()
	defer a.mu.Unlock()
	l, ok := a.guildLocks[gid]
	if !ok {
		l = &sync.Mutex{}
		a.guildLocks[gid] = l
	}
	return l
}

// SendOpusAudio plays opus packets in voice channel cID, reusing the guild's voice connection.
// Returns once all packets have been handed to the audio sender.
func (a *Adapter) SendOpusAudio(ctx context.Context, packets [][]byte, gID string, cID pomomo.VoiceChannelID) error {
	if len(packets) == 0 {
		return nil
	}
	ids, err := ParseIDs(gID, string(cID))
	if err != nil {
		return err
	}

	l := a.guildLock(ids[0])
	l.Lock()
	defer l.Unlock()

	conn, opened, err := a.conn(ctx, ids[0], ids[1])
	if err != nil {
		return err
	}
	if opened {
		packets = withLeadIn(packets)
	}

	p := newFrameProvider(packets)
	conn.SetOpusFrameProvider(p)

	timeout := time.Duration(len(packets))*voice.OpusFrameSizeMs*time.Millisecond + daveReadyTimeout
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		p.Close()
		return ctx.Err()
	case <-t.C:
		p.Close()
		return fmt.Errorf("timeout playing audio, dave ready: %t, dave protocol version: %d", conn.DAVE().Ready(), daveProtocolVersion(conn.DAVE()))
	}
}

// DaveSessionCreateFunc wraps create (golibdave.NewSession in prod) for the voice manager.
// The audio sender gates on Ready, but a DAVE session's Ready stays false forever on channels
// without E2EE (protocol version 0), where frames are sent in passthrough - so Ready is true there.
func DaveSessionCreateFunc(create godave.SessionCreateFunc) godave.SessionCreateFunc {
	return func(l *slog.Logger, uid godave.UserID, cb godave.Callbacks) godave.Session {
		return &daveSession{Session: create(l, uid, cb), pending: make(map[uint16]uint16)}
	}
}

// daveSession tracks the protocol version the same way the session applies it:
// on select protocol ack, and on executing a prepared transition.
type daveSession struct {
	godave.Session

	mu      sync.Mutex
	version uint16
	pending map[uint16]uint16 // transition ID -> protocol version
}

func (s *daveSession) Ready() bool {
	s.mu.Lock()
	passthrough := s.version == 0
	s.mu.Unlock()
	return passthrough || s.Session.Ready()
}

func (s *daveSession) protocolVersion() uint16 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

func (s *daveSession) OnSelectProtocolAck(protocolVersion uint16) {
	s.mu.Lock()
	s.version = protocolVersion
	s.mu.Unlock()
	s.Session.OnSelectProtocolAck(protocolVersion)
}

func (s *daveSession) OnDavePrepareTransition(transitionID uint16, protocolVersion uint16) {
	s.mu.Lock()
	s.pending[transitionID] = protocolVersion
	s.mu.Unlock()
	s.Session.OnDavePrepareTransition(transitionID, protocolVersion)
}

func (s *daveSession) OnDaveExecuteTransition(transitionID uint16) {
	s.mu.Lock()
	if v, ok := s.pending[transitionID]; ok {
		s.version = v
		delete(s.pending, transitionID)
	}
	s.mu.Unlock()
	s.Session.OnDaveExecuteTransition(transitionID)
}

// daveProtocolVersion returns the session's protocol version, or -1 if unknown.
func daveProtocolVersion(s godave.Session) int {
	if ds, ok := s.(*daveSession); ok {
		return int(ds.protocolVersion())
	}
	return -1
}

// withLeadIn prepends leadInSilence of silence frames to packets.
func withLeadIn(packets [][]byte) [][]byte {
	n := int(leadInSilence / (voice.OpusFrameSizeMs * time.Millisecond))
	frames := make([][]byte, 0, n+len(packets))
	for range n {
		frames = append(frames, voice.SilenceAudioFrame)
	}
	return append(frames, packets...)
}

// conn returns a ready voice connection to channel cid, (re)opening it if needed; opened reports a new conn.
// Caller holds the guild lock.
func (a *Adapter) conn(ctx context.Context, gid, cid snowflake.ID) (conn voice.Conn, opened bool, err error) {
	conn = a.vm.GetConn(gid)
	if conn != nil {
		if ch := conn.ChannelID(); ch != nil && *ch == cid && conn.Gateway().Status() == voice.StatusReady {
			return conn, false, nil
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), voiceCloseTimeout)
		conn.Close(closeCtx)
		cancel()
	}

	conn = a.vm.CreateConn(gid)
	openCtx, cancel := context.WithTimeout(ctx, voiceOpenTimeout)
	defer cancel()
	if err := conn.Open(openCtx, cid, false, true); err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), voiceCloseTimeout)
		conn.Close(closeCtx)
		cancel()
		return nil, false, fmt.Errorf("failed opening voice conn: %w", err)
	}
	return conn, true, nil
}

// CloseVoice disconnects from voice in guild gID, if connected.
func (a *Adapter) CloseVoice(ctx context.Context, gID string) error {
	gid, err := ParseID(gID)
	if err != nil {
		return err
	}
	l := a.guildLock(gid)
	l.Lock()
	defer l.Unlock()

	if conn := a.vm.GetConn(gid); conn != nil {
		conn.Close(ctx)
	}
	return nil
}

// frameProvider hands out a fixed set of opus frames to a voice.AudioSender, then signals done.
type frameProvider struct {
	mu     sync.Mutex
	frames [][]byte
	done   chan struct{}
	once   sync.Once
}

var _ voice.OpusFrameProvider = (*frameProvider)(nil)

func newFrameProvider(frames [][]byte) *frameProvider {
	return &frameProvider{
		frames: frames,
		done:   make(chan struct{}),
	}
}

func (p *frameProvider) ProvideOpusFrame() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.frames) == 0 {
		p.finish()
		return nil, io.EOF
	}
	f := p.frames[0]
	p.frames = p.frames[1:]
	return f, nil
}

func (p *frameProvider) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frames = nil
	p.finish()
}

func (p *frameProvider) finish() {
	p.once.Do(func() { close(p.done) })
}
