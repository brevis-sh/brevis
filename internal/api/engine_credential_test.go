package api_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/domain/catalog"
	"brevis.sh/brevis/internal/infrastructure/endpointcall"
	"brevis.sh/brevis/internal/infrastructure/ingestcall"
	"brevis.sh/brevis/internal/infrastructure/postgres"
)

type syncReply struct {
	Version string
	Tokens  []struct{ ID, Hash, Tenant string }
}

// engineSync asks the sync as one service, with that service's own credential.
func engineSync(t *testing.T, ui *api.UI, kind, owner, have string) syncReply {
	t.Helper()
	body := `{"kind":"` + kind + `","owner":"` + owner + `","instance":"pod-1","have":"` + have + `","used":[]}`
	rec := syncCall(t, ui, api.SyncCredential(internalToken, kind, owner), "", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync of %s/%s = %d %s", kind, owner, rec.Code, rec.Body.String())
	}
	var out syncReply
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func hashOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// engineUI is an engine that calls "metrics-api" and the gateway "intake".
func engineUI(t *testing.T, f *tokensFake, c api.EngineCalls) *api.UI {
	t.Helper()
	calls, err := endpointcall.New("metrics-api=http://127.0.0.1:1", "")
	if err != nil {
		t.Fatal(err)
	}
	sends, err := ingestcall.New("intake=http://127.0.0.1:1", "")
	if err != nil {
		t.Fatal(err)
	}
	return syncUI(f, internalToken).WithEndpointCalls(calls, loggedIn).WithIngest(sends).WithEngineCalls(c)
}

// THE ENGINE'S CREDENTIAL FOR A SERVICE IS NOT THE SERVICE'S FOR THE ENGINE,
// and one service's is no other's: a gateway that learned its own could not
// call the API as the engine, nor sync another service's list.
func TestTheCallCredentialIsItsOwnPerServiceAndDirection(t *testing.T) {
	seen := map[string]string{}
	for name, v := range map[string]string{
		"call endpoints/a": api.CallCredential(internalToken, "endpoints", "a"),
		"call endpoints/b": api.CallCredential(internalToken, "endpoints", "b"),
		"call gateway/a":   api.CallCredential(internalToken, "gateway", "a"),
		"sync endpoints/a": api.SyncCredential(internalToken, "endpoints", "a"),
		"sync gateway/a":   api.SyncCredential(internalToken, "gateway", "a"),
		"another root":     api.CallCredential(internalToken+"x", "endpoints", "a"),
	} {
		if len(v) != 64 {
			t.Errorf("%s is %d characters, want a hex digest", name, len(v))
		}
		if other, dup := seen[v]; dup {
			t.Errorf("%s and %s are the same credential", name, other)
		}
		seen[v] = name
	}
}

// A SERVICE THE ENGINE CALLS LEARNS THE ENGINE'S KEY FROM THE SYNC IT ALREADY
// RUNS: the hash of the derived credential, as one more entry of its list,
// under a version that names it. Nobody mints a key and copies it into the
// engine, so the copy cannot drift from the list the engine serves.
func TestTheSyncHandsAServiceTheEnginesOwnEntry(t *testing.T) {
	minted := postgres.TokenHash{ID: "tok_1", Tenant: "acme", Hash: [32]byte{1, 2}}
	f := &tokensFake{versions: map[string]string{"endpoints/metrics-api": "v1", "gateway/intake": "g1"}, hashes: []postgres.TokenHash{minted}}
	ui := engineUI(t, f, api.EngineCalls{Endpoints: true, Gateways: true, EndpointsTenant: "acme"})

	out := engineSync(t, ui, "endpoints", "metrics-api", "v0")
	if len(out.Tokens) != 2 || out.Tokens[0].ID != "tok_1" {
		t.Fatalf("the list = %+v; want the minted token and the engine's entry", out.Tokens)
	}
	engine := out.Tokens[1]
	if engine.ID != api.EngineTokenID || engine.Tenant != "acme" ||
		engine.Hash != hashOf(api.CallCredential(internalToken, "endpoints", "metrics-api")) {
		t.Errorf("the engine's entry = %+v", engine)
	}
	if out.Version == "v1" || out.Version == "" {
		t.Errorf("version = %q; a replica that holds the table's version must still be sent the entry", out.Version)
	}

	// A replica that holds the answered version is sent nothing, and is
	// recorded as holding the table's: that is what confirms a change.
	f.synced, f.current = nil, nil
	if again := engineSync(t, ui, "endpoints", "metrics-api", out.Version); again.Version != out.Version || again.Tokens != nil {
		t.Errorf("a replica up to date was answered %+v", again)
	}
	if len(f.synced) != 1 || f.synced[0].Version != "v1" || f.current[0] != "v1" {
		t.Errorf("recorded %+v against %v; want the table's version on both sides", f.synced, f.current)
	}
	// One that holds only the table's version is behind, and is sent the list.
	f.synced = nil
	if behind := engineSync(t, ui, "endpoints", "metrics-api", "v1"); len(behind.Tokens) != 2 || f.synced[0].Version != "v1" {
		t.Errorf("a replica that predates the entry was answered %+v, recorded %+v", behind, f.synced)
	}

	// A gateway's key has no tenant.
	gw := engineSync(t, ui, "gateway", "intake", "g0")
	if n := len(gw.Tokens); n != 2 || gw.Tokens[n-1].ID != api.EngineTokenID || gw.Tokens[n-1].Tenant != "" ||
		gw.Tokens[n-1].Hash != hashOf(api.CallCredential(internalToken, "gateway", "intake")) {
		t.Errorf("the gateway's list = %+v", gw.Tokens)
	}
}

// With no tenant named the entry reads as the reserved one, never as a
// customer's.
func TestTheEnginesEntryReadsAsItsOwnTenantWhenNoneIsNamed(t *testing.T) {
	f := &tokensFake{versions: map[string]string{"endpoints/metrics-api": "v1"}}
	out := engineSync(t, engineUI(t, f, api.EngineCalls{Endpoints: true}), "endpoints", "metrics-api", "v0")
	if len(out.Tokens) != 1 || out.Tokens[0].Tenant != api.EngineTenant {
		t.Errorf("the list = %+v; want the engine's entry as tenant %q", out.Tokens, api.EngineTenant)
	}
}

// NO ENTRY WHERE THE ENGINE DOES NOT USE ITS OWN CREDENTIAL: a key somebody
// set (the override), a service the engine has no address for. A key list
// does not grow an entry nobody presents.
func TestNoEngineEntryForAServiceItDoesNotCallWithItsOwnCredential(t *testing.T) {
	f := &tokensFake{versions: map[string]string{"endpoints/metrics-api": "v1", "endpoints/another-api": "a1", "gateway/intake": "g1"}}
	for name, c := range map[string]struct {
		ui          *api.UI
		kind, owner string
		table       string
	}{
		"a key was set for the APIs":      {engineUI(t, f, api.EngineCalls{Gateways: true}), "endpoints", "metrics-api", "v1"},
		"a key was set for the gateways":  {engineUI(t, f, api.EngineCalls{Endpoints: true}), "gateway", "intake", "g1"},
		"an API the engine does not call": {engineUI(t, f, api.EngineCalls{Endpoints: true, Gateways: true}), "endpoints", "another-api", "a1"},
		"nothing derived at all":          {engineUI(t, f, api.EngineCalls{}), "endpoints", "metrics-api", "v1"},
	} {
		if out := engineSync(t, c.ui, c.kind, c.owner, "v0"); len(out.Tokens) != 0 || out.Version != c.table {
			t.Errorf("%s: answered %+v; want the table's list and version", name, out)
		}
	}
}

// keyedAndOpen is two endpoints that asked to be tools: clicks reads as its
// key's tenant, sales reads no tenant.
func keyedAndOpen() endpointsFake {
	p := mcpPublished()
	p.all[1].Endpoint.MCP = &catalog.EndpointMCP{Description: "Sales per day."}
	return p
}

// WITH ITS OWN CREDENTIAL AND NO TENANT NAMED, THE ENGINE CALLS ONLY WHAT
// READS NO TENANT. An endpoint declared `tenant: key` would filter by a
// tenant that has no rows and answer an empty 200, which reads as a right
// answer; so it is not offered, and its page says why. Naming the tenant
// (BREVIS_ENDPOINTS_TENANT) offers it, and a key somebody set always did.
func TestAnEndpointThatReadsItsKeysTenantNeedsATenantNamed(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	engine := func(c api.EngineCalls) *api.UI {
		calls, err := endpointcall.New("metrics-api="+srv.URL, "")
		if err != nil {
			t.Fatal(err)
		}
		return dataUI(catalogFake{}).WithEndpoints(keyedAndOpen()).WithEndpointCalls(calls, loggedIn).
			WithInternalToken(internalToken).WithEngineCalls(c).WithMCP(mcpConfig(t, mcpEndpointsFile), mcpTokens{})
	}
	const keyed, open = "/api/endpoints/metrics-api/clicks", "/api/endpoints/metrics-api/sales"
	call := func(ui *api.UI, target string) int {
		code, _ := dataJSON(t, ui, "POST", target+"/call", "application/json", `{"params":{"campaign":"spring"}}`)
		return code
	}

	unnamed := engine(api.EngineCalls{Endpoints: true})
	if m := standingOf(t, unnamed, keyed); m["listed"] != false || m["reason"] != "tenant_unset" {
		t.Errorf("a keyed endpoint with no tenant named = %v", m)
	}
	if m := standingOf(t, unnamed, open); m["listed"] != true {
		t.Errorf("an endpoint that reads no tenant = %v; it needs none named", m)
	}
	if _, body := dataJSON(t, unnamed, "GET", keyed, "", ""); body["canRun"] != false {
		t.Errorf("Try it is offered on a keyed endpoint with no tenant named")
	}
	if code := call(unnamed, keyed); code != http.StatusForbidden || len(asked) != 0 {
		t.Errorf("the keyed endpoint was called: %d, the API asked %v", code, asked)
	}
	if code := call(unnamed, open); code != http.StatusOK || len(asked) != 1 {
		t.Errorf("the open endpoint = %d, the API asked %v", code, asked)
	}

	for name, c := range map[string]api.EngineCalls{
		"a tenant was named": {Endpoints: true, EndpointsTenant: "acme"},
		"a key was set":      {},
	} {
		ui := engine(c)
		if m := standingOf(t, ui, keyed); m["listed"] != true {
			t.Errorf("%s: the keyed endpoint = %v", name, m)
		}
		if code := call(ui, keyed); code != http.StatusOK {
			t.Errorf("%s: calling the keyed endpoint = %d", name, code)
		}
	}
}

// A 401 FROM A SERVICE THE ENGINE CALLED IS THE INSTALLATION'S, NEVER THE
// CALLER'S: the caller presented nothing to that service, the engine did. The
// answer says so with a code, and the engine's log says it once per service
// until a call is accepted again.
func TestAServicesRefusalOfTheEnginesKeyIsSaidAsSuch(t *testing.T) {
	status := http.StatusUnauthorized
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	var log bytes.Buffer
	calls, err := endpointcall.New("metrics-api="+srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	ui := dataUI(catalogFake{}).WithEndpoints(keyedAndOpen()).WithEndpointCalls(calls, loggedIn).
		WithInternalToken(internalToken).WithEngineCalls(api.EngineCalls{Endpoints: true}).
		WithLogger(slog.New(slog.NewTextHandler(&log, nil)))
	call := func() map[string]any {
		_, body := dataJSON(t, ui, "POST", "/api/endpoints/metrics-api/sales/call", "application/json", `{"params":{}}`)
		return body
	}

	for i := 0; i < 3; i++ {
		if body := call(); body["status"] != float64(401) || body["code"] != "engine_key_refused" {
			t.Fatalf("a refused key answered %v", body)
		}
	}
	if n := strings.Count(log.String(), "refused the engine's own credential"); n != 1 {
		t.Errorf("%d warnings; want it said once while it lasts:\n%s", n, log.String())
	}
	status = http.StatusBadRequest
	if body := call(); body["code"] != "" {
		t.Errorf("the API's own refusal of a parameter was named the engine's key: %v", body)
	}
	status = http.StatusUnauthorized
	call()
	if n := strings.Count(log.String(), "refused the engine's own credential"); n != 2 {
		t.Errorf("%d warnings; refused again after being accepted is said again", n)
	}
}

// THE ENGINE'S ENTRY IS WHAT THE SERVICES' GOLDENS SAY: the gateway and
// brevis-sql-api are other modules, which test that they accept
// reply-<kind>-engine.json and the credential of engine-call.json. This is
// the engine's half: it derives that credential and answers that entry.
func TestTheEnginesEntryMatchesTheContractGoldens(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(contractDir, "engine-call.json"))
	if err != nil {
		t.Fatal(err)
	}
	var calls map[string]struct{ Owner, Credential string }
	if err := json.Unmarshal(raw, &calls); err != nil {
		t.Fatal(err)
	}
	for kind, c := range calls {
		if got := api.CallCredential(internalToken, kind, c.Owner); got != c.Credential {
			t.Errorf("%s: the credential for %s = %s; the golden has %s", kind, c.Owner, got, c.Credential)
		}
		endpoints, err := endpointcall.New(c.Owner+"=http://127.0.0.1:1", "")
		if err != nil {
			t.Fatal(err)
		}
		gateways, err := ingestcall.New(c.Owner+"=http://127.0.0.1:1", "")
		if err != nil {
			t.Fatal(err)
		}
		ui := syncUI(&tokensFake{}, internalToken).WithEndpointCalls(endpoints, loggedIn).WithIngest(gateways).
			WithEngineCalls(api.EngineCalls{Endpoints: true, Gateways: true})
		out := engineSync(t, ui, kind, c.Owner, "v0")
		golden, _ := readGolden(t, "reply-"+kind+"-engine.json")["tokens"].([]any)
		if len(out.Tokens) != 1 || len(golden) != 1 {
			t.Fatalf("%s: answered %+v, the golden has %v", kind, out.Tokens, golden)
		}
		want := golden[0].(map[string]any)
		if got := out.Tokens[0]; got.ID != want["id"] || got.Hash != want["hash"] || got.Tenant != want["tenant"] {
			t.Errorf("%s: the entry = %+v; the golden has %v", kind, got, want)
		}
	}
}
