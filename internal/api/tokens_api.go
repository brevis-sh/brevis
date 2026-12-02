package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"brevis.sh/brevis/internal/auth"
	"brevis.sh/brevis/internal/infrastructure/postgres"
)

// TokensStore is what the Tokens page reads and writes: the bearer tokens of
// the gateways and SQL APIs, and what each replica reports having loaded.
type TokensStore interface {
	List(ctx context.Context) ([]postgres.APIToken, error)
	Syncs(ctx context.Context) ([]postgres.TokenSync, error)
	Targets(ctx context.Context) (gateway, endpoints, tenants []string, err error)
	Active(ctx context.Context, kind, owner string) (string, []postgres.TokenHash, error)
	Create(ctx context.Context, name, kind, owner, tenant, actor string) (postgres.APIToken, string, error)
	Rotate(ctx context.Context, id string, grace time.Duration, actor string) (postgres.APIToken, string, error)
	Revoke(ctx context.Context, id, actor string) error
	Sync(ctx context.Context, s postgres.TokenSync, used []string) error
}

// WithTokens turns on the Tokens page's API.
func (u *UI) WithTokens(s TokensStore) *UI {
	u.tokens = s
	return u
}

// WithInternalToken sets the bearer that /api/internal/tokens asks for; empty
// leaves that endpoint off.
func (u *UI) WithInternalToken(token string) *UI {
	u.internalToken = token
	return u
}

// staleAfter is how long a replica may be silent before the console says so: a
// replica asks for its tokens every few seconds.
const staleAfter = 2 * time.Minute

// goneAfter is when a replica that stopped asking is a pod that was replaced,
// not one that is slow: api_token_syncs keeps its row, and it must not hold a
// revoke "pending" for good.
const goneAfter = 10 * time.Minute

// tokenTenant is what a tenant may be on an endpoints token: it ends up in a
// header and a SQL parameter of the API that serves it.
var tokenTenant = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// graceChoices are the overlaps a rotation offers, in seconds.
var graceChoices = map[int]bool{0: true, 3600: true, 86400: true, 604800: true}

type tokenView struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Kind          string     `json:"kind"`
	Owner         string     `json:"owner"`
	Tenant        string     `json:"tenant"`
	Prefix        string     `json:"prefix"`
	CreatedAt     time.Time  `json:"createdAt"`
	RotatedAt     *time.Time `json:"rotatedAt"`
	RevokedAt     *time.Time `json:"revokedAt"`
	LastUsedAt    *time.Time `json:"lastUsedAt"`
	PreviousUntil *time.Time `json:"previousUntil"`
	// Pending is the replicas of this token's service that have not loaded
	// its current set yet: where a revoke is not in force.
	Pending []string `json:"pending"`
}

type syncView struct {
	Kind     string    `json:"kind"`
	Owner    string    `json:"owner"`
	Instance string    `json:"instance"`
	Version  string    `json:"version"`
	SeenAt   time.Time `json:"seenAt"`
	Stale    bool      `json:"stale"`
}

func toTokenView(t postgres.APIToken, pending []string) tokenView {
	if pending == nil {
		pending = []string{}
	}
	return tokenView{t.ID, t.Name, t.Kind, t.Owner, t.Tenant, t.Prefix, t.CreatedAt,
		t.RotatedAt, t.RevokedAt, t.LastUsedAt, t.PreviousUntil, pending}
}

func (u *UI) registerTokensAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tokens", u.tokensList)
	mux.HandleFunc("POST /api/tokens", u.tokensCreate)
	mux.HandleFunc("POST /api/tokens/{id}/rotate", u.tokensRotate)
	mux.HandleFunc("POST /api/tokens/{id}/revoke", u.tokensRevoke)
	mux.HandleFunc("POST /api/internal/tokens", u.tokensSync)
}

// tokensOperator is who is asking, or the refusal already written. An open
// console has nobody to name in the audit trail, and its tokens would be
// anyone's to mint.
func (u *UI) tokensOperator(w http.ResponseWriter, r *http.Request) (string, bool) {
	if u.tokens == nil {
		fail(w, http.StatusNotFound, codeNotFound)
		return "", false
	}
	op := auth.OperatorOf(r.Context())
	if op == "" {
		fail(w, http.StatusForbidden, codeTokensNeedLogin)
		return "", false
	}
	return op, true
}

// tokensBody decodes a mutation's body as strictly as the login's: one JSON
// object, no unknown field, 8 KiB at most.
func tokensBody(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLoginBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		fail(w, http.StatusBadRequest, codeMalformedRequest)
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		fail(w, http.StatusBadRequest, codeMalformedRequest)
		return false
	}
	return true
}

func (u *UI) tokensList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, ok := u.tokensOperator(w, r); !ok {
		return
	}
	ctx := r.Context()
	toks, err := u.tokens.List(ctx)
	var syncs []postgres.TokenSync
	if err == nil {
		syncs, err = u.tokens.Syncs(ctx)
	}
	var gateways, endpoints, tenants []string
	if err == nil {
		gateways, endpoints, tenants, err = u.tokens.Targets(ctx)
	}
	if err != nil {
		u.log.Error("listing the API tokens", "error", err)
		fail(w, http.StatusInternalServerError, codeUnavailable)
		return
	}
	now := time.Now()
	live := syncs[:0:0]
	for _, s := range syncs {
		if now.Sub(s.SeenAt) <= goneAfter {
			live = append(live, s)
		}
	}
	syncs = live
	sv := make([]syncView, 0, len(syncs))
	for _, s := range syncs {
		sv = append(sv, syncView{s.Kind, s.Owner, s.Instance, s.Version, s.SeenAt, now.Sub(s.SeenAt) > staleAfter})
	}
	current := map[string]string{} // kind/owner -> the version a replica should hold
	tv := make([]tokenView, 0, len(toks))
	for _, t := range toks {
		k := t.Kind + "/" + t.Owner
		v, seen := current[k]
		if !seen {
			if v, _, err = u.tokens.Active(ctx, t.Kind, t.Owner); err != nil {
				u.log.Error("reading the active API tokens", "kind", t.Kind, "owner", t.Owner, "error", err)
				fail(w, http.StatusInternalServerError, codeUnavailable)
				return
			}
			current[k] = v
		}
		var pending []string
		for _, s := range syncs {
			if s.Kind == t.Kind && s.Owner == t.Owner && s.Version != v {
				pending = append(pending, s.Instance)
			}
		}
		tv = append(tv, toTokenView(t, pending))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tokens":  tv,
		"syncs":   sv,
		"targets": map[string][]string{"gateway": nonNil(gateways), "endpoints": nonNil(endpoints)},
		"tenants": nonNil(tenants),
	})
}

type createTokenRequest struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Owner  string `json:"owner"`
	Tenant string `json:"tenant"`
}

// valid says whether the request names a token the store may make. A gateway
// token has no tenant (its events carry their own); an endpoints token is
// always one tenant's.
func (c createTokenRequest) valid() bool {
	if n := utf8.RuneCountInString(c.Name); strings.TrimSpace(c.Name) == "" || n > 80 || c.Owner == "" {
		return false
	}
	switch c.Kind {
	case "gateway":
		return c.Tenant == ""
	case "endpoints":
		return tokenTenant.MatchString(c.Tenant)
	}
	return false
}

func (u *UI) tokensCreate(w http.ResponseWriter, r *http.Request) {
	op, ok := u.tokensOperator(w, r)
	if !ok || !guardSession(w, r) {
		return
	}
	var req createTokenRequest
	if !tokensBody(w, r, &req) {
		return
	}
	if !req.valid() {
		fail(w, http.StatusBadRequest, codeTokenInvalid)
		return
	}
	tok, secret, err := u.tokens.Create(r.Context(), strings.TrimSpace(req.Name), req.Kind, req.Owner, req.Tenant, op)
	if err != nil {
		u.log.Error("creating an API token", "kind", req.Kind, "owner", req.Owner, "error", err)
		fail(w, http.StatusInternalServerError, codeUnavailable)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": toTokenView(tok, nil), "secret": secret})
}

func (u *UI) tokensRotate(w http.ResponseWriter, r *http.Request) {
	op, ok := u.tokensOperator(w, r)
	if !ok || !guardSession(w, r) {
		return
	}
	var req struct {
		GraceSeconds int `json:"graceSeconds"`
	}
	if !tokensBody(w, r, &req) {
		return
	}
	if !graceChoices[req.GraceSeconds] {
		fail(w, http.StatusBadRequest, codeTokenInvalid)
		return
	}
	tok, secret, err := u.tokens.Rotate(r.Context(), r.PathValue("id"), time.Duration(req.GraceSeconds)*time.Second, op)
	if u.tokenFailed(w, err, "rotating") {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": toTokenView(tok, nil), "secret": secret})
}

func (u *UI) tokensRevoke(w http.ResponseWriter, r *http.Request) {
	op, ok := u.tokensOperator(w, r)
	if !ok || !guardSession(w, r) {
		return
	}
	id := r.PathValue("id")
	if u.tokenFailed(w, u.tokens.Revoke(r.Context(), id, op), "revoking") {
		return
	}
	// The token as the list shows it, so the page needs no second read.
	toks, err := u.tokens.List(r.Context())
	if err != nil {
		u.log.Error("reading the revoked API token", "error", err)
		fail(w, http.StatusInternalServerError, codeUnavailable)
		return
	}
	for _, t := range toks {
		if t.ID == id {
			writeJSON(w, http.StatusOK, map[string]any{"token": toTokenView(t, nil)})
			return
		}
	}
	fail(w, http.StatusNotFound, codeTokenNotFound)
}

// tokenFailed answers a store's failure as its code and says whether it did.
func (u *UI) tokenFailed(w http.ResponseWriter, err error, doing string) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, postgres.ErrTokenNotFound):
		fail(w, http.StatusNotFound, codeTokenNotFound)
	case errors.Is(err, postgres.ErrTokenRevoked):
		fail(w, http.StatusConflict, codeTokenRevoked)
	default:
		u.log.Error(doing+" an API token", "error", err)
		fail(w, http.StatusInternalServerError, codeUnavailable)
	}
	return true
}
