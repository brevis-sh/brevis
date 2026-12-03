package api

import (
	"context"
	"testing"
)

// AN API THAT RUNS PUBLISHES ITSELF, once: after the engine took it, the
// loop sends nothing more; an engine without the route is told once, and
// the publish Job is still the way there.
func TestARunningAPIPublishesItsManifestOnce(t *testing.T) {
	for _, off := range []bool{false, true} {
		e := newFakeEngine(t)
		e.publishOff = off
		s := consoleServer(t, e.srv.URL, "")
		s.tokens.manifest = []byte(`{"kind":"endpoints","name":"metrics-api"}`)
		for range 3 {
			s.tokens.publishSelf(context.Background())
		}
		want := 1
		if off {
			want = 0
		}
		if len(e.published) != want || !s.tokens.publishDone {
			t.Errorf("off=%v: published %d times (want %d), still pending: %v", off, len(e.published), want, !s.tokens.publishDone)
		}
	}
}

// Until the engine takes it, every round tries again.
func TestAFailedPublishIsRetried(t *testing.T) {
	e := newFakeEngine(t)
	s := consoleServer(t, e.srv.URL, "")
	s.tokens.manifest = []byte(`{"kind":"endpoints"}`)
	e.setDown(true)
	s.tokens.publishSelf(context.Background())
	if s.tokens.publishDone {
		t.Fatal("a failed publish was given up")
	}
	e.setDown(false)
	s.tokens.publishSelf(context.Background())
	if len(e.published) != 1 || !s.tokens.publishDone {
		t.Errorf("published %d times after the engine came back", len(e.published))
	}
}

// Removed while it was silent, the API is asked by its next sync and
// publishes again: no restart.
func TestAnAPIRepublishesWhenTheSyncAsks(t *testing.T) {
	e := newFakeEngine(t)
	s := consoleServer(t, e.srv.URL, "")
	s.tokens.manifest = []byte(`{"kind":"endpoints"}`)
	s.tokens.publishSelf(context.Background())
	e.mu.Lock()
	e.askPublish = true
	e.mu.Unlock()
	syncOnce(t, s)
	s.tokens.publishSelf(context.Background())
	if len(e.published) != 2 {
		t.Errorf("published %d times, want 2: at start and when asked", len(e.published))
	}
}
