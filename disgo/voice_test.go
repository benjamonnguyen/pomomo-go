package disgo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
	"github.com/disgoorg/snowflake/v2"
)

func TestFrameProvider(t *testing.T) {
	p := newFrameProvider([][]byte{{1}, {2}})
	for _, want := range []byte{1, 2} {
		f, err := p.ProvideOpusFrame()
		if err != nil || len(f) != 1 || f[0] != want {
			t.Fatalf("got %v, %v; want [%d]", f, err, want)
		}
	}
	select {
	case <-p.done:
		t.Fatal("done before frames exhausted")
	default:
	}
	if f, err := p.ProvideOpusFrame(); f != nil || !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v, %v", f, err)
	}
	<-p.done
	p.Close() // idempotent
}

func TestAdapterUpdateVoiceStateAndMove(t *testing.T) {
	m, reqs := newTestMessenger(t)
	a := NewAdapter(m.rest, cache.New(), nil)

	if err := a.UpdateVoiceState("555", "666", false, true); err != nil {
		t.Fatal(err)
	}
	if err := a.MoveMember("555", "666", "777"); err != nil {
		t.Fatal(err)
	}
	got := reqs()
	if len(got) != 2 {
		t.Fatalf("unexpected requests: %+v", got)
	}
	for _, r := range got {
		if r.Method != http.MethodPatch || !strings.HasSuffix(r.Path, "/guilds/555/members/666") {
			t.Fatalf("unexpected request: %+v", r)
		}
	}
	// mute=false must be sent explicitly to unmute
	if v, ok := got[0].Body["mute"]; !ok || v != false || got[0].Body["deaf"] != true {
		t.Errorf("unexpected voice state body: %v", got[0].Body)
	}
	if got[1].Body["channel_id"] != "777" || len(got[1].Body) != 1 {
		t.Errorf("unexpected move body: %v", got[1].Body)
	}
	if err := a.UpdateVoiceState("", "666", true, true); err == nil {
		t.Error("expected error for empty guild id")
	}
}

func TestAdapterGetVoiceState(t *testing.T) {
	caches := cache.New(cache.WithCaches(cache.FlagGuilds, cache.FlagVoiceStates))
	cid := snowflake.ID(777)
	caches.AddVoiceState(discord.VoiceState{GuildID: 555, UserID: 666, ChannelID: &cid, GuildMute: true})
	a := NewAdapter(nil, caches, nil)

	if _, err := a.GetVoiceState("555", "666"); !errors.Is(err, ErrGuildNotLoaded) {
		t.Errorf("guild not loaded yet shouldn't report member as out of voice, got %v", err)
	}
	caches.AddGuild(discord.CacheGuild{Guild: discord.Guild{ID: 555}})

	vs, err := a.GetVoiceState("555", "666")
	if err != nil {
		t.Fatal(err)
	}
	if vs.ChannelID != "777" || !vs.Mute || vs.Deaf {
		t.Errorf("unexpected voice state: %+v", vs)
	}
	if _, err := a.GetVoiceState("555", "999"); !errors.Is(err, ErrVoiceStateNotFound) {
		t.Error("expected error for user not in voice")
	}
}

// fakes for SendOpusAudio

type fakeGateway struct {
	voice.Gateway
	status voice.Status
}

func (g *fakeGateway) Status() voice.Status { return g.status }

type fakeConn struct {
	voice.Conn
	mu        sync.Mutex
	channelID *snowflake.ID
	gateway   *fakeGateway
	dave      godave.Session
	openErr   error
	opens     int
	closes    int
	sent      [][]byte
	onRemove  func()
}

func (c *fakeConn) ChannelID() *snowflake.ID { c.mu.Lock(); defer c.mu.Unlock(); return c.channelID }
func (c *fakeConn) Gateway() voice.Gateway   { return c.gateway }
func (c *fakeConn) DAVE() godave.Session     { return c.dave }

func (c *fakeConn) Open(_ context.Context, channelID snowflake.ID, _, _ bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.opens++
	if c.openErr != nil {
		return c.openErr
	}
	c.channelID = &channelID
	c.gateway.status = voice.StatusReady
	return nil
}

func (c *fakeConn) Close(context.Context) {
	c.mu.Lock()
	c.closes++
	c.mu.Unlock()
	c.onRemove()
}

// SetOpusFrameProvider drains the provider like voice's audio sender, gated on DAVE readiness.
func (c *fakeConn) SetOpusFrameProvider(p voice.OpusFrameProvider) {
	go func() {
		for {
			if !c.dave.Ready() {
				time.Sleep(time.Millisecond)
				continue
			}
			f, err := p.ProvideOpusFrame()
			if err != nil {
				return
			}
			c.mu.Lock()
			c.sent = append(c.sent, f)
			c.mu.Unlock()
		}
	}()
}

type notReadyDave struct{ godave.Session }

func (notReadyDave) Ready() bool { return false }

type fakeManager struct {
	voice.Manager
	mu      sync.Mutex
	conns   map[snowflake.ID]*fakeConn
	created int
	newConn func() *fakeConn
}

func (m *fakeManager) GetConn(gid snowflake.ID) voice.Conn {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.conns[gid]; ok {
		return c
	}
	return nil
}

func (m *fakeManager) CreateConn(gid snowflake.ID) voice.Conn {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.newConn()
	c.onRemove = func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.conns, gid)
	}
	m.conns[gid] = c
	m.created++
	return c
}

func newFakeManager(dave godave.Session, openErr error) *fakeManager {
	return &fakeManager{
		conns: make(map[snowflake.ID]*fakeConn),
		newConn: func() *fakeConn {
			return &fakeConn{gateway: &fakeGateway{}, dave: dave, openErr: openErr}
		},
	}
}

func noopDave() godave.Session {
	return godave.NewNoopSession(slog.New(slog.DiscardHandler), "1", godave.Callbacks(nil))
}

func TestSendOpusAudioReusesConn(t *testing.T) {
	vm := newFakeManager(noopDave(), nil)
	a := NewAdapter(nil, nil, vm)
	ctx := context.Background()
	packets := [][]byte{{1}, {2}, {3}}

	if err := a.SendOpusAudio(ctx, packets, "555", "777"); err != nil {
		t.Fatal(err)
	}
	if err := a.SendOpusAudio(ctx, packets, "555", "777"); err != nil {
		t.Fatal(err)
	}
	if vm.created != 1 {
		t.Fatalf("expected conn reuse, created %d", vm.created)
	}
	conn := vm.conns[555]
	conn.mu.Lock()
	// lead-in silence only on the fresh conn
	leadIn := int(leadInSilence / (voice.OpusFrameSizeMs * time.Millisecond))
	if len(conn.sent) != leadIn+6 {
		t.Errorf("expected %d frames sent, got %d", leadIn+6, len(conn.sent))
	}
	for i, f := range conn.sent {
		silent := bytes.Equal(f, voice.SilenceAudioFrame)
		if silent != (i < leadIn) {
			t.Fatalf("frame %d: silent=%t, want lead-in silence only before the first alert", i, silent)
		}
	}
	conn.mu.Unlock()

	// different channel → reconnect
	if err := a.SendOpusAudio(ctx, packets, "555", "888"); err != nil {
		t.Fatal(err)
	}
	if vm.created != 2 || conn.closes != 1 {
		t.Errorf("expected reconnect to new channel: created=%d closes=%d", vm.created, conn.closes)
	}

	// dropped gateway → reconnect
	vm.conns[555].gateway.status = voice.StatusDisconnected
	if err := a.SendOpusAudio(ctx, packets, "555", "888"); err != nil {
		t.Fatal(err)
	}
	if vm.created != 3 {
		t.Errorf("expected reconnect after gateway drop: created=%d", vm.created)
	}

	if err := a.CloseVoice(ctx, "555"); err != nil {
		t.Fatal(err)
	}
	if vm.GetConn(555) != nil {
		t.Error("expected conn removed after CloseVoice")
	}
}

func TestSendOpusAudioOpenFailure(t *testing.T) {
	vm := newFakeManager(noopDave(), errors.New("no voice server"))
	a := NewAdapter(nil, nil, vm)
	if err := a.SendOpusAudio(context.Background(), [][]byte{{1}}, "555", "777"); err == nil {
		t.Fatal("expected open error")
	}
	if vm.GetConn(555) != nil {
		t.Error("failed conn should be closed and removed")
	}
}

func TestSendOpusAudioCtxCancelWhileDaveNotReady(t *testing.T) {
	vm := newFakeManager(notReadyDave{}, nil)
	a := NewAdapter(nil, nil, vm)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := a.SendOpusAudio(ctx, [][]byte{{1}}, "555", "777")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected ctx deadline while DAVE not ready, got %v", err)
	}
}

// recordingDave is never ready by itself, like a libdave session before its first epoch.
type recordingDave struct {
	godave.Session
	executed []uint16
}

func (d *recordingDave) Ready() bool                            { return false }
func (d *recordingDave) OnSelectProtocolAck(uint16)             {}
func (d *recordingDave) OnDavePrepareTransition(uint16, uint16) {}
func (d *recordingDave) OnDaveExecuteTransition(id uint16)      { d.executed = append(d.executed, id) }

func TestDaveSessionReady(t *testing.T) {
	inner := &recordingDave{}
	s := DaveSessionCreateFunc(func(*slog.Logger, godave.UserID, godave.Callbacks) godave.Session {
		return inner
	})(slog.New(slog.DiscardHandler), "1", godave.Callbacks(nil))

	// no E2EE on the channel: the session's own Ready would stay false forever
	s.OnSelectProtocolAck(0)
	if !s.Ready() {
		t.Fatal("want ready on protocol version 0")
	}
	if v := daveProtocolVersion(s); v != 0 {
		t.Fatalf("got protocol version %d, want 0", v)
	}

	// E2EE negotiated but no epoch yet: hold frames
	s.OnSelectProtocolAck(1)
	if s.Ready() {
		t.Fatal("want not ready during handshake")
	}

	// downgrade applies on execute, not prepare
	s.OnDavePrepareTransition(7, 0)
	if s.Ready() {
		t.Fatal("want not ready before the downgrade executes")
	}
	s.OnDaveExecuteTransition(7)
	if !s.Ready() || daveProtocolVersion(s) != 0 {
		t.Fatal("want passthrough after the downgrade executes")
	}
	if len(inner.executed) != 1 || inner.executed[0] != 7 {
		t.Fatalf("execute not forwarded: %v", inner.executed)
	}
	if v := daveProtocolVersion(noopDave()); v != -1 {
		t.Fatalf("got protocol version %d for noop session, want -1", v)
	}
}

func TestAdapterUpdateVoiceStateSkipsUnchanged(t *testing.T) {
	m, reqs := newTestMessenger(t)
	caches := cache.New(cache.WithCaches(cache.FlagVoiceStates))
	cid := snowflake.ID(777)
	caches.AddVoiceState(discord.VoiceState{GuildID: 555, UserID: 666, ChannelID: &cid, GuildMute: true})
	a := NewAdapter(m.rest, caches, nil)

	// already muted and not deafened - nothing to send
	if err := a.UpdateVoiceState("555", "666", true, false); err != nil {
		t.Fatal(err)
	}
	if got := reqs(); len(got) != 0 {
		t.Fatalf("expected no requests, got %+v", got)
	}
	// only deaf changed
	if err := a.UpdateVoiceState("555", "666", true, true); err != nil {
		t.Fatal(err)
	}
	got := reqs()
	if len(got) != 1 {
		t.Fatalf("unexpected requests: %+v", got)
	}
	if _, ok := got[0].Body["mute"]; ok || got[0].Body["deaf"] != true {
		t.Errorf("expected only deaf in body: %v", got[0].Body)
	}
}

func TestChannelPermissions(t *testing.T) {
	const gid, botID, roleID = snowflake.ID(555), snowflake.ID(666), snowflake.ID(888)
	member := discord.Member{User: discord.User{ID: botID}, GuildID: gid, RoleIDs: []snowflake.ID{roleID}}
	roles := []discord.Role{
		{ID: gid, Permissions: discord.PermissionViewChannel},
		{ID: roleID, Permissions: discord.PermissionMuteMembers | discord.PermissionDeafenMembers},
	}
	channel := func(t *testing.T, overwrites string) discord.GuildChannel {
		t.Helper()
		var u discord.UnmarshalChannel
		if err := json.Unmarshal([]byte(`{"id":"777","type":2,"guild_id":"555","permission_overwrites":`+overwrites+`}`), &u); err != nil {
			t.Fatal(err)
		}
		return u.Channel.(discord.GuildChannel)
	}

	perms := channelPermissions(channel(t, `[]`), member, roles)
	if !perms.Has(discord.PermissionMuteMembers) || !perms.Has(discord.PermissionDeafenMembers) {
		t.Errorf("expected role permissions, got %v", perms)
	}

	// the voice channel denies Deafen Members to the bot's role
	perms = channelPermissions(channel(t, `[{"id":"888","type":0,"allow":"0","deny":"8388608"}]`), member, roles)
	if !perms.Has(discord.PermissionMuteMembers) || perms.Has(discord.PermissionDeafenMembers) {
		t.Errorf("expected deafen denied by overwrite, got %v", perms)
	}

	perms = channelPermissions(channel(t, `[]`), discord.Member{User: discord.User{ID: botID}, GuildID: gid}, roles)
	if perms.Has(discord.PermissionMuteMembers) || perms.Has(discord.PermissionDeafenMembers) {
		t.Errorf("expected no shush permissions without the role, got %v", perms)
	}
}
