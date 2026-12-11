package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"

	"brevis.sh/brevis/internal/infrastructure/postgres"
)

// EngineTokenID is the id of the engine's own entry in the key list a
// service syncs. It is no row of api_tokens: nobody minted it, and nobody
// can revoke it but by changing BREVIS_INTERNAL_TOKEN.
const EngineTokenID = "engine"

// EngineTenant is the tenant the engine's calls read as when the operator
// named none (BREVIS_ENDPOINTS_TENANT). With it the engine only calls
// endpoints declared `tenant: none`, whose SQL never reads the tenant.
const EngineTenant = "engine"

// CallCredential is the bearer the ENGINE presents to a service it calls:
// HMAC-SHA256(BREVIS_INTERNAL_TOKEN, "call|" + kind + "|" + owner) in hex.
//
// THE OTHER DIRECTION OF SyncCredential, AND NEVER THE SAME VALUE: that one
// is what a service presents to the engine. Both come from the one root the
// installation already shares, so nobody mints a key in the console and
// copies it into the engine's environment, where it would drift from the
// list the engine itself serves.
func CallCredential(internalToken, kind, owner string) string {
	m := hmac.New(sha256.New, []byte(internalToken))
	m.Write([]byte("call|" + kind + "|" + owner))
	return hex.EncodeToString(m.Sum(nil))
}

// EngineCalls says which services the engine calls with its own credential
// (CallCredential) instead of a key somebody set: the caller built the
// clients, so it knows. EndpointsTenant is the tenant those calls read as on
// a brevis-sql-api; empty is none named.
type EngineCalls struct {
	Endpoints, Gateways bool
	EndpointsTenant     string
}

// WithEngineCalls makes the token sync hand each such service the hash of
// the engine's credential for it, beside the tokens minted in the console.
// Without BREVIS_INTERNAL_TOKEN there is no sync and nothing to derive from.
func (u *UI) WithEngineCalls(c EngineCalls) *UI {
	u.engineCalls = c
	return u
}

// engineEntry is the engine's own entry in owner's key list: the hash of the
// credential it calls that service with, as a service checks any key. ok is
// false for a service the engine does not call, or calls with a key
// somebody set.
func (u *UI) engineEntry(kind, owner string) (postgres.TokenHash, bool) {
	if u.internalToken == "" {
		return postgres.TokenHash{}, false
	}
	e := postgres.TokenHash{ID: EngineTokenID}
	switch kind {
	case syncKindAPI:
		if !u.engineCalls.Endpoints || u.calls == nil || !u.calls.Configured(owner) {
			return e, false
		}
		e.Tenant = u.engineCalls.EndpointsTenant
		if e.Tenant == "" {
			e.Tenant = EngineTenant
		}
	case syncKindGate:
		// A gateway's key has no tenant: its events carry their own.
		if !u.engineCalls.Gateways || u.sends == nil || !u.sends.Configured(owner) {
			return e, false
		}
	default:
		return e, false
	}
	e.Hash = sha256.Sum256([]byte(CallCredential(u.internalToken, kind, owner)))
	return e, true
}

// withEngineEntry is the list a service is answered and the version that
// names it. The engine's entry is not in the table, so the table's version
// cannot name it: the answer's version folds it in, and a replica that holds
// that version holds the table's too.
func withEngineEntry(version string, hashes []postgres.TokenHash, e postgres.TokenHash) (string, []postgres.TokenHash) {
	sum := sha256.Sum256([]byte(version + "|" + e.ID + "|" + hex.EncodeToString(e.Hash[:]) + "|" + e.Tenant))
	return hex.EncodeToString(sum[:]), append(append([]postgres.TokenHash{}, hashes...), e)
}

// keyedCalls says whether the engine may call an endpoint declared
// `tenant: key`. With a key somebody set, the tenant is that key's. With its
// own credential, only when the operator named the tenant to read as:
// otherwise every such endpoint would filter by a tenant that has no rows
// and answer an empty 200, which reads as a right answer.
func (u *UI) keyedCalls() bool {
	return !u.engineCalls.Endpoints || u.engineCalls.EndpointsTenant != ""
}

// codeEngineKeyRefused is what an answer carries when the service turned the
// ENGINE's key away.
const codeEngineKeyRefused = "engine_key_refused"

// engineKeyRefused names a 401 from a service the engine called as the
// installation's fault, and says so in the log once per service until a call
// is accepted again. The caller presented no key of its own to that service:
// the engine did, so "unauthorized" is never the agent's or the operator's
// token being wrong.
func (u *UI) engineKeyRefused(kind, owner string, status int) string {
	key := kind + "/" + owner
	if status != http.StatusUnauthorized {
		u.refusedKeys.Delete(key)
		return ""
	}
	if _, said := u.refusedKeys.LoadOrStore(key, true); !said {
		derived := (kind == syncKindAPI && u.engineCalls.Endpoints) || (kind == syncKindGate && u.engineCalls.Gateways)
		if derived {
			u.log.Warn("a service refused the engine's own credential: it has not synced its key list from this engine yet, "+
				"or it does not take it from here (listen.auth.tokens_from); every call the engine makes to it fails until it does",
				"kind", kind, "owner", owner)
		} else {
			u.log.Warn("a service refused the key the engine was given for it (BREVIS_ENDPOINTS_KEY or BREVIS_GATEWAY_KEY): "+
				"it was revoked, rotated or never in that service's list; unset it to let the engine use its own credential",
				"kind", kind, "owner", owner)
		}
	}
	return codeEngineKeyRefused
}
