package gdrive

import (
	"os"
	"strings"
)

const (
	defaultAuthURL  = "https://accounts.google.com/o/oauth2/v2/auth"
	defaultTokenURL = "https://oauth2.googleapis.com/token"
	defaultAPIBase  = "https://www.googleapis.com/drive/v3"
	// ScopeReadonly can list and download the user's Drive files. drive.file
	// cannot see a library that was uploaded outside this app.
	ScopeReadonly = "https://www.googleapis.com/auth/drive.readonly"
)

// Config is the Google Cloud OAuth client used to connect a Drive account.
// Values come from the environment; the repository does not ship credentials.
type Config struct {
	ClientID     string
	ClientSecret string
	RedirectURI  string
	AuthURL      string
	TokenURL     string
	APIBase      string
}

// LoadConfig reads the OAuth client from the environment.
func LoadConfig() Config {
	return Config{
		ClientID:     strings.TrimSpace(os.Getenv("MIYABI_GDRIVE_CLIENT_ID")),
		ClientSecret: strings.TrimSpace(os.Getenv("MIYABI_GDRIVE_CLIENT_SECRET")),
		RedirectURI:  strings.TrimSpace(os.Getenv("MIYABI_GDRIVE_REDIRECT_URI")),
	}
}

func (c Config) withDefaults() Config {
	if c.AuthURL == "" {
		c.AuthURL = defaultAuthURL
	}
	if c.TokenURL == "" {
		c.TokenURL = defaultTokenURL
	}
	if c.APIBase == "" {
		c.APIBase = defaultAPIBase
	}
	return c
}

// Ready reports whether login can start. The client secret is optional for a
// public PKCE client and required by a Google "Web application" client.
func (c Config) Ready() bool {
	return strings.TrimSpace(c.ClientID) != "" && strings.TrimSpace(c.RedirectURI) != ""
}
