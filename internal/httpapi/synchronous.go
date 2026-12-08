package httpapi

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/store"
)

func synchronousStart(p *auth.Principal, key, scope, resource string, reveal bool) store.SynchronousStart {
	fingerprint := sha256.Sum256([]byte(scope + "\x00" + resource))
	identity := "sync-implicit:" + hex.EncodeToString(fingerprint[:])
	if key != "" {
		digest := sha256.Sum256([]byte(key))
		identity = "sync:" + hex.EncodeToString(digest[:])
	}
	if reveal {
		fingerprint = sha256.Sum256([]byte(scope + "\x00" + resource + "\x00reveal"))
	}
	return store.SynchronousStart{
		StartIdentity: store.StartIdentity{
			WorkspaceID: p.WorkspaceID, Actor: string(p.Kind) + ":" + p.ActorID(), Key: identity, RequestHash: fingerprint[:],
		},
		ActorKind: string(p.Kind), ActorID: p.ActorID(), SessionID: p.SessionID, Scope: scope, Reveal: reveal,
	}
}
