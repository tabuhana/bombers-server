package main

import (
	"os"
	"strings"
	"testing"

	"github.com/tabuhana/bombers-server/internal/announce"
	"github.com/tabuhana/bombers-server/internal/notify"
)

// announce may not import notify, so it repeats the two kinds it carries and main
// hands the listener's output to the hub as it is. If a string drifts, every
// release and store push goes out under a kind no client listens for, and a
// broadcast never errors to say so.
func TestAnnounceCarriesTheKindsTheClientListensFor(t *testing.T) {
	if announce.KindRelease != notify.KindRelease {
		t.Errorf("announce.KindRelease = %q, notify.KindRelease = %q", announce.KindRelease, notify.KindRelease)
	}
	if announce.KindStore != notify.KindStore {
		t.Errorf("announce.KindStore = %q, notify.KindStore = %q", announce.KindStore, notify.KindStore)
	}
}

// The channel name is shared by every process that announces (the HTTP server and
// the standalone console), so it is pinned: a changed name would split them
// without an error anywhere.
func TestAnnounceChannelName(t *testing.T) {
	if announce.Channel != "bombers_announce" {
		t.Errorf("announce.Channel = %q, want bombers_announce", announce.Channel)
	}
}

// main is the only place that starts the listener, wires the about push and runs
// the store sweep. Each is valid Go to leave out and then fails silently (nobody is
// told, nothing is swept), so the wiring is checked as text.
func TestMainWiresTheAnnounceListenerAboutPushAndSweep(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	for _, want := range []string{
		"announce.Listen(announceCtx, pool,",
		"notifyHub.Broadcast(kind, data)",
		"notifyHub.MarkLost(notify.KindRelease, notify.KindStore)",
		"profilesHandler.SetAboutNotify(",
		"notify.KindAbout",
		"apps.Sweep(",
		"activities.Sweep(",
		"engines.Sweep(",
		"packs.Sweep(",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("main.go no longer contains %q", want)
		}
	}
	// The listener must be stopped before the pool closes.
	cancel := strings.Index(text, "a.announceCancel()")
	closePool := strings.Index(text, "a.pool.Close()")
	if cancel < 0 || closePool < 0 || cancel > closePool {
		t.Error("shutdown must cancel and wait for the announce listener before a.pool.Close()")
	}
}
