package httpapi

import (
	"context"
	"net/http"

	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (s *Server) registerDestinationAttestation() {
	perm := perm(api.RoleAdmin, "destinations:verify")
	const path = "/destinations/{id}/operator-attestation"
	const tag = "Destinations"
	type attestIn struct {
		IDIn
		Body struct {
			Evidence string `json:"evidence" maxLength:"16384" doc:"Operator-signed JSON envelope with base64 payload and signature."`
		}
	}
	regAtomic(s, http.MethodPut, path, "attest-destination", tag, "Install an operator proof for destination tests", perm,
		func(ctx context.Context, in *attestIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if p.IsDemo || !p.HasScope("destinations:read") {
				return nil, errForbidden("Attestation requires read access to the destination.")
			}
			if _, err := s.store.GetDestination(ctx, p.WorkspaceID, in.ID, s.requireVerified()); err != nil {
				return nil, s.mapStoreErr(err, "destination")
			}
			var proof store.DestinationAttestation
			if err := db.VerifySignedDocument([]byte(in.Body.Evidence), s.cfg.DestinationAttestationKey, &proof); err != nil ||
				proof.WorkspaceID != p.WorkspaceID || proof.ID != in.ID || proof.Protocol != "http" || proof.Action != "destination.test" ||
				!ids.Valid(proof.Generation) || s.cfg.SelfReturnEndpoint(proof.URL) != "" {
				return nil, errInvalid("evidence", "Supply a signed operator proof for this destination and action.")
			}
			if _, err := s.outbound.Policy().CheckURL(proof.URL); err != nil {
				return nil, s.mapStoreErr(err, "attested destination")
			}
			if err := s.store.AttestDestination(ctx, proof); err != nil {
				return nil, s.mapStoreErr(err, "current destination binding")
			}
			if err := s.audit(ctx, "destination.attest", "destination", in.ID, map[string]any{"revision": proof.Revision, "action": proof.Action}); err != nil {
				return nil, err
			}
			s.invalidateRoutesOf(ctx, p.WorkspaceID, in.ID)
			return nil, nil
		}, status(http.StatusNoContent))
	regAtomic(s, http.MethodDelete, path, "revoke-destination-attestation", tag, "Revoke an operator destination proof", perm,
		func(ctx context.Context, in *IDIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if p.IsDemo || !p.HasScope("destinations:read") {
				return nil, errForbidden("Revoking an attestation requires read access to the destination.")
			}
			if err := s.store.RevokeDestinationAttestation(ctx, p.WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "operator proof")
			}
			if err := s.audit(ctx, "destination.revoke_attestation", "destination", in.ID, nil); err != nil {
				return nil, err
			}
			s.invalidateRoutesOf(ctx, p.WorkspaceID, in.ID)
			return nil, nil
		}, status(http.StatusNoContent))
}
