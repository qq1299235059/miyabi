package drive

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/gdrive"
	"github.com/ppxb/miyabi/internal/pan"
)

func TestGDriveLoginCompletesAfterOAuthCallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			body, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(body))
			if form.Get("grant_type") != "authorization_code" || form.Get("code") != "auth-code" {
				t.Errorf("token form = %v", form)
			}
			_, _ = w.Write([]byte(`{"access_token":"access","refresh_token":"refresh","expires_in":3600}`))
		case "/about":
			_, _ = w.Write([]byte(`{"user":{"permissionId":"drive-user","displayName":"Ada"},"storageQuota":{"limit":"10","usage":"1"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	store, err := database.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	client := gdrive.NewWithBases(gdrive.Config{
		ClientID: "client", ClientSecret: "secret", RedirectURI: "http://127.0.0.1/callback",
	}, server.URL, server.URL+"/token", server.URL)
	d := newDrive(store.Client, map[string]*storageProvider{ProviderGDrive: newGDriveProvider(client)})
	t.Cleanup(d.Close)

	session, err := d.BeginLogin(context.Background(), ProviderGDrive)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(session.QRCodeURL)
	if err != nil || parsed.Query().Get("state") == "" {
		t.Fatalf("auth url = %q %v", session.QRCodeURL, err)
	}
	status, err := d.LoginStatus(context.Background(), ProviderGDrive, session.ID)
	if err != nil || status.State != pan.LoginWaiting {
		t.Fatalf("waiting status = %+v %v", status, err)
	}
	if err := d.CompleteGDriveOAuth(context.Background(), parsed.Query().Get("state"), "auth-code", ""); err != nil {
		t.Fatal(err)
	}
	status, err = d.LoginStatus(context.Background(), ProviderGDrive, session.ID)
	if err != nil || status.State != pan.LoginAuthorized || status.AccountID != "drive-user" {
		t.Fatalf("authorized status = %+v %v", status, err)
	}
	record, err := d.accountRecord(context.Background(), "drive-user")
	if err != nil || record.Provider != ProviderGDrive || record.Tokens.RefreshToken != "refresh" {
		t.Fatalf("stored account = %+v %v", record, err)
	}
}

func TestGDriveLoginRequiresOAuthClient(t *testing.T) {
	d := newDrive(nil, map[string]*storageProvider{ProviderGDrive: newGDriveProvider(gdrive.New(gdrive.Config{}, nil))})
	t.Cleanup(d.Close)
	if _, err := d.BeginLogin(context.Background(), ProviderGDrive); err == nil {
		t.Fatal("expected login to fail without an OAuth client")
	}
}
