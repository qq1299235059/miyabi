// Package gdrive implements Google Drive as a Miyabi storage provider.
// Login uses the OAuth authorization-code flow with PKCE. Google's limited-input
// device flow does not allow the drive.readonly scope needed to scan an
// existing library, so this client does not use that flow.
package gdrive

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/netx"
	"github.com/ppxb/miyabi/internal/pan"
)

const (
	folderMIME     = "application/vnd.google-apps.folder"
	rootID         = "0"
	driveRootAlias = "root"
	listPageSize   = 1000
	maxListPages   = 50
	listCacheTTL   = 30 * time.Second
	loginLifetime  = 10 * time.Minute
)

// Client implements the storage-provider calls for Google Drive.
type Client struct {
	http     *http.Client
	media    *http.Client
	config   Config
	authURL  string
	tokenURL string
	apiBase  string

	mu      sync.Mutex
	pending map[string]*pendingLogin
	lists   map[string]listCacheEntry
}

type pendingLogin struct {
	verifier  string
	expiresAt time.Time
	tokens    *pan.Tokens
	state     pan.LoginState
}

type listCacheEntry struct {
	files     []pan.File
	path      []pan.Directory
	fetchedAt time.Time
}

type fileWire struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	MIMEType     string   `json:"mimeType"`
	Size         string   `json:"size"`
	MD5          string   `json:"md5Checksum"`
	Parents      []string `json:"parents"`
	ModifiedTime string   `json:"modifiedTime"`
	CreatedTime  string   `json:"createdTime"`
	DriveID      string   `json:"driveId"`
	Trashed      bool     `json:"trashed"`
}

// New creates a production client. Drive requests follow the upstream proxy,
// because Google endpoints are often reached through one.
func New(cfg Config, proxy *netx.ProxyManager) *Client {
	return newClient(cfg, proxy)
}

// NewWithBases points the client at local test servers.
func NewWithBases(cfg Config, authURL, tokenURL, apiBase string) *Client {
	cfg.AuthURL = authURL
	cfg.TokenURL = tokenURL
	cfg.APIBase = apiBase
	return newClient(cfg, nil)
}

func newClient(cfg Config, proxy *netx.ProxyManager) *Client {
	cfg = cfg.withDefaults()
	api, media := pan.NewHTTPClients(proxy)
	return &Client{
		http:     api,
		media:    media,
		config:   cfg,
		authURL:  cfg.AuthURL,
		tokenURL: cfg.TokenURL,
		apiBase:  strings.TrimRight(cfg.APIBase, "/"),
		pending:  make(map[string]*pendingLogin),
		lists:    make(map[string]listCacheEntry),
	}
}

func (c *Client) Close() {
	c.http.CloseIdleConnections()
	c.media.CloseIdleConnections()
}

// Configured reports whether an OAuth client id and redirect URI are set.
func (c *Client) Configured() bool { return c.config.Ready() }

// BeginAuth starts an authorization-code login and returns the Google consent URL.
func (c *Client) BeginAuth() (authURL, state string, err error) {
	if !c.config.Ready() {
		return "", "", domain.E(domain.KindInvalid, "尚未配置 Google Drive OAuth 客户端，请设置 MIYABI_GDRIVE_CLIENT_ID 和 MIYABI_GDRIVE_REDIRECT_URI", nil)
	}
	state, err = randomURL(24)
	if err != nil {
		return "", "", err
	}
	verifier, err := randomURL(48)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	query := url.Values{
		"client_id":              {c.config.ClientID},
		"redirect_uri":           {c.config.RedirectURI},
		"response_type":          {"code"},
		"scope":                  {ScopeReadonly},
		"state":                  {state},
		"code_challenge":         {challenge},
		"code_challenge_method":  {"S256"},
		"access_type":            {"offline"},
		"prompt":                 {"consent"},
		"include_granted_scopes": {"true"},
	}
	c.mu.Lock()
	c.pending[state] = &pendingLogin{verifier: verifier, expiresAt: time.Now().Add(loginLifetime), state: pan.LoginWaiting}
	c.mu.Unlock()
	return c.authURL + "?" + query.Encode(), state, nil
}

// CompleteAuth exchanges the redirect code for tokens bound to state.
func (c *Client) CompleteAuth(ctx context.Context, state, code, authError string) error {
	state = strings.TrimSpace(state)
	c.mu.Lock()
	pending := c.pending[state]
	c.mu.Unlock()
	if pending == nil || time.Now().After(pending.expiresAt) {
		return domain.E(domain.KindInvalid, "Google Drive 登录会话无效或已过期", nil)
	}
	if authError != "" {
		c.finishPending(state, pan.LoginCanceled, nil)
		if authError == "access_denied" {
			return nil
		}
		return domain.E(domain.KindUpstream, "Google 授权失败："+authError, nil)
	}
	if strings.TrimSpace(code) == "" {
		return domain.E(domain.KindInvalid, "Google 授权未返回代码", nil)
	}
	form := url.Values{
		"client_id":     {c.config.ClientID},
		"code":          {code},
		"code_verifier": {pending.verifier},
		"grant_type":    {"authorization_code"},
		"redirect_uri":  {c.config.RedirectURI},
	}
	if c.config.ClientSecret != "" {
		form.Set("client_secret", c.config.ClientSecret)
	}
	tokens, err := c.exchange(ctx, form, "")
	if err != nil {
		return err
	}
	if tokens.RefreshToken == "" {
		return domain.E(domain.KindUpstream, "Google 未返回刷新令牌，请重新授权并确认同意离线访问", nil)
	}
	c.finishPending(state, pan.LoginAuthorized, &tokens)
	return nil
}

// PollAuth reports the login started by BeginAuth.
func (c *Client) PollAuth(state string) (pan.Tokens, pan.LoginState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pending := c.pending[state]
	if pending == nil {
		return pan.Tokens{}, pan.LoginExpired, nil
	}
	if time.Now().After(pending.expiresAt) && pending.tokens == nil {
		delete(c.pending, state)
		return pan.Tokens{}, pan.LoginExpired, nil
	}
	if pending.tokens != nil {
		tokens := *pending.tokens
		delete(c.pending, state)
		return tokens, pan.LoginAuthorized, nil
	}
	if pending.state == pan.LoginCanceled {
		delete(c.pending, state)
		return pan.Tokens{}, pan.LoginCanceled, nil
	}
	return pan.Tokens{}, pan.LoginWaiting, nil
}

func (c *Client) finishPending(state string, loginState pan.LoginState, tokens *pan.Tokens) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pending := c.pending[state]
	if pending == nil {
		return
	}
	pending.state = loginState
	pending.tokens = tokens
}

func (c *Client) RefreshToken(ctx context.Context, refreshToken string) (pan.Tokens, error) {
	if !c.config.Ready() {
		return pan.Tokens{}, domain.E(domain.KindInvalid, "尚未配置 Google Drive OAuth 客户端", nil)
	}
	form := url.Values{
		"client_id":     {c.config.ClientID},
		"refresh_token": {refreshToken},
		"grant_type":    {"refresh_token"},
	}
	if c.config.ClientSecret != "" {
		form.Set("client_secret", c.config.ClientSecret)
	}
	return c.exchange(ctx, form, refreshToken)
}

func (c *Client) exchange(ctx context.Context, form url.Values, previousRefresh string) (pan.Tokens, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return pan.Tokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return pan.Tokens{}, err
	}
	defer resp.Body.Close()
	raw, err := pan.ReadBody(resp.Body)
	if err != nil {
		return pan.Tokens{}, err
	}
	var payload pan.RefreshResponse
	if err := json.Unmarshal(raw, &payload); err != nil {
		return pan.Tokens{}, domain.E(domain.KindUpstream, "解析 Google 令牌响应失败", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || pan.IsAuthRejection(resp.StatusCode, raw) || payload.Error == "invalid_grant" {
		return pan.Tokens{}, pan.ErrUnauthorized
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return pan.Tokens{}, domain.E(domain.KindUpstream, "Google 令牌请求失败"+pan.UpstreamDetail(raw), nil)
	}
	return payload.Tokens("Google Drive", previousRefresh)
}

func (c *Client) Account(ctx context.Context, accessToken string) (pan.Account, error) {
	var about struct {
		User struct {
			PermissionID string `json:"permissionId"`
			DisplayName  string `json:"displayName"`
			Email        string `json:"emailAddress"`
			Photo        string `json:"photoLink"`
		} `json:"user"`
		Quota struct {
			Limit string `json:"limit"`
			Usage string `json:"usage"`
		} `json:"storageQuota"`
	}
	if err := c.getJSON(ctx, accessToken, c.apiBase+"/about?fields=user(permissionId,displayName,emailAddress,photoLink),storageQuota(limit,usage)", &about); err != nil {
		return pan.Account{}, err
	}
	id := strings.TrimSpace(about.User.PermissionID)
	if id == "" {
		id = strings.TrimSpace(about.User.Email)
	}
	if id == "" {
		return pan.Account{}, domain.E(domain.KindUpstream, "Google Drive 账号响应缺少用户 ID", nil)
	}
	name := strings.TrimSpace(about.User.DisplayName)
	if name == "" {
		name = about.User.Email
	}
	total, _ := strconv.ParseInt(about.Quota.Limit, 10, 64)
	used, _ := strconv.ParseInt(about.Quota.Usage, 10, 64)
	return pan.Account{
		ID: id, Name: name, Avatar: about.User.Photo,
		Space: pan.NewAccountSpace(total, used),
	}, nil
}

func (c *Client) List(ctx context.Context, accessToken, directoryID string, offset, limit int) (pan.FilePage, error) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 100
	}
	files, path, err := c.listDirectory(ctx, accessToken, directoryID)
	if err != nil {
		return pan.FilePage{}, err
	}
	total := len(files)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	page := make([]pan.File, end-offset)
	copy(page, files[offset:end])
	more := end < total
	return pan.FilePage{Files: page, Path: path, Total: total, HasMore: &more, NextOffset: end}, nil
}

func (c *Client) ResolveDirectory(ctx context.Context, accessToken, directoryID string) (pan.DirectoryInfo, error) {
	path, err := c.directoryPath(ctx, accessToken, directoryID)
	if err != nil {
		return pan.DirectoryInfo{}, err
	}
	if len(path) == 0 {
		return pan.DirectoryInfo{}, pan.ErrNotFound
	}
	return pan.DirectoryInfo{Name: path[len(path)-1].Name, Path: path}, nil
}

func (c *Client) Info(ctx context.Context, accessToken, fileID string) (pan.FileInfo, error) {
	if isRoot(fileID) {
		return pan.FileInfo{File: pan.File{ID: rootID, Name: "Google Drive", IsDirectory: true, PickCode: rootID}, Path: []pan.Directory{{ID: rootID, Name: "Google Drive"}}}, nil
	}
	item, err := c.getFile(ctx, accessToken, fileID)
	if err != nil {
		// A shared drive id is not a file; expose it as a directory.
		if errors.Is(err, pan.ErrNotFound) {
			if name, driveErr := c.sharedDriveName(ctx, accessToken, fileID); driveErr == nil {
				return pan.FileInfo{
					File: pan.File{ID: fileID, ParentID: rootID, Name: name, IsDirectory: true, PickCode: fileID},
					Path: []pan.Directory{{ID: rootID, Name: "Google Drive"}, {ID: fileID, Name: name}},
				}, nil
			}
		}
		return pan.FileInfo{}, err
	}
	file := item.panFile()
	path, err := c.directoryPath(ctx, accessToken, file.ParentID)
	if err != nil {
		return pan.FileInfo{}, err
	}
	return pan.FileInfo{File: file, Path: path}, nil
}

func (c *Client) ReadMetadata(ctx context.Context, accessToken, pickCode string, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = 2 << 20
	}
	resp, err := c.OpenAuthorizedMedia(ctx, accessToken, http.MethodGet, c.mediaURL(pickCode), http.Header{
		"Range": {fmt.Sprintf("bytes=0-%d", limit-1)},
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, domain.E(domain.KindUpstream, fmt.Sprintf("读取 Google Drive 文件返回 HTTP %d", resp.StatusCode), nil)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("Google Drive metadata exceeds %d bytes", limit)
	}
	return body, nil
}

func (c *Client) DownloadURL(_ context.Context, _ string, pickCode, _ string) (string, error) {
	pickCode = strings.TrimSpace(pickCode)
	if pickCode == "" || isRoot(pickCode) {
		return "", pan.ErrDownloadUnavailable
	}
	return c.mediaURL(pickCode), nil
}

func (c *Client) PlayURL(context.Context, string, string, string) ([]pan.PlaySource, error) {
	return nil, pan.ErrTranscodeUnavailable
}

func (c *Client) AddOffline(context.Context, string, string, string) (string, error) {
	return "", domain.E(domain.KindInvalid, "Google Drive 不支持磁力离线下载", nil)
}

func (c *Client) RemoveOffline(context.Context, string, string) error {
	return domain.E(domain.KindInvalid, "Google Drive 不支持磁力离线下载", nil)
}

func (c *Client) OfflineTasks(context.Context, string, int) (pan.OfflinePage, error) {
	return pan.OfflinePage{PageCount: 1}, nil
}

// OpenMedia refuses unauthenticated Drive URLs. Callers that have the account
// token must use OpenAuthorizedMedia.
func (c *Client) OpenMedia(context.Context, string, string, http.Header) (*http.Response, error) {
	return nil, domain.E(domain.KindUnauthorized, "Google Drive 播放需要账号授权", nil)
}

// OpenAuthorizedMedia streams a Drive file with the account bearer token.
// Range and HEAD are forwarded so players and media servers can seek and probe.
func (c *Client) OpenAuthorizedMedia(ctx context.Context, accessToken, method, address string, headers http.Header) (*http.Response, error) {
	if !c.ownsMediaURL(address) {
		return nil, domain.E(domain.KindInvalid, "不是 Google Drive 播放地址", nil)
	}
	if method == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, address, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept-Encoding", "identity")
	if ua := strings.TrimSpace(headers.Get("User-Agent")); ua != "" {
		req.Header.Set("User-Agent", ua)
	} else {
		req.Header.Set("User-Agent", pan.MediaUserAgent)
	}
	for _, name := range []string{"Range", "If-Range"} {
		if value := headers.Get(name); value != "" {
			req.Header.Set(name, value)
		}
	}
	resp, err := c.media.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		return nil, pan.ErrUnauthorized
	}
	return resp, nil
}

func (c *Client) mediaURL(fileID string) string {
	return c.apiBase + "/files/" + url.PathEscape(fileID) + "?alt=media&supportsAllDrives=true"
}

func (c *Client) ownsMediaURL(address string) bool {
	parsed, err := url.Parse(address)
	if err != nil {
		return false
	}
	base, err := url.Parse(c.apiBase)
	if err != nil {
		return false
	}
	return strings.EqualFold(parsed.Host, base.Host) && strings.HasPrefix(parsed.Path, strings.TrimRight(base.Path, "/")+"/files/") && parsed.Query().Get("alt") == "media"
}

func (c *Client) listDirectory(ctx context.Context, accessToken, directoryID string) ([]pan.File, []pan.Directory, error) {
	key := tokenKey(accessToken) + "|" + directoryID
	c.mu.Lock()
	if entry, ok := c.lists[key]; ok && time.Since(entry.fetchedAt) < listCacheTTL {
		files, path := entry.files, entry.path
		c.mu.Unlock()
		return files, path, nil
	}
	c.mu.Unlock()

	path, err := c.directoryPath(ctx, accessToken, directoryID)
	if err != nil {
		return nil, nil, err
	}
	parent := driveParent(directoryID)
	query := url.Values{
		"q":                         {fmt.Sprintf("'%s' in parents and trashed = false", escapeQuery(parent))},
		"fields":                    {"nextPageToken,files(id,name,mimeType,size,md5Checksum,parents,modifiedTime,createdTime,driveId)"},
		"pageSize":                  {strconv.Itoa(listPageSize)},
		"supportsAllDrives":         {"true"},
		"includeItemsFromAllDrives": {"true"},
		"orderBy":                   {"folder,name"},
	}
	if driveID, ok := c.sharedDriveID(ctx, accessToken, directoryID); ok {
		query.Set("corpora", "drive")
		query.Set("driveId", driveID)
	}
	var files []pan.File
	pageToken := ""
	for page := 0; page < maxListPages; page++ {
		if pageToken != "" {
			query.Set("pageToken", pageToken)
		}
		var result struct {
			Files         []fileWire `json:"files"`
			NextPageToken string     `json:"nextPageToken"`
		}
		if err := c.getJSON(ctx, accessToken, c.apiBase+"/files?"+query.Encode(), &result); err != nil {
			return nil, nil, err
		}
		for _, item := range result.Files {
			if item.Trashed || skipMIME(item.MIMEType) {
				continue
			}
			files = append(files, item.panFile())
		}
		if result.NextPageToken == "" || result.NextPageToken == pageToken {
			break
		}
		pageToken = result.NextPageToken
	}
	if isRoot(directoryID) {
		drives, err := c.listSharedDrives(ctx, accessToken)
		if err != nil {
			return nil, nil, err
		}
		files = append(drives, files...)
	}
	c.mu.Lock()
	c.lists[key] = listCacheEntry{files: files, path: path, fetchedAt: time.Now()}
	c.mu.Unlock()
	return files, path, nil
}

func (c *Client) listSharedDrives(ctx context.Context, accessToken string) ([]pan.File, error) {
	var drives []pan.File
	pageToken := ""
	for page := 0; page < maxListPages; page++ {
		query := url.Values{"pageSize": {"100"}, "fields": {"nextPageToken,drives(id,name)"}}
		if pageToken != "" {
			query.Set("pageToken", pageToken)
		}
		var result struct {
			Drives []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"drives"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := c.getJSON(ctx, accessToken, c.apiBase+"/drives?"+query.Encode(), &result); err != nil {
			return nil, err
		}
		for _, drive := range result.Drives {
			if drive.ID == "" {
				continue
			}
			name := drive.Name
			if name == "" {
				name = drive.ID
			}
			drives = append(drives, pan.File{ID: drive.ID, ParentID: rootID, Name: name, IsDirectory: true, PickCode: drive.ID})
		}
		if result.NextPageToken == "" || result.NextPageToken == pageToken {
			break
		}
		pageToken = result.NextPageToken
	}
	return drives, nil
}

func (c *Client) directoryPath(ctx context.Context, accessToken, directoryID string) ([]pan.Directory, error) {
	root := pan.Directory{ID: rootID, Name: "Google Drive"}
	if isRoot(directoryID) {
		return []pan.Directory{root}, nil
	}
	if name, err := c.sharedDriveName(ctx, accessToken, directoryID); err == nil {
		return []pan.Directory{root, {ID: directoryID, Name: name}}, nil
	}
	item, err := c.getFile(ctx, accessToken, directoryID)
	if err != nil {
		return nil, err
	}
	if item.MIMEType != folderMIME {
		return nil, domain.E(domain.KindInvalid, "目标不是文件夹", nil)
	}
	chain := []pan.Directory{{ID: item.ID, Name: item.Name}}
	parent := firstParent(item)
	seen := map[string]bool{item.ID: true}
	for parent != "" && !isRoot(parent) && !seen[parent] && len(chain) < 64 {
		seen[parent] = true
		if name, driveErr := c.sharedDriveName(ctx, accessToken, parent); driveErr == nil {
			chain = append([]pan.Directory{{ID: parent, Name: name}}, chain...)
			break
		}
		next, err := c.getFile(ctx, accessToken, parent)
		if err != nil {
			return nil, err
		}
		chain = append([]pan.Directory{{ID: next.ID, Name: next.Name}}, chain...)
		parent = firstParent(next)
	}
	return append([]pan.Directory{root}, chain...), nil
}

func (c *Client) sharedDriveID(ctx context.Context, accessToken, directoryID string) (string, bool) {
	if isRoot(directoryID) {
		return "", false
	}
	if _, err := c.sharedDriveName(ctx, accessToken, directoryID); err == nil {
		return directoryID, true
	}
	item, err := c.getFile(ctx, accessToken, directoryID)
	if err != nil || item.DriveID == "" {
		return "", false
	}
	return item.DriveID, true
}

func (c *Client) sharedDriveName(ctx context.Context, accessToken, driveID string) (string, error) {
	var drive struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := c.getJSON(ctx, accessToken, c.apiBase+"/drives/"+url.PathEscape(driveID)+"?fields=id,name", &drive); err != nil {
		return "", err
	}
	if drive.ID == "" {
		return "", pan.ErrNotFound
	}
	if drive.Name == "" {
		return drive.ID, nil
	}
	return drive.Name, nil
}

func (c *Client) getFile(ctx context.Context, accessToken, fileID string) (fileWire, error) {
	var item fileWire
	fields := "id,name,mimeType,size,md5Checksum,parents,modifiedTime,createdTime,driveId,trashed"
	err := c.getJSON(ctx, accessToken, c.apiBase+"/files/"+url.PathEscape(fileID)+"?supportsAllDrives=true&fields="+url.QueryEscape(fields), &item)
	if err != nil {
		return fileWire{}, err
	}
	if item.ID == "" || item.Trashed {
		return fileWire{}, pan.ErrNotFound
	}
	return item, nil
}

func (c *Client) getJSON(ctx context.Context, accessToken, address string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := pan.ReadBody(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized || pan.IsAuthRejection(resp.StatusCode, raw) {
		return pan.ErrUnauthorized
	}
	if resp.StatusCode == http.StatusNotFound {
		return pan.ErrNotFound
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden && rateLimited(raw) {
		return pan.NewRateLimitError("Google Drive 请求过于频繁，请稍后再试")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return domain.E(domain.KindUpstream, fmt.Sprintf("Google Drive 返回 HTTP %d", resp.StatusCode)+pan.UpstreamDetail(raw), nil)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return domain.E(domain.KindUpstream, "解析 Google Drive 响应失败", err)
	}
	return nil
}

func (item fileWire) panFile() pan.File {
	size, _ := strconv.ParseInt(item.Size, 10, 64)
	parent := firstParent(item)
	if parent == "" || parent == driveRootAlias {
		parent = rootID
	}
	return pan.File{
		ID: item.ID, ParentID: parent, Name: item.Name,
		IsDirectory: item.MIMEType == folderMIME, Size: size,
		PickCode: item.ID, SHA1: item.MD5, UploadTime: parseDriveTime(item.ModifiedTime, item.CreatedTime),
	}
}

func firstParent(item fileWire) string {
	if len(item.Parents) == 0 {
		if item.DriveID != "" {
			return item.DriveID
		}
		return rootID
	}
	return item.Parents[0]
}

func isRoot(id string) bool {
	id = strings.TrimSpace(id)
	return id == "" || id == rootID || id == driveRootAlias
}

func driveParent(directoryID string) string {
	if isRoot(directoryID) {
		return driveRootAlias
	}
	return directoryID
}

func skipMIME(mime string) bool {
	return strings.HasPrefix(mime, "application/vnd.google-apps.") && mime != folderMIME
}

func escapeQuery(value string) string {
	return strings.ReplaceAll(value, `'`, `\'`)
}

func parseDriveTime(values ...string) int64 {
	for _, value := range values {
		if value == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339, value)
		if err == nil {
			return parsed.Unix()
		}
	}
	return 0
}

func rateLimited(raw []byte) bool {
	text := strings.ToLower(string(raw))
	return strings.Contains(text, "ratelimit") || strings.Contains(text, "quota") || strings.Contains(text, "userratelimit")
}

func tokenKey(accessToken string) string {
	sum := sha256.Sum256([]byte(accessToken))
	return base64.RawURLEncoding.EncodeToString(sum[:8])
}

func randomURL(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
