package rooms

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oklog/ulid/v2"

	"github.com/tabuhana/bombers-server/internal/auth"
	"github.com/tabuhana/bombers-server/internal/httpx"
	"github.com/tabuhana/bombers-server/internal/logx"
)

const (
	createBodyLimit = 1 << 12 // 4 KiB - a create is two short strings.

	// How long an empty room survives. Long enough to ride out a reconnect or
	// the gap between creating a room and opening the socket; short enough that
	// abandoned lobbies don't accumulate.
	emptyGrace = 2 * time.Minute
	reapEvery  = 30 * time.Second

	// A member that hasn't been heard from within this window is dropped. The
	// client is expected to ping; coder/websocket's Ping does the round trip.
	pongWait   = 60 * time.Second
	pingPeriod = 25 * time.Second

	// Per-connection outbound queue. A member too slow to drain this is dropped
	// rather than allowed to stall the room - in a realtime game, stale frames
	// are worthless anyway.
	sendQueue = 64

	errRoomNotFound = "room_not_found"
	errNotAllowed   = "room_not_found" // deliberately identical: never leak existence
	errInvalidBody  = "invalid_body"
	errInvalidTo    = "invalid_to"
	errNotInRoom    = "not_in_room"
)

type Handler struct {
	pool   *pgxpool.Pool
	issuer *auth.Issuer
	hub    *Hub

	// nudge delivers a frame to the listed users. Injected from main as the notify
	// hub's fan-out so rooms never imports notify (the same seam messaging uses);
	// nil means nobody is listening, which is how tests build a handler.
	nudge func(userIDs []string, kind string, data any)

	// mintInvite writes the message that says "come to my room" into the DM thread
	// between the inviter and the invitee, once for every NEW invite. Injected from
	// main (messaging owns the write: the row, its seq, the kind and payload and the
	// frames to both people), so rooms never imports messaging - the seam nudge is.
	// An error means no message was written, and CreateInvite then voids the invite.
	// Nil means no messaging is wired, which is how tests and the console build a
	// handler; main always supplies one.
	mintInvite MintInviteMessage

	// The two questions this package asks the database, and the clock. Fields so a
	// test can answer them without Postgres or a real hour; NewHandler wires the
	// real ones.
	friends  func(ctx context.Context, a, b string) (bool, error)
	username func(ctx context.Context, userID string) string
	now      func() time.Time
}

// MintInviteMessage writes the DM-thread message for a new invite: the invite's id,
// the room and its name as it is now, from the inviter to the invitee. Plain types,
// like the notify fan-out, so the package that implements it need not be imported.
type MintInviteMessage func(ctx context.Context, inviteID, roomID, roomName, inviterID, inviteeID string) error

func NewHandler(pool *pgxpool.Pool, issuer *auth.Issuer, nudge func(userIDs []string, kind string, data any), mintInvite MintInviteMessage) *Handler {
	h := &Handler{pool: pool, issuer: issuer, hub: NewHub(), nudge: nudge, mintInvite: mintInvite, now: time.Now}
	h.friends = func(ctx context.Context, a, b string) (bool, error) { return areFriends(ctx, h.pool, a, b) }
	h.username = func(ctx context.Context, userID string) string { return usernameFor(ctx, h.pool, userID) }
	// An invite that expires is pushed to its invitee through the same helper every
	// other invite frame uses. It reads h.nudge when it fires, so a nil nudge stays
	// a quiet no-op.
	h.hub.onExpired = func(inv Invite) { h.pushInvite(inv.To, inv) }
	// A kick that voids an invite is told to both ends from one frame value, as an
	// answer is: the inviter's accepted invite and the kicked person's other
	// windows must not go on showing what is no longer true.
	h.hub.onVoided = func(inv Invite) { h.pushInviteTo([]string{inv.From, inv.To}, inv) }
	return h
}

// memberIdentity is who the socket belongs to, resolved once at join.
type memberIdentity struct {
	UserID   string
	Username string
}

// authFromToken verifies the access token that arrived on the WebSocket
// subprotocol. Same issuer, same rules as the HTTP middleware - the transport
// differs, the gate does not.
func (h *Handler) authFromToken(ctx context.Context, token string) (memberIdentity, error) {
	if token == "" {
		return memberIdentity{}, errors.New("missing token")
	}
	claims, err := h.issuer.ParseAccessToken(token)
	if err != nil {
		return memberIdentity{}, err
	}
	userID := claims.UserID
	if userID == "" {
		return memberIdentity{}, errors.New("token has no user")
	}
	return memberIdentity{UserID: userID, Username: h.username(ctx, userID)}, nil
}

// Sockets reports how many members are connected across every live room (the
// admin status surface).
func (h *Handler) Sockets() int { return h.hub.Sockets() }

// StartReaper runs the empty-room sweep until ctx is cancelled. main owns the
// lifetime; the hub itself stays passive.
func (h *Handler) StartReaper(ctx context.Context) {
	go func() {
		t := time.NewTicker(reapEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				if n := h.hub.Reap(now, emptyGrace); n > 0 {
					logx.Info("rooms: reaped %d empty room(s)", n)
				}
			}
		}
	}()
}

// LiveRooms reports how many rooms exist (for /health and the console).
func (h *Handler) LiveRooms() int { return h.hub.Count() }

type createRequest struct {
	// Optional. A room names itself if you don't, and the host can rename it
	// afterwards, so asking for one up front would be a prompt in the way of
	// the thing you actually wanted.
	Name string `json:"name"`
}

// roomResponse is a room as HTTP describes it: what creating one hands back, and
// what asking after one returns.
type roomResponse struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	HostID string `json:"host_id"`
}

// Create opens a room. The creator is its host; nobody is in it until a socket
// connects. Rooms are in-memory and ephemeral - restarting the server ends every
// one of them, which is the intended contract.
//
// No activity is named here. A room is a space first; the host points it at a
// game from inside it, over the socket.
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	authedID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	// An empty body is the ordinary case ("just make me a room"), so it must not
	// read as a malformed one.
	var req createRequest
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, createBodyLimit)).Decode(&req); err != nil && err != io.EOF {
			httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
			return
		}
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = RandomName()
	}
	if len(name) > MaxRoomNameLen {
		name = name[:MaxRoomNameLen]
	}

	id := ulid.Make().String()
	room := h.hub.Create(id, name, authedID, time.Now())
	httpx.WriteJSON(w, http.StatusCreated, roomResponse{
		ID:     room.ID,
		Name:   room.Name(),
		HostID: room.HostID,
	})
}

// Get answers whether a room is still open. (It once let a DM invite choose between
// a Join button and "Room closed"; an invite now carries its own state.) It asks
// nothing a join wouldn't: the same gate,
// and every refusal — no such room, an ended one, not the host's friend — is the
// same 404, so an id still can't be probed. Closed is final; a room never reopens.
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	authedID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	room, err := h.hub.Get(chi.URLParam(r, "roomID"))
	if err != nil || !h.allowed(r.Context(), room, authedID) {
		httpx.WriteError(w, http.StatusNotFound, errRoomNotFound)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, roomResponse{
		ID:     room.ID,
		Name:   room.Name(),
		HostID: room.HostID,
	})
}

// allowed is THE rule for reaching a room, shared by joining and asking after one,
// and the only place that decides it. You may reach a room if you are
//
//   - its host, or
//   - an accepted friend of the host (the rule every cross-user surface uses), or
//   - the holder of an ACCEPTED, unexpired invite to THIS room.
//
// The third is the security-relevant one. An invite is a narrow credential: it
// names one room, it lasts an hour, it dies with the room, the host opted in (an
// invite to a stranger exists only because the member-invites switch was on) and a
// member vouched for the holder. A pending, declined or expired invite admits
// nobody, and neither does an accepted invite to a different room (each room
// checks only its own). Switching member invites off later does not void an
// accepted invite.
//
// The invite is looked at first because it is in memory and the friendship is a
// database query; a failed friendship check must not shut out someone holding a
// valid invite. A failed check counts as no.
func (h *Handler) allowed(ctx context.Context, room *Room, userID string) bool {
	if room.HoldsInvite(userID, h.now()) {
		return true
	}
	return h.hostRelation(ctx, room, userID)
}

// hostRelation is the host's own side of the gate: the host, or an accepted friend
// of the host. It is a part of `allowed`, not a second gate - mayInvite asks it
// directly because, with member invites off, who may be INVITED is exactly who
// needs no invite to get in.
func (h *Handler) hostRelation(ctx context.Context, room *Room, userID string) bool {
	if room.HostID == userID {
		return true
	}
	friends, err := h.friends(ctx, room.HostID, userID)
	if err != nil {
		logx.Error("rooms: friendship check: %v", err)
		return false
	}
	return friends
}

// Join upgrades to a WebSocket and runs the member's session.
//
// AUTH over WebSocket: a browser/webview cannot set an Authorization header on
// a socket, and putting a token in the query string writes it into every access
// log. So the access token rides the subprotocol - `["bearer", "<token>"]` -
// which the WebSocket API does let a client set. The server picks "bearer" as
// the negotiated protocol and reads the token from the same header.
func (h *Handler) Join(w http.ResponseWriter, r *http.Request) {
	roomID := chi.URLParam(r, "roomID")
	if roomID == "" {
		httpx.WriteError(w, http.StatusNotFound, errRoomNotFound)
		return
	}

	token := bearerFromProtocols(r.Header.Get("Sec-WebSocket-Protocol"))
	claims, err := h.authFromToken(r.Context(), token)
	if err != nil {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	room, err := h.hub.Get(roomID)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, errRoomNotFound)
		return
	}

	// Anyone but the host or a friend of theirs gets the same opaque 404 as a
	// missing room, so a room id can't be probed.
	if !h.allowed(r.Context(), room, claims.UserID) {
		httpx.WriteError(w, http.StatusNotFound, errNotAllowed)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{"bearer"},
		// Same-origin checking is off because the desktop client's origin is a
		// Tauri/webview scheme, not this host. The bearer token above is the
		// actual gate, exactly as it is for every HTTP route.
		InsecureSkipVerify: true,
	})
	if err != nil {
		logx.Error("rooms: accept: %v", err)
		return
	}

	h.runMember(r.Context(), conn, room, claims)
}

// runMember owns one connection's lifetime: join, pump frames until it ends,
// then leave. Everything it does to the room goes through the hub, so the rules
// (rate limit, host transfer, presence) live in one testable place.
func (h *Handler) runMember(ctx context.Context, conn *websocket.Conn, room *Room, claims memberIdentity) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The socket must die whatever ends this function, and one of those endings
	// is now the SERVER's decision rather than the peer's: a kick, or the room
	// closing, unwinds from the inside while the client is still perfectly
	// happy. Without this it would sit there holding a connection to a room that
	// no longer exists.
	defer conn.CloseNow()

	out := make(chan []byte, sendQueue)
	sender := &wsSender{out: out, closing: make(chan struct{})}

	// Entering is where a person's other rooms are dealt with (see Hub.Enter): a
	// room they host ends, one they are a member of is left.
	if _, err := h.hub.Enter(room, claims.UserID, claims.Username, sender, time.Now()); err != nil {
		// Join's only failure is the room having closed.
		code := "room_closed"
		frame, _ := encodeControl(TypeError, map[string]any{"code": code})
		_ = conn.Write(ctx, websocket.MessageText, frame)
		_ = conn.Close(websocket.StatusPolicyViolation, code)
		return
	}
	defer func() {
		outcome := room.Leave(claims.UserID, sender, time.Now())
		if outcome.Empty {
			logx.Info("rooms: %s is now empty", room.ID)
		}
		if outcome.HostGone {
			// Not closed here on purpose: this fires for a dropped socket as
			// well as a deliberate exit, and a blip must not end everyone's
			// session. The reaper closes the room if they don't come back.
			logx.Info("rooms: %s lost its host", room.ID)
		}
	}()

	if welcome, err := welcomeFrame(room, claims.UserID); err == nil {
		sender.Send(welcome)
	}

	// Writer: drains the member's queue and keeps the connection warm.
	go func() {
		ticker := time.NewTicker(pingPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return

			// The room is ending this connection — a kick, or the room itself
			// closing. It queued the frame EXPLAINING why immediately before
			// asking us to stop, so stopping here would throw away the one
			// message that makes the disconnect make sense. Drain first, then go.
			case <-sender.closing:
				for {
					select {
					case frame := <-out:
						writeCtx, cancelWrite := context.WithTimeout(ctx, 5*time.Second)
						err := conn.Write(writeCtx, websocket.MessageText, frame)
						cancelWrite()
						if err != nil {
							cancel()
							return
						}
					default:
						// Everything queued is on the wire. NOW end it — the
						// reader unblocks on the cancelled context and its
						// deferred CloseNow shuts the socket. When the member
						// moved to another room (CloseFinal) the end is a proper
						// 1008 close with its reason first, so the client knows
						// not to reconnect.
						if reason := sender.finalReason(); reason != "" {
							_ = conn.Close(websocket.StatusPolicyViolation, reason)
						}
						cancel()
						return
					}
				}

			case frame, ok := <-out:
				if !ok {
					return
				}
				writeCtx, cancelWrite := context.WithTimeout(ctx, 10*time.Second)
				err := conn.Write(writeCtx, websocket.MessageText, frame)
				cancelWrite()
				if err != nil {
					cancel()
					return
				}
			case <-ticker.C:
				pingCtx, cancelPing := context.WithTimeout(ctx, pongWait)
				err := conn.Ping(pingCtx)
				cancelPing()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	// Reader: every inbound frame is relayed verbatim to the rest of the room.
	conn.SetReadLimit(maxFrameBytes)
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			var closeErr websocket.CloseError
			if !errors.As(err, &closeErr) && ctx.Err() == nil {
				logx.Info("rooms: read ended for %s: %v", claims.UserID, err)
			}
			cancel()
			return
		}

		h.handleFrame(room, claims.UserID, raw, sender)
	}
}

// handleFrame deals with one inbound frame: refuse it, answer it (a host request)
// or relay it. It is the reader loop's body, pulled out so the rules can be driven
// without a socket.
func (h *Handler) handleFrame(room *Room, userID string, raw []byte, sender Sender) {
	e, ok := decodeIncoming(raw)
	if !ok {
		// No usable type, so there is nothing to name and no ref to trust.
		sender.Send(mustControl(TypeError, map[string]any{"code": "invalid_frame"}))
		return
	}
	// A bad ref is refused before anything is acted on: a request run under a ref
	// the sender cannot match to its answer is worse than one not run at all.
	ref, ok := refOf(e)
	if !ok {
		sender.Send(refusal("invalid_ref", e, ""))
		return
	}
	// A `to` that is not a string is refused the same way, before anything is acted
	// on.
	to, ok := toOf(e)
	if !ok {
		sender.Send(refusal(errInvalidTo, e, ref))
		return
	}
	// `room:` is the server's namespace - a client claiming to be one would
	// let it forge presence.
	if strings.HasPrefix(e.Type, "room:") {
		sender.Send(refusal("reserved_type", e, ref))
		return
	}
	// `host:` is a request OF the room rather than a message THROUGH it.
	// Answered here and never relayed. It is never delivered to anyone, so a `to` on
	// one is a client bug and is refused, not silently ignored.
	if strings.HasPrefix(e.Type, CtlPrefix) {
		if to != "" {
			sender.Send(refusal(errInvalidTo, e, ref))
			return
		}
		h.control(room, userID, e, sender)
		return
	}
	if to == userID {
		sender.Send(refusal(errInvalidTo, e, ref))
		return
	}
	if to == "" {
		frame, err := stampFrom(e, userID)
		if err != nil {
			return
		}
		if !room.Relay(userID, frame, time.Now()) {
			sender.Send(refusal("rate_limited", e, ref))
		}
		return
	}
	frame, err := stampTo(e, userID, to)
	if err != nil {
		return
	}
	switch room.RelayTo(userID, to, frame, time.Now()) {
	case RelayRateLimited:
		sender.Send(refusal("rate_limited", e, ref))
	case RelayNotInRoom:
		sender.Send(refusal(errNotInRoom, e, ref))
	}
}

// welcomeFrame is everything a joiner needs to render the room immediately - what
// it's called, who's here, who hosts, which game it's pointed at, and whether
// members may invite their own friends (`member_invites`, so a joiner need not wait
// for a room:update to know). A late joiner asks the host for game STATE itself;
// the server has none to give.
func welcomeFrame(room *Room, you string) ([]byte, error) {
	return encodeControl(TypeWelcome, map[string]any{
		"room":           room.ID,
		"name":           room.Name(),
		"activity_id":    room.Activity(),
		"you":            you,
		"host":           room.Host(),
		"members":        room.Members(),
		"member_invites": room.MemberInvites(),
	})
}

// controlRequest is the payload of every `host:` frame - a small union, because
// five one-field requests do not deserve five types.
type controlRequest struct {
	Name       string `json:"name"`
	UserID     string `json:"user_id"`
	ActivityID string `json:"activity_id"`
	// Allow is a pointer so a body that leaves it out is told apart from one that
	// says false: a malformed `host:invites` must be refused, not read as "off".
	Allow *bool `json:"allow"`
}

// control answers one host request.
//
// Every host request gets exactly one answer: `room:ok` or `room:error`, both
// carrying the request's `type` and, when it gave one, its `ref`. A request that
// succeeded and said nothing used to look the same as one still in flight, so the
// sender could not tell "done" from "lost".
//
// Every refusal names its reason: unlike joining - where an opaque 404 stops a
// room id being probed - the sender is already inside the room, so there is
// nothing left to hide and a silent no-op would just look broken.
//
// On success the room's own `room:update` broadcast (rename, game, invites) goes
// out inside the Room method, so the requester sees the update and then the ok.
//
// Ending the room needs no special handling here. Room.Close() ends every
// member's connection including this one, so the host unwinds down the same
// graceful path as everybody else: last frames flushed, then the context
// cancelled, then the read below fails and runMember returns. Short-circuiting
// out of the read loop instead would race the host's own `room:closed` off the
// wire. The ok is sent BEFORE the close for the same reason: the drain flushes
// it ahead of `room:closed`, whereas one sent after would find the queue shut.
func (h *Handler) control(room *Room, userID string, e *envelope, sender Sender) {
	// handleFrame has already refused a bad ref; a frame that reaches here has a
	// valid one or none.
	ref, _ := refOf(e)

	var req controlRequest
	if len(e.Data) > 0 {
		if err := json.Unmarshal(e.Data, &req); err != nil {
			sender.Send(refusal(errInvalidBody, e, ref))
			return
		}
	}

	var err error
	switch e.Type {
	case CtlRename:
		err = room.SetName(userID, req.Name)
	case CtlGame:
		err = room.SetActivity(userID, req.ActivityID)
	case CtlKick:
		err = room.Kick(userID, req.UserID, h.now())
	case CtlInvites:
		if req.Allow == nil {
			sender.Send(refusal(errInvalidBody, e, ref))
			return
		}
		err = room.SetMemberInvites(userID, *req.Allow)
	case CtlEnd:
		// The one control that answers by ending the conversation. Host only,
		// same as the rest.
		if room.Host() != userID {
			sender.Send(refusal("not_host", e, ref))
			return
		}
		sender.Send(answer(e, ref))
		room.Close()
		h.hub.Remove(room.ID)
		logx.Info("rooms: %s ended by its host", room.ID)
		return
	default:
		err = errors.New("unknown control")
	}

	if err != nil {
		sender.Send(refusal(controlErrorCode(err), e, ref))
		return
	}
	sender.Send(answer(e, ref))
}

func controlErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrNotHost):
		return "not_host"
	case errors.Is(err, ErrRoomClosed):
		return "room_closed"
	default:
		return "refused"
	}
}

// wsSender adapts the outbound channel to the hub's Sender. A full queue means
// the peer isn't keeping up: the frame is DROPPED rather than blocking the
// broadcast - one slow member must never freeze the room.
type wsSender struct {
	out chan []byte
	// closing is shut to ask the writer to finish up. NOT the context: the room
	// sends `room:kicked` or `room:closed` and then immediately ends the
	// connection, so cancelling outright would discard the very frame that
	// explains the disconnect. See the writer's drain case.
	closing chan struct{}
	once    sync.Once

	// final is the reason of a CloseFinal, guarded by finalMu. When set at the end
	// of the drain the writer closes with 1008 and this reason instead of just
	// stopping.
	finalMu sync.Mutex
	final   string
}

// finalReason is the reason a CloseFinal recorded, or "" if there was none.
func (s *wsSender) finalReason() string {
	s.finalMu.Lock()
	defer s.finalMu.Unlock()
	return s.final
}

func (s *wsSender) Send(msg []byte) {
	select {
	case s.out <- msg:
	default:
	}
}

// Close ends this member's connection - what the room calls when they've been
// kicked or it has itself ended.
//
// It's a request, not an execution: the writer flushes what's queued and then
// cancels the context, which unwinds the reader and runs the deferred Leave. One
// teardown path either way, but the last words get out first.
func (s *wsSender) Close() {
	s.once.Do(func() { close(s.closing) })
}

// CloseFinal is Close with a 1008 close and a reason the client is told not to
// reconnect past. The reason is recorded BEFORE the drain is requested, so the
// writer, which reads it only once the queue is empty, always sees it; if Close
// already won and the drain has finished, it is too late and the plain close
// stands. Safe to call more than once: the first reason is kept.
func (s *wsSender) CloseFinal(reason string) {
	s.finalMu.Lock()
	if s.final == "" {
		s.final = reason
	}
	s.finalMu.Unlock()
	s.Close()
}

func mustControl(msgType string, data map[string]any) []byte {
	frame, err := encodeControl(msgType, data)
	if err != nil {
		return []byte(`{"t":"room:error","d":{"code":"internal"}}`)
	}
	return frame
}

// bearerFromProtocols pulls the token out of a `bearer, <token>` subprotocol
// header. Returns "" when the header isn't in that shape.
func bearerFromProtocols(header string) string {
	parts := strings.Split(header, ",")
	if len(parts) < 2 {
		return ""
	}
	if strings.TrimSpace(parts[0]) != "bearer" {
		return ""
	}
	return strings.TrimSpace(parts[1])
}
