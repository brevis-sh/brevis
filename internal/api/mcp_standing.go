package api

import (
	"context"

	"brevis.sh/brevis/internal/infrastructure/postgres"
	"brevis.sh/brevis/internal/mcp"
	"brevis.sh/brevis/web/pages"
)

// Why something that asked to be a tool is not one, where the reason is the
// engine's and not the registry's (mcp.Reason*): the two sets are one list to
// the app, which says each.
const (
	// reasonMCPOff: this engine has no mcp.yml, so it serves no tool at all.
	reasonMCPOff = "mcp_off"
	// reasonNotCallable: the engine has no address for the API or the
	// gateway (BREVIS_ENDPOINTS_URLS, BREVIS_GATEWAY_URLS), so it could not
	// run the tool.
	reasonNotCallable = "not_callable"
	// reasonTenantUnset: the endpoint reads as its key's tenant, and the
	// engine calls with its own credential with no tenant named for it
	// (BREVIS_ENDPOINTS_TENANT).
	reasonTenantUnset = "tenant_unset"
)

func mcpEndpointOrigin(api, name string) string   { return "endpoint:" + api + "/" + name }
func mcpStreamOrigin(gateway, path string) string { return "stream:" + gateway + path }

// mcpStanding is where a tool made from data stands, by origin, as the
// registry that serves tools/list decides it: one implementation of the
// rules, so a page cannot say "listed" of a tool the list leaves out.
func (u *UI) mcpStanding(ctx context.Context, name string, group mcp.Group, origin string) *pages.MCPToolJSON {
	v := &pages.MCPToolJSON{Tool: name, Group: string(group)}
	s, ok := u.mcpTools.Standings(ctx)[origin]
	if !ok {
		// The source no longer offers it (unpublished since the page was
		// read): not listed, and nothing more is known.
		v.Reason = mcp.ReasonRefused
		return v
	}
	v.Tool, v.Listed, v.Reason, v.Detail = s.Tool, s.Listed, s.Reason, s.Detail
	return v
}

// mcpEndpointStanding is whether a published endpoint is an MCP tool, and
// when it asked to be one and is not, why. Nil for an endpoint with no `mcp:`
// block: it did not ask.
func (u *UI) mcpEndpointStanding(ctx context.Context, e postgres.PublishedEndpoint) *pages.MCPToolJSON {
	if e.Endpoint.MCP == nil {
		return nil
	}
	name, group := MCPEndpointToolName(e.API, e.Name), string(mcp.GroupEndpoints)
	switch {
	case u.mcpTools == nil:
		return &pages.MCPToolJSON{Tool: name, Group: group, Reason: reasonMCPOff}
	case !u.canRun(e.API):
		return &pages.MCPToolJSON{Tool: name, Group: group, Reason: reasonNotCallable}
	case !u.canCall(e):
		return &pages.MCPToolJSON{Tool: name, Group: group, Reason: reasonTenantUnset}
	}
	return u.mcpStanding(ctx, name, mcp.GroupEndpoints, mcpEndpointOrigin(e.API, e.Name))
}

// mcpStreamStanding is the same for a published stream. A block whose
// input_schema this engine cannot enforce is a refusal, with the parser's
// words.
func (u *UI) mcpStreamStanding(ctx context.Context, gateway, path string) *pages.MCPToolJSON {
	if u.published == nil {
		return nil
	}
	all, err := u.published.Streams(ctx)
	if err != nil {
		u.log.Error("mcp: listing the streams for a stream's standing", "error", err)
		return nil
	}
	for _, s := range all {
		if s.Gateway != gateway || s.Path != path {
			continue
		}
		in, ok, err := asIngest(s)
		if !ok && err == nil {
			return nil
		}
		name, group := mcpIngestTool(in).Name, string(mcp.GroupIngest)
		switch {
		case u.mcpTools == nil:
			return &pages.MCPToolJSON{Tool: name, Group: group, Reason: reasonMCPOff}
		case err != nil:
			return &pages.MCPToolJSON{Tool: name, Group: group, Reason: mcp.ReasonRefused, Detail: err.Error()}
		case u.sends == nil || !u.sends.Configured(gateway):
			return &pages.MCPToolJSON{Tool: name, Group: group, Reason: reasonNotCallable}
		}
		return u.mcpStanding(ctx, name, mcp.GroupIngest, mcpStreamOrigin(gateway, path))
	}
	return nil
}
