package api_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/branding"
	"brevis.sh/brevis/internal/domain/catalog"
)

type publishersFake struct {
	present   bool // what Published answers
	gateways  []catalog.Manifest
	endpoints []catalog.Endpoints
	actors    []string
}

func (f *publishersFake) PublishGateway(_ context.Context, m catalog.Manifest, _ time.Time, actor string) error {
	f.gateways, f.actors = append(f.gateways, m), append(f.actors, actor)
	return nil
}

func (f *publishersFake) PublishEndpoints(_ context.Context, m catalog.Endpoints, _ time.Time, actor string) error {
	f.endpoints, f.actors = append(f.endpoints, m), append(f.actors, actor)
	return nil
}

func (f *publishersFake) Published(context.Context, string, string) (bool, error) {
	return f.present, nil
}

const (
	gatewayManifest   = `{"kind":"gateway-manifest","version":2,"gateway":"intake","public_url":"https://ingest.example.com","streams":[{"name":"clicks","path":"/v1/clicks","destinations":[]}]}`
	endpointsManifest = `{"kind":"endpoints","version":1,"name":"metrics-api","connection":"warehouse","dialect":"postgres","endpoints":[]}`
)

func publishCall(f *publishersFake, token, bearer, body string) int {
	ui := api.NewUI(nil, nil, nil, nil, nil, nil, branding.Default(), slog.New(slog.DiscardHandler)).
		WithInternalToken(token)
	if f != nil {
		ui = ui.WithPublishers(f)
	}
	mux := http.NewServeMux()
	ui.Registrar(mux)
	r := httptest.NewRequest("POST", "/api/internal/publish", strings.NewReader(body))
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	return rec.Code
}

// A RUNNING SERVICE PUBLISHES ITSELF, with its own sync credential: what
// the publish Job did, without anybody to remember it.
func TestAServicePublishesItsOwnManifest(t *testing.T) {
	f := &publishersFake{}
	if code := publishCall(f, internalToken, api.SyncCredential(internalToken, "gateway", "intake"), gatewayManifest); code != http.StatusNoContent {
		t.Fatalf("gateway = %d", code)
	}
	if code := publishCall(f, internalToken, api.SyncCredential(internalToken, "endpoints", "metrics-api"), endpointsManifest); code != http.StatusNoContent {
		t.Fatalf("endpoints = %d", code)
	}
	if len(f.gateways) != 1 || f.gateways[0].PublicURL != "https://ingest.example.com" || len(f.endpoints) != 1 {
		t.Errorf("published = %+v %+v", f.gateways, f.endpoints)
	}
	if strings.Join(f.actors, ",") != "gateway:intake,endpoints:metrics-api" {
		t.Errorf("actors = %v", f.actors)
	}
}

// A credential publishes the manifest of the service it was made for, and
// no other: a leaked gateway's credential cannot rewrite another gateway, nor
// an API, in the console and the OpenAPI document.
func TestACredentialPublishesOnlyItsOwnService(t *testing.T) {
	f := &publishersFake{}
	for name, c := range map[string]struct{ bearer, body string }{
		"another gateway's":         {api.SyncCredential(internalToken, "gateway", "other"), gatewayManifest},
		"the gateway's, for an API": {api.SyncCredential(internalToken, "gateway", "metrics-api"), endpointsManifest},
		"none":                      {"", gatewayManifest},
		"no kind":                   {api.SyncCredential(internalToken, "gateway", "intake"), `{"gateway":"intake"}`},
	} {
		if code := publishCall(f, internalToken, c.bearer, c.body); code != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, code)
		}
	}
	if len(f.gateways)+len(f.endpoints) != 0 {
		t.Error("a refused publish was stored")
	}
	if code := publishCall(f, "", "x", gatewayManifest); code != http.StatusNotFound {
		t.Errorf("no internal token = %d, want 404", code)
	}
	if code := publishCall(f, internalToken, api.SyncCredential(internalToken, "gateway", "intake"),
		strings.Replace(gatewayManifest, `"version":2`, `"version":9`, 1)); code != http.StatusBadRequest {
		t.Errorf("a manifest the engine cannot read = %d, want 400", code)
	}
}

// A service the console does not have -- never published, or removed while
// it was silent -- is told so on its next sync, and publishes itself again.
func TestTheSyncAsksAnUnpublishedServiceToPublish(t *testing.T) {
	for _, present := range []bool{false, true} {
		f := &tokensFake{}
		ui := syncUI(f, internalToken).WithPublishers(&publishersFake{present: present})
		rec := syncCall(t, ui, api.SyncCredential(internalToken, "gateway", "intake"), "", syncBody)
		if rec.Code != http.StatusOK {
			t.Fatalf("%d", rec.Code)
		}
		if asked := strings.Contains(rec.Body.String(), `"publish":true`); asked == present {
			t.Errorf("published=%v: the sync answered %s", present, rec.Body)
		}
	}
}
