package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestPongForAnswersAPingWithItsOwnData(t *testing.T) {
	out, ok := pongFor([]byte(`{"t":"ping","d":{"n":7}}`))
	if !ok {
		t.Fatal("a ping got no answer")
	}
	if string(out) != `{"t":"pong","d":{"n":7}}` {
		t.Fatalf("got %s", out)
	}
}

func TestPongForAnswersAPingWithNoData(t *testing.T) {
	out, ok := pongFor([]byte(`{"t":"ping"}`))
	if !ok {
		t.Fatal("a bare ping got no answer")
	}
	if string(out) != `{"t":"pong"}` {
		t.Fatalf("got %s", out)
	}
}

func TestPongForIgnoresEverythingElse(t *testing.T) {
	for _, msg := range []string{
		``,
		`not json`,
		`{"t":"pong"}`,
		`{"t":"hello"}`,
		`{"t":"PING"}`,
		`{"d":{"n":1}}`,
		`["ping"]`,
	} {
		if out, ok := pongFor([]byte(msg)); ok {
			t.Errorf("%q was answered with %s", msg, out)
		}
	}
}

// The whole trip over a real socket: the reader hears the ping, the one writer
// sends the pong, and something that is not a ping neither gets an answer nor
// closes the connection.
func TestTheSocketAnswersAPing(t *testing.T) {
	h := NewHandler(nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sock, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer sock.CloseNow()
		h.run(r.Context(), sock, "u1")
	}))
	defer srv.Close()

	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	sock, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer sock.CloseNow()

	for _, msg := range []string{`{"t":"hello"}`, `not json`, `{"t":"ping","d":{"n":3}}`} {
		if err := sock.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
			t.Fatalf("write %s: %v", msg, err)
		}
	}
	_, got, err := sock.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var f struct {
		T string          `json:"t"`
		D json.RawMessage `json:"d"`
	}
	if err := json.Unmarshal(got, &f); err != nil {
		t.Fatalf("decode %s: %v", got, err)
	}
	if f.T != KindPong || string(f.D) != `{"n":3}` {
		t.Fatalf("the first frame back was %s, want the pong for n=3", got)
	}
}

// The whole dropped-marker trip over a real socket. The presence hook runs inside
// run after the socket is registered and before the writer starts, so frames sent
// from it fill the queue with nothing draining it: sendQueue frames queue, the
// rest are dropped. The client must see the queued frames, then exactly one
// marker, and nothing else (the pong that follows proves no second marker came).
func TestTheSocketSendsOneDroppedMarkerAfterTheQueuedFrames(t *testing.T) {
	h := NewHandler(nil)
	h.hub.OnPresence(func(userID string) {
		for range sendQueue + 4 {
			h.hub.Send(userID, KindDM, nil)
		}
		h.hub.Send(userID, KindProfile, nil)
		h.hub.Send(userID, KindDM, nil)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sock, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer sock.CloseNow()
		h.run(r.Context(), sock, "u1")
	}))
	defer srv.Close()

	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	sock, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer sock.CloseNow()

	read := func() struct {
		T string `json:"t"`
		D struct {
			Kinds []string `json:"kinds"`
		} `json:"d"`
	} {
		_, raw, err := sock.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var f struct {
			T string `json:"t"`
			D struct {
				Kinds []string `json:"kinds"`
			} `json:"d"`
		}
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		return f
	}

	for i := range sendQueue {
		if f := read(); f.T != KindDM {
			t.Fatalf("frame %d is %q, want a queued dm", i, f.T)
		}
	}
	m := read()
	if m.T != KindDropped || len(m.D.Kinds) != 2 || m.D.Kinds[0] != "dm" || m.D.Kinds[1] != "profile" {
		t.Fatalf("after the queued frames came %+v, want dropped [dm profile]", m)
	}

	if err := sock.Write(ctx, websocket.MessageText, []byte(`{"t":"ping"}`)); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	if f := read(); f.T != KindPong {
		t.Fatalf("after the marker came %q, want the pong (a second marker?)", f.T)
	}
	if got := h.hub.DroppedMarkers(); got != 1 {
		t.Fatalf("DroppedMarkers = %d, want 1", got)
	}
}
