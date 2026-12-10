package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/domain/catalog"
	"brevis.sh/brevis/internal/infrastructure/endpointcall"
	"brevis.sh/brevis/internal/infrastructure/ingestcall"
	"brevis.sh/brevis/internal/infrastructure/postgres"
)

// standingOf is the `mcp` object of an endpoint's or a stream's page.
func standingOf(t *testing.T, ui *api.UI, target string) map[string]any {
	t.Helper()
	code, body := dataJSON(t, ui, "GET", target, "", "")
	if code != http.StatusOK {
		t.Fatalf("%s answered %d: %v", target, code, body)
	}
	if _, has := body["mcp"]; !has {
		t.Fatalf("%s has no mcp field: %v", target, body)
	}
	m, _ := body["mcp"].(map[string]any)
	return m
}

// AN ENDPOINT'S PAGE SAYS WHETHER IT IS A TOOL, AND WHY NOT when it asked to
// be one: its author reads that there, not in the engine's log. Each reason
// is a code the console says, decided by the registry that serves tools/list.
func TestAnEndpointSaysWhereItStandsAsAnMCPTool(t *testing.T) {
	asked := &catalog.EndpointMCP{Description: "Clicks per day."}
	at := time.Now().Add(-time.Hour)
	row := func(api, name string) postgres.PublishedEndpoint {
		return postgres.PublishedEndpoint{API: api, Name: name, Path: "/v1/" + name, Tenant: "key", PublishedAt: at,
			Endpoint: catalog.Endpoint{Name: name, Path: "/v1/" + name, Tenant: "key", MCP: asked}}
	}
	long := strings.Repeat("x", 60)
	p := mcpPublished()
	p.all = append(p.all, row("metrics-api", "Clicks"), row("metrics-api", long), row("another-api", "clicks"))
	calls, err := endpointcall.New("metrics-api=http://127.0.0.1:1", "engine-key")
	if err != nil {
		t.Fatal(err)
	}
	engine := func(file string) *api.UI {
		ui := dataUI(catalogFake{}).WithEndpoints(p).WithEndpointCalls(calls, loggedIn)
		if file == "" {
			return ui
		}
		return ui.WithMCP(mcpConfig(t, file), mcpTokens{})
	}
	on := engine(mcpEndpointsFile)

	if m := standingOf(t, on, "/api/endpoints/metrics-api/clicks"); m["tool"] != "endpoint_metrics_api_clicks" ||
		m["group"] != "endpoints" || m["listed"] != true || m["reason"] != "" || m["detail"] != "" {
		t.Errorf("a listed endpoint = %v", m)
	}
	if m := standingOf(t, on, "/api/endpoints/metrics-api/sales"); m != nil {
		t.Errorf("an endpoint with no mcp block = %v; want null", m)
	}
	for target, want := range map[string]string{
		"/api/endpoints/metrics-api/Clicks":  "name_taken",
		"/api/endpoints/metrics-api/" + long: "name_too_long",
		"/api/endpoints/another-api/clicks":  "not_callable",
	} {
		if m := standingOf(t, on, target); m["listed"] != false || m["reason"] != want || m["tool"] == "" {
			t.Errorf("%s = %v; want not listed, %s", target, m, want)
		}
	}
	if m := standingOf(t, engine("name: brevis\ntools:\n  workflows: true\n"), "/api/endpoints/metrics-api/clicks"); m["listed"] != false || m["reason"] != "group_off" {
		t.Errorf("with the endpoints group off = %v", m)
	}
	if m := standingOf(t, engine(""), "/api/endpoints/metrics-api/clicks"); m["listed"] != false || m["reason"] != "mcp_off" {
		t.Errorf("with no mcp.yml = %v", m)
	}

	// What the page says is what tools/list does.
	listed := mcpListed(t, mcpEngineOf(t, engine(""), mcpConfig(t, mcpEndpointsFile), mcpTokens{scopes: []string{"endpoints"}}))
	if listed["endpoint_metrics_api_clicks"] == nil || listed["endpoint_metrics_api_"+long] != nil || listed["endpoint_another_api_clicks"] != nil {
		t.Errorf("tools/list disagrees with the pages: %v", listed)
	}
}

// The same for a stream, and a block whose schema this engine cannot enforce
// is a refusal that carries the parser's words.
func TestAStreamSaysWhereItStandsAsAnMCPTool(t *testing.T) {
	sends, err := ingestcall.New("edge=http://127.0.0.1:1", "engine-key")
	if err != nil {
		t.Fatal(err)
	}
	const file = "name: brevis\ntools:\n  ingest: true\n"
	engine := func(file string, sends api.IngestSender, more ...catalog.ManifestField) *api.UI {
		ui := dataUI(streamsCatalog()).WithStreams(streamsFake{ingestStream("edge", "clicks", "ndjson", more...)})
		if sends != nil {
			ui = ui.WithIngest(sends)
		}
		if file == "" {
			return ui
		}
		return ui.WithMCP(mcpConfig(t, file), mcpTokens{})
	}
	const target = "/api/ingest/streams/edge/v1/clicks"
	tool := asTool("Record clicks.")

	if m := standingOf(t, engine(file, sends, tool), target); m["tool"] != "ingest_edge_clicks" || m["group"] != "ingest" || m["listed"] != true || m["reason"] != "" {
		t.Errorf("a listed stream = %v", m)
	}
	if m := standingOf(t, engine(file, sends), target); m != nil {
		t.Errorf("a stream with no mcp block = %v; want null", m)
	}
	odd := catalog.ManifestField{Path: "mcp.input_schema", Value: `{"type":"object","oneOf":[]}`}
	if m := standingOf(t, engine(file, sends, tool, odd), target); m["listed"] != false || m["reason"] != "refused" || m["detail"] == "" {
		t.Errorf("a schema that cannot be enforced = %v; want refused, with why", m)
	}
	if m := standingOf(t, engine(file, nil, tool), target); m["listed"] != false || m["reason"] != "not_callable" {
		t.Errorf("with no address for the gateway = %v", m)
	}
	if m := standingOf(t, engine("name: brevis\ntools:\n  streams: true\n", sends, tool), target); m["listed"] != false || m["reason"] != "group_off" {
		t.Errorf("with the ingest group off = %v", m)
	}
	if m := standingOf(t, engine("", sends, tool), target); m["listed"] != false || m["reason"] != "mcp_off" {
		t.Errorf("with no mcp.yml = %v", m)
	}
}
