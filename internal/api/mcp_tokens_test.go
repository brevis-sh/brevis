package api_test

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/branding"
	"brevis.sh/brevis/internal/infrastructure/postgres"
)

// mcpTokensEngine is an engine whose caller is tok_1, a live token of scopes.
func mcpTokensEngine(t *testing.T, f *tokensFake, scopes ...string) *api.Server {
	t.Helper()
	f.tokens = append(f.tokens, postgres.APIToken{ID: "tok_1", Name: "analyst", Kind: "mcp", Owner: "engine", Scopes: scopes})
	ui := api.NewUI(nil, nil, nil, nil, nil, nil, branding.Default(), slog.New(slog.DiscardHandler)).WithTokens(f)
	return mcpEngineOf(t, ui, mcpConfig(t, "name: brevis\ntools:\n  runs: true\n  tokens: true\n  tokens_write: true\n"), mcpTokens{scopes: scopes})
}

// THE SECRET IS ANSWERED BY THE CALL THAT MADE IT and by no other: creating
// and rotating say it, the list does not.
func TestMCPTokenSecretIsAnsweredOnlyWhenIssued(t *testing.T) {
	f := &tokensFake{}
	s := mcpTokensEngine(t, f, "runs", "tokens", "tokens_write")

	out, isError := mcpTool(t, s, "create_token", `{"name":"ci","kind":"gateway","owner":"intake"}`)
	if isError || out["secret"] != "brv_THE-SECRET" {
		t.Fatalf("create = %v, error %v", out, isError)
	}
	if len(f.created) != 1 || f.created[0] != "ci|gateway|intake||mcp:analyst" {
		t.Errorf("created %v; want it recorded as the token's doing", f.created)
	}
	out, isError = mcpTool(t, s, "rotate_token", `{"id":"tok_9","grace_seconds":3600}`)
	if isError || out["secret"] != "brv_NEW-SECRET" || f.grace != time.Hour {
		t.Errorf("rotate = %v, error %v, grace %s", out, isError, f.grace)
	}
	text, isError := toolText(t, rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_tokens","arguments":{}}}`))
	if isError || !strings.Contains(text, "tok_1") || strings.Contains(text, "SECRET") || strings.Contains(text, `"secret"`) {
		t.Errorf("list = %s, error %v", text, isError)
	}
}

// A TOKEN NEVER HANDS OUT MORE THAN IT HOLDS, through either call that answers
// a secret.
func TestMCPTokenCannotIssueAScopeItDoesNotHold(t *testing.T) {
	f := &tokensFake{tokens: []postgres.APIToken{
		{ID: "tok_strong", Name: "ops", Kind: "mcp", Owner: "engine", Scopes: []string{"runs", "trigger"}},
		{ID: "tok_weak", Name: "reader", Kind: "mcp", Owner: "engine", Scopes: []string{"runs"}},
	}}
	s := mcpTokensEngine(t, f, "runs", "tokens", "tokens_write")
	f.grace = -1

	for name, c := range map[string][2]string{
		"creating": {"create_token", `{"name":"x","kind":"mcp","scopes":["runs","trigger"]}`},
		"rotating": {"rotate_token", `{"id":"tok_strong","grace_seconds":0}`},
	} {
		if out, isError := mcpTool(t, s, c[0], c[1]); !isError || out["error"] != "token_scope_not_held" {
			t.Errorf("%s a stronger token = %v, error %v", name, out, isError)
		}
	}
	if len(f.created) != 0 || f.grace != -1 {
		t.Fatalf("a refused call reached the store: created %v, grace %s", f.created, f.grace)
	}

	for name, c := range map[string][2]string{
		"creating one as strong":  {"create_token", `{"name":"x","kind":"mcp","scopes":["runs"]}`},
		"rotating one as strong":  {"rotate_token", `{"id":"tok_weak","grace_seconds":0}`},
		"revoking a stronger one": {"revoke_token", `{"id":"tok_strong"}`},
	} {
		if out, isError := mcpTool(t, s, c[0], c[1]); isError {
			t.Errorf("%s was refused: %v", name, out)
		}
	}
}

// A SECRET THAT IS OVER LEAVES NO SUCCESSOR, revoked or rotated away: /mcp may
// still take it, and the table already says it is not the token's.
func TestMCPReplacedSecretManagesNoToken(t *testing.T) {
	f := &tokensFake{replaced: true, grace: -1}
	s := mcpTokensEngine(t, f, "tokens", "tokens_write")
	for tool, args := range map[string]string{
		"create_token": `{"name":"ci","kind":"gateway","owner":"intake"}`,
		"rotate_token": `{"id":"tok_1","grace_seconds":0}`,
		"revoke_token": `{"id":"tok_1"}`,
	} {
		if out, isError := mcpTool(t, s, tool, args); !isError || out["error"] != "token_not_current" {
			t.Errorf("%s = %v, error %v", tool, out, isError)
		}
	}
	if len(f.created) != 0 || f.grace != -1 {
		t.Errorf("a refused call reached the store: created %v, grace %s", f.created, f.grace)
	}
}

// Reading tokens is one scope and changing them another; and a client is told
// which calls cut somebody off.
func TestMCPTokenToolsAreSplitByScope(t *testing.T) {
	read := mcpHints(t, mcpTokensEngine(t, &tokensFake{}, "tokens"))
	if len(read) != 2 || read["list_tokens"]["readOnlyHint"] != true || read["get_token_metrics"] == nil {
		t.Errorf("the tokens scope lists %v", read)
	}
	all := mcpHints(t, mcpTokensEngine(t, &tokensFake{}, "tokens", "tokens_write"))
	if len(all) != 5 || all["rotate_token"]["destructiveHint"] != true || all["revoke_token"]["destructiveHint"] != true {
		t.Errorf("both scopes list %v", all)
	}
}

// The grace has no default: an agent that forgot it would cut a service off.
func TestMCPRotateAsksForTheGrace(t *testing.T) {
	s := mcpTokensEngine(t, &tokensFake{}, "tokens", "tokens_write")
	out := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rotate_token","arguments":{"id":"tok_9"}}}`)
	if out["error"] == nil {
		t.Errorf("accepted: %v", out)
	}
	if out, isError := mcpTool(t, s, "rotate_token", `{"id":"tok_9","grace_seconds":60}`); !isError || out["error"] != "token_invalid" {
		t.Errorf("a grace the console does not offer = %v, error %v", out, isError)
	}
}
