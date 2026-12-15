// Package rooms is the realtime relay behind Bombers activities (games, lobbies).
//
// THE SERVER NEVER LEARNS A GAME'S RULES. It forwards opaque messages between
// the members of a room and tracks who is present — nothing else. Chess move
// validation, scores, turn order and win conditions all live in the clients,
// with one member designated HOST as the referee (see ACTIVITIES.md in the
// client repo). That is what lets a 3D lobby streaming position updates 30x a
// second and a turn-based board game share one implementation.
//
// Rooms are ephemeral and in-memory by design: nothing here is persisted, and a
// room that stays empty past the grace period is reaped. DMs persist forever;
// rooms persist nothing (PRODUCT.md).
package rooms

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/tabuhana/bombers-server/internal/logx"
)

// Room control messages the SERVER generates. Namespaced so an activity's own
// message types can never collide with them.
const (
	TypeWelcome = "room:welcome" // sent to the joiner: who's here, who hosts, what this room is
	TypeJoin    = "room:join"    // broadcast: someone arrived
	TypeLeave   = "room:leave"   // broadcast: someone left
	TypeUpdate  = "room:update"  // broadcast: the name, the game the lobby is set to play, or member_invites changed
	TypeKicked  = "room:kicked"  // sent to one member: the host removed you
	TypeMoved   = "room:moved"   // sent to one member: you entered another room, so you left this one
	// TypeReplaced is sent to one member's OLD connection: this room was opened again from another connection of yours
	TypeReplaced = "room:replaced" // {room}
	TypeClosed   = "room:closed"   // broadcast: the room has ended, for everyone
	// TypeError is sent to one member: a frame of theirs was refused. {code, type?, ref?}:
	// type is the refused frame's own `t` and ref is the one it carried, so the
	// sender can tell which request this answers. Only a frame that never parsed
	// (invalid_frame) and the join-time room_closed have neither.
	TypeError = "room:error"
	// TypeOK is sent to one member: their host request was done. {type, ref?} - the
	// other half of the answer room:error gives, so every host request gets exactly one.
	TypeOK = "room:ok"
)

// Requests a CLIENT may make of the room itself, as opposed to messages it wants
// relayed. A second reserved namespace, and the mirror of `room:`: the server
// answers these and never forwards them.
//
// They ride the socket rather than sitting on HTTP endpoints because they are
// ordered against the traffic around them — a rename and the chat line
// mentioning it must not overtake each other — and because the socket is already
// the room's identity. Every one of them is HOST-ONLY; anyone else gets
// `not_host` back.
const (
	CtlRename = "host:rename" // {name}        — retitle the room
	CtlKick   = "host:kick"   // {user_id}     — remove a member
	CtlGame   = "host:game"   // {activity_id} — set the game the lobby will play (sent on "Play as a group")
	CtlEnd    = "host:end"    // {}            — close the room for everyone
	// CtlInvites decides who may be invited here: {allow: true} lets any member
	// invite their own friends, strangers to the host included; {allow: false}
	// (the default) keeps invites to people the room would admit anyway.
	CtlInvites = "host:invites" // {allow}       — let members invite their own friends
)

// CtlPrefix marks a client→server control request. Frames carrying it are
// handled, never relayed.
const CtlPrefix = "host:"

var (
	ErrRoomNotFound = errors.New("room not found")
	ErrRoomClosed   = errors.New("room closed")
	ErrNotHost      = errors.New("not the host")
)

// Bounds on what a host may set. A room name is a label in a sidebar, and an
// activity id is a slug — both are short by nature, and neither is worth a
// validation framework.
const (
	MaxRoomNameLen   = 48
	MaxActivityIDLen = 64
)

// Rate limiting: a token bucket per member, sized for continuous position sync
// (a 3D activity at ~30Hz) with headroom, so only a broken or hostile client
// ever trips it. Tripping drops the message and tells the sender; it never
// closes the socket, because a brief burst shouldn't end a game.
const (
	rateBurst      = 120 // tokens a member may bank
	ratePerSecond  = 60  // refill rate
	rateWindowUnit = float64(time.Second)
)

// Sender is one member's outbound side. The WebSocket connection implements it;
// tests use a fake, which is what keeps every rule in this file testable without
// a network.
type Sender interface {
	// Send delivers one frame. It must not block indefinitely — the
	// implementation drops the frame if the peer is too slow (a stalled member
	// must never stall the room).
	Send(msg []byte)
	// Close ends this member's connection. The room calls it when the member no
	// longer belongs — kicked, or the room itself ended — so a dead room doesn't
	// leave sockets open waiting for clients to take the hint. Must be safe to
	// call more than once.
	Close()
	// CloseFinal ends this member's connection AND tells the client not to come
	// back: WebSocket status 1008 (policy violation) with `reason` (at most 123
	// bytes, the protocol's limit). The room calls it when the member has moved to
	// another room. A client that reconnects on an ordinary close would re-dial
	// this room, which would move it out of the new one, and so on for ever; the
	// desktop client treats 1008 as final and shows the reason. Like Close it
	// flushes what is queued first, and it must be safe to call more than once,
	// and together with Close.
	CloseFinal(reason string)
}

// Member is one participant's presence in a room.
type Member struct {
	UserID   string
	Username string
	conn     Sender

	tokens   float64
	lastFill time.Time
}

// allow reports whether this member may send another message now, consuming a
// token if so.
func (m *Member) allow(now time.Time) bool {
	if m.lastFill.IsZero() {
		m.lastFill = now
		m.tokens = rateBurst
	}
	elapsed := float64(now.Sub(m.lastFill)) / rateWindowUnit
	if elapsed > 0 {
		m.tokens += elapsed * ratePerSecond
		if m.tokens > rateBurst {
			m.tokens = rateBurst
		}
		m.lastFill = now
	}
	if m.tokens < 1 {
		return false
	}
	m.tokens--
	return true
}

// Room is one live space: some people, a name, a chat, and the game they've
// pointed themselves at.
//
// A room is NOT a game. It is created empty and the host chooses a game inside
// it — which is why ActivityID is mutable and may be blank. That separation is
// the whole point: you sit in a room with friends, and a game is something you
// then start together.
type Room struct {
	ID string
	// HostID is both the room's owner and the game's referee. It never
	// transfers: the host leaving ENDS the room (see Leave). A room is the
	// host's space, and a temporary space outliving the person who made it was
	// a worse answer than telling everyone it's over.
	HostID    string
	CreatedAt time.Time

	mu sync.Mutex
	// name is a throwaway label, generated at creation and changeable by the
	// host at any time. Held here rather than by the clients because a joiner
	// has to learn it from somewhere.
	name string
	// activityID is the game the lobby is set to play, put there by the host when
	// they press "Play as a group". Empty until then. The server holds the ID and
	// nothing else — it still has no idea what any game DOES.
	activityID string
	// memberInvites is the host's switch for who may be invited: off (the zero
	// value, and the default) means a member may invite only someone the room
	// would admit without an invite; on means any member may invite their own
	// friends. Turning it off stops NEW invites and nothing else - it evicts
	// nobody and does not void an invite already accepted (kick does that job).
	memberInvites bool
	closed        bool
	members       map[string]*Member
	// order preserves arrival order, so the roster reads the way the room
	// filled rather than however the map iterates.
	order []string
	// emptySince marks when the last member left; the reaper uses it. Zero while
	// anyone is present.
	emptySince time.Time
	// hostAway marks when the host's connection went away. Zero while they're
	// here. A blip must not end the room, so this starts a countdown the reaper
	// finishes rather than closing on the spot.
	hostAway time.Time
	// invites are the invitations TO this room, owned here and gone with it (see
	// invites.go). idx is the hub's locator for "what is waiting for this user";
	// it is shared and has its own lock, which may be taken while holding mu;
	// mu is never taken while holding it.
	invites map[string]*Invite
	idx     *inviteIndex
	// expired queues invites that became expired and whose invitee has not been told
	// yet; onExpired is what tells them. Both are guarded by mu, and the queue is
	// only ever emptied by flushExpired, outside the lock (see there).
	expired   []Invite
	onExpired func(Invite)
	// voided queues invites a kick turned to declined, with onVoided to tell the
	// two people involved. Same discipline as expired: queued under mu, drained by
	// flushExpired with no lock held.
	voided   []Invite
	onVoided func(Invite)
}

// MemberInfo is the wire-safe view of a member (presence lists, join/leave).
type MemberInfo struct {
	UserID   string `json:"user_id"`
	Username string `json:"username"`
}

// Members returns the current roster, in arrival order.
func (r *Room) Members() []MemberInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.membersLocked()
}

func (r *Room) membersLocked() []MemberInfo {
	out := make([]MemberInfo, 0, len(r.members))
	for _, id := range r.order {
		if m, ok := r.members[id]; ok {
			out = append(out, MemberInfo{UserID: m.UserID, Username: m.Username})
		}
	}
	return out
}

// Host returns the referee's user id.
func (r *Room) Host() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.HostID
}

// Name is the room's current label.
func (r *Room) Name() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.name
}

// Activity is the game this room is pointed at, or "" if the host hasn't
// chosen one.
func (r *Room) Activity() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activityID
}

// Closed reports whether the room has ended.
func (r *Room) Closed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// MemberInvites reports whether members may currently invite their own friends.
func (r *Room) MemberInvites() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.memberInvites
}

// updateLocked tells everyone the room's current descriptive state. It is the one
// builder of `room:update`, so a rename, a game change and the invites switch all
// carry the same keys: a client replaces what it knows with the frame and never
// has to guess which field a particular update left out. Caller holds the lock.
func (r *Room) updateLocked() {
	r.broadcastLocked(TypeUpdate, map[string]any{
		"name":           r.name,
		"activity_id":    r.activityID,
		"member_invites": r.memberInvites,
	}, "")
}

// SetMemberInvites switches whether any member may invite their own friends, and
// tells everyone over the ordinary `room:update`. Host only.
//
// Switching it OFF evicts nobody and does not touch an invite already accepted: it
// only stops new invites being made. Removing a person is what Kick is for.
func (r *Room) SetMemberInvites(byUserID string, allow bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRoomClosed
	}
	if byUserID != r.HostID {
		return ErrNotHost
	}
	r.memberInvites = allow
	r.updateLocked()
	return nil
}

// SetName retitles the room and tells everyone. Host only.
//
// An empty or over-long name is silently trimmed to something sane rather than
// refused: a rename is a label, and failing one is more disruptive than
// clamping it.
func (r *Room) SetName(byUserID, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("empty name")
	}
	if len(name) > MaxRoomNameLen {
		name = name[:MaxRoomNameLen]
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRoomClosed
	}
	if byUserID != r.HostID {
		return ErrNotHost
	}
	r.name = name
	r.updateLocked()
	return nil
}

// SetActivity sets the game the lobby will play (or clears it with ""). Host
// only. It is what `host:game` does, sent when the host presses "Play as a
// group" rather than while merely browsing.
//
// The server records the id and learns nothing else. Whether anyone actually
// HAS that game is a question the clients answer among themselves — this is
// what they answer it about.
func (r *Room) SetActivity(byUserID, activityID string) error {
	activityID = strings.TrimSpace(activityID)
	if len(activityID) > MaxActivityIDLen {
		return errors.New("activity id too long")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRoomClosed
	}
	if byUserID != r.HostID {
		return ErrNotHost
	}
	r.activityID = activityID
	r.updateLocked()
	return nil
}

// Kick removes a member at the host's request: the target is told why and
// disconnected, everyone else sees an ordinary departure.
//
// The host cannot kick themselves — that's `end`, and quietly treating one as
// the other would close a room somebody meant to stay in.
//
// A kick also VOIDS the target's invite to this room (see voidInvitesForLocked).
// For a stranger to the host that invite is the only thing that lets them in, so
// a kick that left it standing would remove them for a moment and let them walk
// straight back: a control that looks like it works. A FRIEND of the host is
// admitted by the friendship, not by an invite, so for them a kick still removes
// only for the moment. THAT ASYMMETRY IS DELIBERATE: a kick is not a ban, making
// it one is a different feature nobody has asked for, and voiding the invite is
// as far as this goes. Do not "fix" it.
//
// The target need not be in the room: someone absent who holds a pending or
// accepted invite is kicked too (their invite is voided, nothing is sent to a
// socket that is not there and the roster is left alone). Only a target who is
// neither here nor holds an invite is refused, because then there is nothing to do.
func (r *Room) Kick(byUserID, targetID string, now time.Time) error {
	defer r.flushExpired()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return ErrRoomClosed
	}
	if byUserID != r.HostID {
		r.mu.Unlock()
		return ErrNotHost
	}
	if targetID == r.HostID {
		r.mu.Unlock()
		return errors.New("the host cannot be kicked")
	}
	target, ok := r.members[targetID]
	if !ok {
		// Not here right now. That is only worth refusing when there is nothing to
		// do - and a kick revokes a credential as well as a connection, so someone
		// absent who holds a way back in (a pending or accepted invite) is exactly
		// who the host most needs to be able to remove. Void it and succeed. There
		// is no socket to tell, no roster entry to change (they are not in it) and
		// no room:kicked to send; the invite frame tells both ends.
		voided := r.voidInvitesForLocked(targetID, now)
		r.mu.Unlock()
		if voided == 0 {
			return errors.New("not in this room")
		}
		return nil
	}

	// Tell them first — after removal they're no longer a broadcast target.
	if frame, err := encodeControl(TypeKicked, map[string]any{"room": r.ID}); err == nil {
		target.conn.Send(frame)
	}
	r.removeLocked(targetID)
	r.voidInvitesForLocked(targetID, now)
	r.broadcastLocked(TypeLeave, map[string]any{"member": MemberInfo{UserID: targetID}}, "")
	r.mu.Unlock()

	target.conn.Close()
	return nil
}

// moveOut takes a connected member out of this room because they entered
// another (see Hub.Enter): they are told `room:moved` {room, to}, removed from the
// roster, everyone else sees the ordinary `room:leave`, and their socket is
// closed with 1008 so the client does not reconnect here.
//
// It has Kick's shape and is not a kick: leaving is the person's own choice, so
// their invites to this room are NOT voided. A member who is not connected here
// is a no-op.
func (r *Room) moveOut(userID, toRoomID string, now time.Time) {
	r.mu.Lock()
	target, ok := r.members[userID]
	if !ok {
		r.mu.Unlock()
		return
	}
	// Tell them first — after removal they're no longer a broadcast target.
	if frame, err := encodeControl(TypeMoved, map[string]any{"room": r.ID, "to": toRoomID}); err == nil {
		target.conn.Send(frame)
	}
	r.removeLocked(userID)
	r.broadcastLocked(TypeLeave, map[string]any{
		"member": MemberInfo{UserID: userID},
		"host":   r.HostID,
	}, "")
	if len(r.members) == 0 {
		r.emptySince = now
	}
	r.mu.Unlock()

	target.conn.CloseFinal("You joined another room.")
}

// Close ends the room for everyone: each member is told and disconnected. Safe
// to call twice — the second time does nothing.
func (r *Room) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	// A pending invite to a room that has ended must never read as pending.
	r.disposeInvitesLocked()
	r.broadcastLocked(TypeClosed, map[string]any{"room": r.ID}, "")
	conns := make([]Sender, 0, len(r.members))
	for _, m := range r.members {
		conns = append(conns, m.conn)
	}
	r.members = map[string]*Member{}
	r.order = nil
	r.mu.Unlock()

	// Tell each pending invitee their invite died with the room. Outside the lock,
	// and before the sockets are closed: closing one can run arbitrary teardown, and
	// the news that an invite is gone should not wait behind it.
	r.flushExpired()

	// Outside the lock: closing a connection can run arbitrary teardown, and
	// holding the room's lock through it would let one slow socket freeze
	// everything else.
	for _, c := range conns {
		c.Close()
	}
}

// Join adds (or REPLACES) a member's connection and announces them. Replacing is
// deliberate: a reconnect from the same account takes over its slot instead of
// creating a ghost, which is what makes a flaky connection survivable.
//
// The connection that was replaced is told `room:replaced` {room} and then closed
// with 1008 (CloseFinal), so it ends instead of lingering until its socket dies by
// itself. 1008 and not a plain close because the desktop client reconnects on any
// close but that one: two devices of one account in this room would otherwise take
// it from each other for ever. The same connection joining twice closes nothing.
func (r *Room) Join(userID, username string, conn Sender) (*Member, error) {
	r.mu.Lock()

	if r.closed {
		r.mu.Unlock()
		return nil, ErrRoomClosed
	}

	existing, rejoining := r.members[userID]

	m := &Member{UserID: userID, Username: username, conn: conn}
	if rejoining {
		// Keep their place in the order; just swap the connection.
		m.tokens = existing.tokens
		m.lastFill = existing.lastFill
	} else {
		r.order = append(r.order, userID)
	}
	r.members[userID] = m
	r.emptySince = time.Time{}

	// The host coming back cancels the countdown their disconnect started.
	if userID == r.HostID {
		r.hostAway = time.Time{}
	}

	if !rejoining {
		r.broadcastLocked(TypeJoin, map[string]any{
			"member": MemberInfo{UserID: userID, Username: username},
			"host":   r.HostID,
		}, userID)
	}

	// Tell the replaced connection why, while the lock is held (Send never
	// blocks); close it after the lock is released, as Kick does.
	replaced := rejoining && existing.conn != conn
	if replaced {
		if frame, err := encodeControl(TypeReplaced, map[string]any{"room": r.ID}); err == nil {
			existing.conn.Send(frame)
		}
	}
	r.mu.Unlock()

	if replaced {
		existing.conn.CloseFinal("You opened this room somewhere else.")
	}
	return m, nil
}

// LeaveOutcome is what a departure did to the room.
type LeaveOutcome struct {
	// Empty is true when nobody is left in the room.
	Empty bool
	// HostGone is true when the person who left was the host. The room is NOT
	// closed here: this may be a dropped connection rather than a decision, and
	// a laptop lid must not end everyone's evening. The reaper closes the room
	// if they don't come back — an explicit End() is what closes it at once.
	HostGone bool
}

// Leave removes a member and announces the departure, but only when `conn` is the
// connection the room holds for them.
//
// It takes the connection because a person can have more than one: a rejoin
// replaces the connection (see Join), and the replaced one's socket ends later.
// Removing by id alone would let that late end remove the person who is now
// connected on the new socket, announce them gone, and start a host's countdown.
// A connection that is not the member's current one (replaced, or never a member)
// changes nothing: no removal, no broadcast, no hostAway, no emptySince.
//
// The host seat never moves. A room belongs to whoever opened it, and a
// temporary space that outlives its owner — quietly re-homed to whoever
// happened to be standing there longest — was a worse answer than ending it.
func (r *Room) Leave(userID string, conn Sender, now time.Time) LeaveOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()

	if m, ok := r.members[userID]; !ok || m.conn != conn {
		return LeaveOutcome{Empty: len(r.members) == 0}
	}
	r.removeLocked(userID)

	if userID == r.HostID {
		r.hostAway = now
	}

	r.broadcastLocked(TypeLeave, map[string]any{
		"member": MemberInfo{UserID: userID},
		"host":   r.HostID,
	}, "")

	if len(r.members) == 0 {
		r.emptySince = now
	}
	return LeaveOutcome{Empty: len(r.members) == 0, HostGone: userID == r.HostID}
}

// removeLocked drops a member from the roster and the arrival order. Caller
// holds the lock.
func (r *Room) removeLocked(userID string) {
	delete(r.members, userID)
	for i, id := range r.order {
		if id == userID {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
}

// Relay forwards one member's opaque message to everyone else. The payload is
// never inspected — `raw` is the frame the sender wrote, re-emitted with a
// `from` stamp by the caller. Returns false when the sender is over its rate
// budget (the caller tells them; the message is dropped, not queued).
func (r *Room) Relay(fromUserID string, frame []byte, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	m, ok := r.members[fromUserID]
	if !ok {
		return false
	}
	if !m.allow(now) {
		return false
	}
	for id, other := range r.members {
		if id == fromUserID {
			continue
		}
		other.conn.Send(frame)
	}
	return true
}

// RelayResult is what RelayTo did with a private frame.
type RelayResult int

const (
	// RelayOK: the frame was delivered to its one recipient.
	RelayOK RelayResult = iota
	// RelayRateLimited: the sender is over budget (or is not in the room).
	RelayRateLimited
	// RelayNotInRoom: the addressee is not connected to this room right now.
	RelayNotInRoom
)

// RelayTo delivers one member's frame to exactly one other member and to nobody
// else, never the sender. The frame is built by the caller (stampTo).
//
// A sender who is not in the room gets RelayRateLimited, which is what Relay's
// false means to its caller today. The rate token is spent BEFORE the addressee is
// looked up, on purpose: a refused private frame still costs budget, so nobody can
// flood the server with refusals for free. Only connected members can receive;
// r.members holds exactly those.
func (r *Room) RelayTo(fromUserID, toUserID string, frame []byte, now time.Time) RelayResult {
	r.mu.Lock()
	defer r.mu.Unlock()

	m, ok := r.members[fromUserID]
	if !ok {
		return RelayRateLimited
	}
	if !m.allow(now) {
		return RelayRateLimited
	}
	target, ok := r.members[toUserID]
	if !ok {
		return RelayNotInRoom
	}
	target.conn.Send(frame)
	return RelayOK
}

// SendTo delivers a frame to one member (control messages, errors).
func (r *Room) SendTo(userID string, frame []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.members[userID]; ok {
		m.conn.Send(frame)
	}
}

// broadcastLocked emits a server control message to every member except
// `exceptUserID` (pass "" for everyone). Caller holds the lock.
func (r *Room) broadcastLocked(msgType string, data map[string]any, exceptUserID string) {
	frame, err := encodeControl(msgType, data)
	if err != nil {
		return // a control message we can't encode is a bug, never a room failure
	}
	for id, m := range r.members {
		if id == exceptUserID {
			continue
		}
		m.conn.Send(frame)
	}
}

// Hub owns every live room on this server.
type Hub struct {
	mu    sync.Mutex
	rooms map[string]*Room
	// invites locates the invites waiting on each user. A separate structure with
	// its own lock, deliberately: GET /invites must not queue behind the hub lock
	// that every room create, lookup and reap takes.
	invites *inviteIndex
	// onExpired tells an invitee their invite expired. Set once, by the Handler,
	// before any room exists (Create copies it into each room); nil means nobody is
	// told, which is how a hub built on its own in a test behaves.
	onExpired func(Invite)
	// onVoided tells the inviter and invitee that a kick voided an invite. Set the
	// same way.
	onVoided func(Invite)
	// attached is each person's rooms: the ones they created, and the one their
	// socket last entered (userID -> set of room ids). It is what makes "a person
	// is in one room" a lookup instead of a scan of every room. Set at Create and
	// at Enter, guarded by mu, and pruned by Reap of any room that is gone, so it
	// stays bounded without bookkeeping on every room's exit path. A room id in it
	// may be stale (the room ended); Enter checks the id against rooms.
	attached map[string]map[string]struct{}
	// enterMu serializes Enter, and is held by nothing else. Two sockets of one
	// account racing into two different rooms must not both win: without it each
	// would read the other's room as not yet theirs.
	enterMu sync.Mutex
}

func NewHub() *Hub {
	return &Hub{rooms: map[string]*Room{}, invites: newInviteIndex(), attached: map[string]map[string]struct{}{}}
}

// attachLocked records that userID is attached to roomID. Caller holds mu.
func (h *Hub) attachLocked(userID, roomID string) {
	set, ok := h.attached[userID]
	if !ok {
		set = map[string]struct{}{}
		h.attached[userID] = set
	}
	set[roomID] = struct{}{}
}

// Enter is how a person's socket comes into a room, and it enforces that a person
// belongs to at most one: before joining `room`, every OTHER live room they are
// attached to is dealt with.
//
//   - A room they HOST is ENDED, exactly as `host:end` does it (Close, then
//     Remove), whether or not their socket is connected to it right now: a host
//     away inside the grace period still hosts it, and leaving it standing with
//     nobody able to run it would be the ghost this rule exists to prevent.
//   - A room they are a connected MEMBER of is LEFT: they are sent `room:moved`,
//     removed from the roster, the others see an ordinary `room:leave`, and the
//     old socket is closed with 1008 so a client does not reconnect into it.
//   - A room they were in whose socket has already dropped needs nothing.
//
// `room` itself is never touched, so rejoining the same room is the ordinary
// replace-the-connection path. Creating a room moves nobody; the move happens
// here, when the socket enters.
//
// Enter is serialized (enterMu) for its whole length. If the Join at the end then
// fails (the room closed in the instant between the caller's Get and here) the
// person HAS still left their old room. That is correct: they chose to go.
//
// No hub lock is held while a room is closed, written to or joined: it takes mu
// only to read and rewrite the index, as Reap does.
func (h *Hub) Enter(room *Room, userID, username string, conn Sender, now time.Time) (*Member, error) {
	h.enterMu.Lock()
	defer h.enterMu.Unlock()

	h.mu.Lock()
	var leaving []*Room
	for id := range h.attached[userID] {
		if id == room.ID {
			continue
		}
		if r, ok := h.rooms[id]; ok {
			leaving = append(leaving, r)
		}
	}
	h.attached[userID] = map[string]struct{}{room.ID: {}}
	h.mu.Unlock()

	for _, r := range leaving {
		if r.Host() == userID {
			r.Close()
			h.Remove(r.ID)
			logx.Info("rooms: %s ended: its host %s entered room %s", r.ID, userID, room.ID)
			continue
		}
		r.moveOut(userID, room.ID, now)
	}
	return room.Join(userID, username, conn)
}

// Create registers a new room hosted by `hostID`. The host doesn't join until
// they open a socket — creating is an HTTP call, joining is the WebSocket.
//
// No activity: a room starts as a space, and the host points it at a game later
// (or never — a room with nothing but a conversation in it is a legitimate room).
func (h *Hub) Create(id, name, hostID string, now time.Time) *Room {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := &Room{
		ID:         id,
		HostID:     hostID,
		CreatedAt:  now,
		name:       name,
		members:    map[string]*Member{},
		emptySince: now, // nobody has connected yet; the reaper's grace covers it
		idx:        h.invites,
		onExpired:  h.onExpired,
		onVoided:   h.onVoided,
	}
	h.rooms[id] = r
	h.attachLocked(hostID, id)
	return r
}

// Remove drops a room from the hub. Used when a room ends on purpose, so a
// closed room stops being reachable immediately instead of lingering until the
// next sweep.
func (h *Hub) Remove(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.rooms, id)
}

// Get returns a live room by id. A closed room is gone as far as anyone asking
// is concerned — rejoining one would be joining a room that ended.
func (h *Hub) Get(id string) (*Room, error) {
	h.mu.Lock()
	r, ok := h.rooms[id]
	h.mu.Unlock()
	if !ok {
		return nil, ErrRoomNotFound
	}
	if r.Closed() {
		return nil, ErrRoomNotFound
	}
	return r, nil
}

// Reap ends rooms that have run out of reasons to exist, and returns how many.
//
// Two reasons, both on the same grace period, and the grace is the whole point —
// a connection that blips must be able to come back to the same room:
//
//   - EMPTY past the grace. Also covers the gap between the HTTP create and the
//     host's socket opening.
//   - HOST GONE past the grace. The host leaving ends the room, but a dropped
//     socket isn't a decision — this is where a host who never comes back
//     finally becomes one. Everyone still sitting there is told.
func (h *Hub) Reap(now time.Time, grace time.Duration) int {
	h.mu.Lock()
	var ending []*Room
	for id, r := range h.rooms {
		r.mu.Lock()
		empty := len(r.members) == 0 && !r.emptySince.IsZero() && now.Sub(r.emptySince) > grace
		hostGone := !r.hostAway.IsZero() && now.Sub(r.hostAway) > grace
		r.mu.Unlock()
		if empty || hostGone {
			delete(h.rooms, id)
			ending = append(ending, r)
		}
	}
	// Prune the per-person index of every room that is gone (this sweep's and any
	// ended another way), dropping people left with none.
	for userID, set := range h.attached {
		for id := range set {
			if _, ok := h.rooms[id]; !ok {
				delete(set, id)
			}
		}
		if len(set) == 0 {
			delete(h.attached, userID)
		}
	}
	h.mu.Unlock()

	// Closing broadcasts and shuts sockets, so it happens outside the hub lock —
	// otherwise one unresponsive member would block every other room's sweep.
	for _, r := range ending {
		r.Close()
	}
	// Invites that have run out their hour stop being findable. Done here because
	// this is the one sweep the hub already has. Each is settled first, so one that
	// nobody read since it lapsed is announced to its invitee BEFORE it is
	// forgotten; the index is dropped last, and only of what was settled. No lock is
	// held across the rooms: `lapsed` and `drop` each take the index lock alone.
	lapsed := h.invites.lapsed(now)
	for _, ref := range lapsed {
		ref.room.lapse(ref.id, now)
	}
	h.invites.drop(lapsed)
	return len(ending)
}

// Sockets reports how many members are connected across every live room (the
// admin status surface). The rooms are copied out under the hub's lock and each
// is asked under its own, so the two locks are never held together.
func (h *Hub) Sockets() int {
	h.mu.Lock()
	live := make([]*Room, 0, len(h.rooms))
	for _, r := range h.rooms {
		live = append(live, r)
	}
	h.mu.Unlock()

	n := 0
	for _, r := range live {
		r.mu.Lock()
		if !r.closed {
			n += len(r.members)
		}
		r.mu.Unlock()
	}
	return n
}

// Count reports how many rooms are live (status/console surface).
func (h *Hub) Count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.rooms)
}
