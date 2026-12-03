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
		if len(e.published) != want || s.tokens.manifest != nil {
			t.Errorf("off=%v: published %d times (want %d), still pending: %v", off, len(e.published), want, s.tokens.manifest != nil)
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
	if s.tokens.manifest == nil {
		t.Fatal("a failed publish was given up")
	}
	e.setDown(false)
	s.tokens.publishSelf(context.Background())
	if len(e.published) != 1 || s.tokens.manifest != nil {
		t.Errorf("published %d times after the engine came back", len(e.published))
	}
}
