package gdrive

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/pan"
)

func testConfig() Config {
	return Config{ClientID: "client-id", ClientSecret: "client-secret", RedirectURI: "http://127.0.0.1:8080/api/pan/gdrive/oauth/callback"}
}

func TestBeginAuthRequiresOAuthClient(t *testing.T) {
	client := New(Config{}, nil)
	defer client.Close()
	if _, _, err := client.BeginAuth(); !domain.IsKind(err, domain.KindInvalid) {
		t.Fatalf("unconfigured login error = %v", err)
	}
}

func TestOAuthLoginExchangeAndRefresh(t *testing.T) {
	var sawVerifier, sawRefresh bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			t.Errorf("path = %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		switch form.Get("grant_type") {
		case "authorization_code":
			if form.Get("code") != "auth-code" || form.Get("code_verifier") == "" || form.Get("client_secret") != "client-secret" {
				t.Errorf("token form = %v", form)
			}
			sawVerifier = form.Get("code_verifier") != ""
			_, _ = w.Write([]byte(`{"access_token":"access","refresh_token":"refresh","expires_in":3600}`))
		case "refresh_token":
			sawRefresh = form.Get("refresh_token") == "refresh"
			_, _ = w.Write([]byte(`{"access_token":"next","expires_in":1800}`))
		default:
			t.Errorf("grant = %s", form.Get("grant_type"))
		}
	}))
	defer server.Close()

	client := NewWithBases(testConfig(), server.URL+"/auth", server.URL+"/token", server.URL)
	defer client.Close()
	authURL, state, err := client.BeginAuth()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if query.Get("scope") != ScopeReadonly || query.Get("code_challenge_method") != "S256" || query.Get("state") != state {
		t.Fatalf("auth query = %v", query)
	}
	if tokens, loginState, err := client.PollAuth(state); err != nil || loginState != pan.LoginWaiting || tokens.AccessToken != "" {
		t.Fatalf("poll before consent = %+v %s %v", tokens, loginState, err)
	}
	if err := client.CompleteAuth(context.Background(), state, "auth-code", ""); err != nil {
		t.Fatal(err)
	}
	tokens, loginState, err := client.PollAuth(state)
	if err != nil || loginState != pan.LoginAuthorized || tokens.AccessToken != "access" || tokens.RefreshToken != "refresh" {
		t.Fatalf("poll after consent = %+v %s %v", tokens, loginState, err)
	}
	if !sawVerifier {
		t.Fatal("token exchange omitted PKCE verifier")
	}
	next, err := client.RefreshToken(context.Background(), "refresh")
	if err != nil || next.AccessToken != "next" || next.RefreshToken != "refresh" || !sawRefresh {
		t.Fatalf("refresh = %+v %v saw=%v", next, err, sawRefresh)
	}
}

func TestListAccountDownloadAndOfflineUnsupported(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer access" {
			t.Errorf("authorization = %q", got)
		}
		switch {
		case r.URL.Path == "/about":
			_, _ = w.Write([]byte(`{"user":{"permissionId":"perm-1","displayName":"Ada","emailAddress":"ada@example.com"},"storageQuota":{"limit":"1000","usage":"250"}}`))
		case r.URL.Path == "/drives" && r.URL.Query().Get("pageSize") == "100":
			_, _ = w.Write([]byte(`{"drives":[{"id":"shared-1","name":"Studio"}]}`))
		case r.URL.Path == "/drives/folder-1":
			http.NotFound(w, r)
		case r.URL.Path == "/files/folder-1":
			_, _ = w.Write([]byte(`{"id":"folder-1","name":"Movies","mimeType":"application/vnd.google-apps.folder","parents":["root"]}`))
		case r.URL.Path == "/files":
			if !strings.Contains(r.URL.Query().Get("q"), "'folder-1' in parents") {
				t.Errorf("query = %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"files":[
				{"id":"dir-2","name":"More","mimeType":"application/vnd.google-apps.folder","parents":["folder-1"]},
				{"id":"vid-1","name":"ABP-001.mp4","mimeType":"video/mp4","size":"2048","md5Checksum":"abc","parents":["folder-1"],"modifiedTime":"2026-01-02T03:04:05Z"},
				{"id":"doc-1","name":"Notes","mimeType":"application/vnd.google-apps.document","parents":["folder-1"]}
			]}`))
		case r.URL.Path == "/files/vid-1" && r.URL.Query().Get("alt") == "media":
			if r.Header.Get("Range") != "bytes=0-3" {
				t.Errorf("range = %q", r.Header.Get("Range"))
			}
			w.Header().Set("Content-Range", "bytes 0-3/4")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("data"))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewWithBases(testConfig(), server.URL, server.URL, server.URL)
	defer client.Close()

	account, err := client.Account(context.Background(), "access")
	if err != nil || account.ID != "perm-1" || account.Name != "Ada" || account.Space.Used.Bytes != 250 {
		t.Fatalf("account = %+v %v", account, err)
	}
	page, err := client.List(context.Background(), "access", "folder-1", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Files) != 2 || page.Files[0].Name != "More" || !page.Files[0].IsDirectory || page.Files[1].PickCode != "vid-1" || page.Files[1].Size != 2048 {
		t.Fatalf("files = %+v", page.Files)
	}
	if len(page.Path) < 2 || page.Path[0].ID != "0" || page.Path[len(page.Path)-1].ID != "folder-1" {
		t.Fatalf("path = %+v", page.Path)
	}
	info, err := client.ResolveDirectory(context.Background(), "access", "folder-1")
	if err != nil || info.Name != "Movies" {
		t.Fatalf("resolve = %+v %v", info, err)
	}
	address, err := client.DownloadURL(context.Background(), "access", "vid-1", "")
	if err != nil || !strings.Contains(address, "/files/vid-1?") || !strings.Contains(address, "alt=media") {
		t.Fatalf("download url = %q %v", address, err)
	}
	body, err := client.ReadMetadata(context.Background(), "access", "vid-1", 4)
	if err != nil || string(body) != "data" {
		t.Fatalf("metadata = %q %v", body, err)
	}
	if _, err := client.PlayURL(context.Background(), "access", "vid-1", ""); err != pan.ErrTranscodeUnavailable {
		t.Fatalf("play url error = %v", err)
	}
	if _, err := client.AddOffline(context.Background(), "access", "magnet:?xt=urn:btih:00", "folder-1"); !domain.IsKind(err, domain.KindInvalid) {
		t.Fatalf("offline error = %v", err)
	}
	if _, err := client.OpenMedia(context.Background(), http.MethodGet, address, nil); !domain.IsKind(err, domain.KindUnauthorized) {
		t.Fatalf("unauthenticated media error = %v", err)
	}
}

func TestRootListIncludesSharedDrives(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/files":
			if !strings.Contains(r.URL.Query().Get("q"), "'root' in parents") {
				t.Errorf("query = %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"files":[{"id":"folder-1","name":"Movies","mimeType":"application/vnd.google-apps.folder","parents":["root"]}]}`))
		case "/drives":
			_, _ = w.Write([]byte(`{"drives":[{"id":"shared-1","name":"Studio"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewWithBases(testConfig(), server.URL, server.URL, server.URL)
	defer client.Close()
	page, err := client.List(context.Background(), "access", "0", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Files) != 2 || page.Files[0].ID != "shared-1" || page.Files[1].ID != "folder-1" {
		raw, _ := json.Marshal(page.Files)
		t.Fatalf("root files = %s", raw)
	}
}

func TestDeniedConsentCancelsLogin(t *testing.T) {
	client := NewWithBases(testConfig(), "http://auth.example", "http://token.example", "http://api.example")
	defer client.Close()
	_, state, err := client.BeginAuth()
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CompleteAuth(context.Background(), state, "", "access_denied"); err != nil {
		t.Fatal(err)
	}
	_, loginState, err := client.PollAuth(state)
	if err != nil || loginState != pan.LoginCanceled {
		t.Fatalf("state = %s %v", loginState, err)
	}
}
