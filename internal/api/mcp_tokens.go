package api

import (
	"context"
	"encoding/json"
	"net/http"

	"brevis.sh/brevis/internal/infrastructure/postgres"
	"brevis.sh/brevis/internal/mcp"
)

// mcpTokensTools are the Tokens page as tools: the same routes, called as
// `mcp:<token name>`, so the event log says which token made, rotated or
// revoked another.
//
// A SECRET IS ANSWERED ONLY BY THE CALL THAT MADE IT (create_token,
// rotate_token), as on the console: nothing that lists tokens has one.
//
// ONE RULE IS THE TOOLS' OWN: an mcp token never hands out more than it may
// do itself. See mcpTokenGuard.
//
// There is no tool to delete a token: revoking already ends it, and the row
// is the record a person reads afterwards.
func (u *UI) mcpTokensTools() []mcp.Tool {
	id := &mcp.Schema{Type: "string", Description: "The token's id, as list_tokens names it (tok_...). Not its secret.", MaxLength: 64}
	groups := make([]string, len(mcp.Groups))
	for i, g := range mcp.Groups {
		groups[i] = string(g)
	}
	return []mcp.Tool{
		{
			Name:  "list_tokens",
			Group: mcp.GroupTokens,
			Description: "List the API tokens of the gateways, the SQL APIs and this MCP server, revoked ones included: each one's " +
				"id, name, kind, owner, tenant, scopes, when it was last used, and in `pending` the replicas where its last change " +
				"is not in force yet. `targets` and `tenants` are what create_token can name. A secret is never here: it is " +
				"answered once, by the call that made it. For one that was lost, use rotate_token.",
			Input: &mcp.Schema{Type: "object"},
			Route: mcp.Route{Method: "GET", Path: "/api/tokens"},
			Rows:  "tokens",
		},
		{
			Name:        "get_token_metrics",
			Group:       mcp.GroupTokens,
			Description: "Read one token's live traffic, per minute: requests by outcome, and latency. Read it before revoking a token, to see whether anybody still uses it.",
			Input: &mcp.Schema{Type: "object", Required: []string{"id"}, Properties: map[string]*mcp.Schema{
				"id":      id,
				"minutes": {Type: "integer", Description: "How many of the last minutes to read. Default 60.", Minimum: mcp.Bound(1), Maximum: mcp.Bound(1440)},
			}},
			Route: mcp.Route{Method: "GET", Path: "/api/tokens/{id}/metrics", Query: []string{"minutes"}},
		},
		{
			Name:  "create_token",
			Group: mcp.GroupTokensWrite,
			Description: "Create an API token. Answers the `token` and its `secret`, WHICH IS SHOWN ONLY THIS ONCE: hand it over now, " +
				"and do not repeat it afterwards. A `gateway` token needs `owner`; an `endpoints` token (a SQL API's) needs " +
				"`owner` and the `tenant` it reads as; an `mcp` token needs `scopes` and neither of the others, and its scopes " +
				"must be among your own. Every call makes another token.",
			Input: &mcp.Schema{Type: "object", Required: []string{"name", "kind"}, Properties: map[string]*mcp.Schema{
				"name":   {Type: "string", Description: "What the token is for, as people will read it.", MaxLength: 80},
				"kind":   {Type: "string", Description: "What the token opens.", Enum: []string{"gateway", "endpoints", postgres.MCPKind}},
				"owner":  {Type: "string", Description: "The gateway's or the SQL API's name, from `targets` in list_tokens.", MaxLength: maxSyncName},
				"tenant": {Type: "string", Description: "The tenant an `endpoints` token reads as.", MaxLength: 128},
				"scopes": {Type: "array", Description: "The groups of tools an `mcp` token may call. sql_write needs sql, and tokens_write needs tokens.",
					Items: &mcp.Schema{Type: "string", Enum: groups}, MaxItems: len(groups)},
			}},
			Route:  mcp.Route{Method: "POST", Path: "/api/tokens", Body: []string{"name", "kind", "owner", "tenant", "scopes"}},
			Before: u.mcpTokenGuard,
		},
		{
			Name:  "rotate_token",
			Group: mcp.GroupTokensWrite,
			Description: "Give a token a new secret, under the same id. Answers the new `secret`, WHICH IS SHOWN ONLY THIS ONCE. The old " +
				"one is accepted for `grace_seconds` more: 0 cuts off at once whoever still uses it. An `mcp` token whose " +
				"scopes are not all among your own is refused.",
			Input: &mcp.Schema{Type: "object", Required: []string{"id", "grace_seconds"}, Properties: map[string]*mcp.Schema{
				"id":            id,
				"grace_seconds": {Type: "integer", Description: "How long the old secret still works: 0, 3600 (an hour), 86400 (a day) or 604800 (a week).", Minimum: mcp.Bound(0), Maximum: mcp.Bound(604800)},
			}},
			Route: mcp.Route{Method: "POST", Path: "/api/tokens/{id}/rotate", Body: []string{"grace_seconds"},
				Rename: map[string]string{"grace_seconds": "graceSeconds"}},
			Before: u.mcpTokenGuard,
			Hints:  &mcp.Hints{Destructive: true},
		},
		{
			Name:  "revoke_token",
			Group: mcp.GroupTokensWrite,
			Description: "End a token for good: whoever uses it is refused within about 30 seconds, and it cannot be undone. Any token can be " +
				"revoked, your own included. Answers the token as list_tokens shows it.",
			Input:  &mcp.Schema{Type: "object", Required: []string{"id"}, Properties: map[string]*mcp.Schema{"id": id}},
			Route:  mcp.Route{Method: "POST", Path: "/api/tokens/{id}/revoke"},
			Before: u.mcpTokenGuard,
			Hints:  &mcp.Hints{Destructive: true, Idempotent: true},
		},
	}
}

// mcpTokenGuard keeps an mcp token from handing out more than it holds.
//
// BY SCOPES, ON BOTH DOORS TO A SECRET. Creating an mcp token answers its
// secret, and so does rotating one: a token that could rotate a stronger one
// would become it. Revoking answers none, so any token may be revoked. A
// token's scopes never change, so what is read here still holds when the
// route runs.
//
// THE CALLER'S SECRET IS LOOKED UP AGAIN, in the table, and must be the
// token's current one. /mcp knows its tokens from a list up to 30 seconds old
// (mcp.TokensEvery), and takes a replaced secret while its grace lasts: either
// way, a secret somebody just revoked or rotated away could make itself a
// successor, or rotate the token and take it back.
func (u *UI) mcpTokenGuard(ctx context.Context, p mcp.Principal, args json.RawMessage) (*mcp.Result, error) {
	if u.tokens == nil {
		return nil, nil // the route answers this itself
	}
	refuse := func(status int, code apiCode) (*mcp.Result, error) {
		text, _ := json.Marshal(map[string]string{"error": string(code)})
		return &mcp.Result{Text: string(text), IsError: true, Status: status}, nil
	}
	current, err := u.tokens.CurrentMCP(ctx, p.TokenID, p.Hash)
	if err != nil {
		u.log.Error("mcp: looking the calling token up", "error", err)
		return refuse(http.StatusInternalServerError, codeUnavailable)
	}
	if !current {
		return refuse(http.StatusForbidden, "token_not_current")
	}
	toks, err := u.tokens.List(ctx)
	if err != nil {
		u.log.Error("mcp: listing the API tokens", "error", err)
		return refuse(http.StatusInternalServerError, codeUnavailable)
	}
	var in struct {
		ID     string   `json:"id"`
		Scopes []string `json:"scopes"`
		Grace  *int     `json:"grace_seconds"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	scopes := in.Scopes
	if in.Grace != nil { // rotate_token: the scopes are the target's
		for _, t := range toks {
			if t.ID == in.ID {
				scopes = t.Scopes
			}
		}
	}
	for _, s := range scopes {
		if !p.Has(mcp.Group(s)) {
			return refuse(http.StatusForbidden, "token_scope_not_held")
		}
	}
	return nil, nil
}
