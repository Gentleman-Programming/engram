package cloudstore

import "testing"

func TestOwnedTokenAuditUsesIssuedID(t *testing.T) {
	cs := openIsolatedCloudStore(t)
	ctx := t.Context()
	user, err := cs.CreateHumanUser(ctx, CreateHumanUserParams{Username: "owner", Email: "owner@example.test", DisplayName: "Owner", Role: PrincipalRoleMember})
	if err != nil {
		t.Fatal(err)
	}
	id := user.PrincipalID
	token, err := cs.CreatePrincipalTokenWithAudit(ctx, CreatePrincipalTokenParams{PrincipalID: id, CreatedByPrincipalID: id, TokenPrefix: "egc_live_", TokenHash: "test-hash", Name: "laptop"}, AuthAuditEvent{ActorPrincipalID: id, ActorSource: "managed_web", TargetPrincipalID: id, Action: "token.create", Outcome: "success"})
	if err != nil {
		t.Fatal(err)
	}
	events, err := cs.ListAuthAuditEvents(ctx, AuthAuditQuery{Limit: 10})
	if err != nil || len(events) != 1 || len(events[0].Metadata) != 1 || events[0].Metadata["id"] != token.ID {
		t.Fatalf("expected only issued ID in audit: %v", err)
	}
}
