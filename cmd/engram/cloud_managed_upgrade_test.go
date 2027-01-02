package main

import (
	"context"
	"errors"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

type bootstrapState struct {
	done       bool
	prepared   string
	lookupErr  error
	principals []cloudstore.Principal
}

func (s bootstrapState) DashboardBootstrapped(context.Context) (bool, error) {
	return s.done, nil
}

func (s bootstrapState) PreparedDashboardAdmin(context.Context) (string, error) {
	return s.prepared, s.lookupErr
}

func (s bootstrapState) ListPrincipals(context.Context) ([]cloudstore.Principal, error) {
	return s.principals, nil
}

func TestCloudBootstrapUpgrade(t *testing.T) {
	admins := []cloudstore.Principal{{Role: cloudstore.PrincipalRoleAdmin, Enabled: true}}
	prepared := bootstrapState{prepared: "alice", principals: admins}
	lookupErr := errors.New("preparation unavailable")
	for _, tc := range []struct {
		name    string
		mode    cloud.AuthMode
		state   bootstrapState
		token   string
		wantErr string
	}{
		{"private rehearsal", cloud.AuthManaged, prepared, "", ""},
		{"no second bootstrap", cloud.AuthManaged, prepared, managedBootstrapToken, "prepared administrator requires ENGRAM_CLOUD_BOOTSTRAP_TOKEN to be unset"},
		{"lookup failure cannot enable setup", cloud.AuthManaged, bootstrapState{lookupErr: lookupErr}, managedBootstrapToken, "check prepared dashboard administrator: preparation unavailable"},
		{"unprepared administrator", cloud.AuthManaged, bootstrapState{principals: admins}, managedBootstrapToken, "managed bootstrap unavailable: administrator already exists"},
		{"legacy rollback", cloud.AuthLegacy, prepared, "", ""},
		{"legacy after cutover", cloud.AuthLegacy, bootstrapState{done: true}, "", "dashboard enrollment completed: ENGRAM_CLOUD_AUTH_MODE=managed required"},
		{"managed after cutover", cloud.AuthManaged, bootstrapState{done: true, lookupErr: lookupErr}, managedBootstrapToken, ""},
		{"new installation", cloud.AuthManaged, bootstrapState{}, managedBootstrapToken, ""},
		{"missing initial token", cloud.AuthManaged, bootstrapState{}, "", "initial managed setup requires ENGRAM_CLOUD_BOOTSTRAP_TOKEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cloud.Config{AuthMode: tc.mode, BootstrapToken: tc.token}
			err := checkCloudBootstrap(t.Context(), tc.state, &cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("startup error = %v, want %q", err, tc.wantErr)
			}
			wantToken := tc.token
			if tc.state.done && tc.mode == cloud.AuthManaged {
				wantToken = ""
			}
			if cfg.BootstrapToken != wantToken {
				t.Fatal("unexpected bootstrap credential change")
			}
		})
	}
}
