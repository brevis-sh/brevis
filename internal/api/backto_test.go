package api

import (
	"net/http/httptest"
	"testing"
)

// backTo turns the Referer into a redirect target; a path that a browser reads
// as another host must not survive it (code scanning alert G710 on trigger).
func TestBackToRefusesAnotherHost(t *testing.T) {
	cases := map[string]string{
		"/workflows/x":                     "/workflows/x",
		"//evil.example/":                  "/",
		"http://brevis.test//evil.example": "/",
		"http://brevis.test/runs?x=1":      "/runs?x=1",
		"http://other.test/runs":           "/workflows",
	}
	for referer, want := range cases {
		r := httptest.NewRequest("POST", "http://brevis.test/trigger", nil)
		r.Header.Set("Referer", referer)
		if got := backTo(r); got != want {
			t.Errorf("Referer %q: backTo = %q, want %q", referer, got, want)
		}
	}
}
