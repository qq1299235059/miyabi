package drive

import (
	"context"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/gdrive"
	"github.com/ppxb/miyabi/internal/pan"
)

const gdriveLoginLifetime = 10 * time.Minute

type gdriveLoginClient interface {
	Client
	BeginAuth() (string, string, error)
	PollAuth(string) (pan.Tokens, pan.LoginState, error)
	CompleteAuth(context.Context, string, string, string) error
}

func newGDriveProvider(client gdriveLoginClient) *storageProvider {
	begin := func(context.Context) (loginStart, error) {
		authURL, state, err := client.BeginAuth()
		if err != nil {
			return loginStart{}, err
		}
		poll := func(context.Context, func() bool) (pan.Tokens, pan.LoginState, error) {
			return client.PollAuth(state)
		}
		return loginStart{qrCode: authURL, lifetime: gdriveLoginLifetime, poll: poll}, nil
	}
	return &storageProvider{client: client, name: "Google Drive", begin: begin}
}

// CompleteGDriveOAuth finishes the browser redirect for a pending Drive login.
func (d *Drive) CompleteGDriveOAuth(ctx context.Context, state, code, authError string) error {
	provider := d.providers[ProviderGDrive]
	if provider == nil {
		return domain.E(domain.KindInvalid, "Google Drive 未配置", nil)
	}
	client, ok := provider.client.(gdriveLoginClient)
	if !ok {
		return domain.E(domain.KindInvalid, "Google Drive 未配置", nil)
	}
	return client.CompleteAuth(ctx, state, code, authError)
}

// GDriveConfigured reports whether the process has an OAuth client for Drive login.
func (d *Drive) GDriveConfigured() bool {
	provider := d.providers[ProviderGDrive]
	if provider == nil {
		return false
	}
	client, ok := provider.client.(*gdrive.Client)
	return ok && client.Configured()
}
