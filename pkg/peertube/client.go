package peertube

import (
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "net/http"
    "strings"
    "sync"
    "time"
)

// ErrAuthRejected is returned (wrapped) by Authenticate when the server
// rejects the login, as opposed to being unreachable.
var ErrAuthRejected = errors.New("authentication failed")

// ErrNoVideoChannel is returned by GetUserChannel when the user has no channel.
var ErrNoVideoChannel = errors.New("user has no video channels")

type Client struct {
    baseURL    string
    username   string
    password   string
    chunkSize  int64
    httpClient *http.Client
    sleep      func(time.Duration) // waits between upload retries; replaced in tests

    tokenMu sync.Mutex // guards token
    token   string

    // authMu serialises logins, so concurrent callers that need a token
    // wait for one login instead of each logging in.
    authMu sync.Mutex
}

type authResponse struct {
    AccessToken  string `json:"access_token"`
    TokenType    string `json:"token_type"`
    ExpiresIn    int    `json:"expires_in"`
    RefreshToken string `json:"refresh_token"`
}

type clientCredentials struct {
    ClientID     string `json:"client_id"`
    ClientSecret string `json:"client_secret"`
}

type uploadResponse struct {
    Video struct {
        ID   int    `json:"id"`
        UUID string `json:"uuid"`
        Name string `json:"name"`
    } `json:"video"`
}

type userResponse struct {
    VideoChannels []struct {
        ID int `json:"id"`
    } `json:"videoChannels"`
}

type Metadata struct {
    Categories map[string]string
    Licences   map[string]string
    Privacies  map[string]string
}

type VideoAttributes struct {
    ChannelID       int
    Name            string
    Category        int // 0 = not set (omitted from the upload)
    Licence         int // 0 = not set (omitted from the upload)
    Language        string
    Privacy         int // 0 = not set (omitted; PeerTube defaults to private)
    Description     string
    Tags            []string
    DownloadEnabled bool
    CommentsEnabled bool
    WaitTranscoding bool
    NSFW            bool
}

func NewClient(baseURL, username, password string) *Client {
    return &Client{
        baseURL:  strings.TrimRight(baseURL, "/"),
        username: username,
        password: password,
        httpClient: &http.Client{
            Timeout: 5 * time.Minute, // Per request; uploads are split into chunks
        },
        sleep: time.Sleep,
    }
}

// WithContext returns a client for the same server and credentials whose
// requests are all bound to ctx, so its deadline limits their total time.
// The returned client starts unauthenticated; its token is not shared with c.
func (c *Client) WithContext(ctx context.Context) *Client {
    base := c.httpClient.Transport
    if base == nil {
        base = http.DefaultTransport
    }
    return &Client{
        baseURL:   c.baseURL,
        username:  c.username,
        password:  c.password,
        chunkSize: c.chunkSize,
        httpClient: &http.Client{
            Timeout:   c.httpClient.Timeout,
            Transport: contextTransport{ctx: ctx, base: base},
        },
        sleep: c.sleep,
    }
}

// contextTransport sends every request with its context replaced by ctx.
type contextTransport struct {
    ctx  context.Context
    base http.RoundTripper
}

func (t contextTransport) RoundTrip(req *http.Request) (*http.Response, error) {
    return t.base.RoundTrip(req.WithContext(t.ctx))
}

// Authenticate logs in and stores the access token.
func (c *Client) Authenticate() error {
    c.authMu.Lock()
    defer c.authMu.Unlock()
    return c.login()
}

// currentToken returns the access token, or "" when not logged in.
func (c *Client) currentToken() string {
    c.tokenMu.Lock()
    defer c.tokenMu.Unlock()
    return c.token
}

// ensureToken logs in unless a token is already held.
func (c *Client) ensureToken() error {
    c.authMu.Lock()
    defer c.authMu.Unlock()
    if c.currentToken() != "" {
        return nil
    }
    return c.login()
}

// reauthenticate logs in again after the server rejected stale, unless
// another caller has already replaced that token in the meantime.
func (c *Client) reauthenticate(stale string) error {
    c.authMu.Lock()
    defer c.authMu.Unlock()
    if c.currentToken() != stale {
        return nil
    }
    return c.login()
}

// login requests a new access token. The caller must hold authMu.
func (c *Client) login() error {
    // First get client credentials
    resp, err := c.httpClient.Get(c.baseURL + "/api/v1/oauth-clients/local")
    if err != nil {
        return fmt.Errorf("getting oauth clients: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        body, _ := io.ReadAll(resp.Body)
        return fmt.Errorf("oauth clients request failed: %s - %s", resp.Status, string(body))
    }

    var creds clientCredentials
    if err := json.NewDecoder(resp.Body).Decode(&creds); err != nil {
        return fmt.Errorf("decoding client credentials: %w", err)
    }

    // Now get access token
    tokenData := fmt.Sprintf("client_id=%s&client_secret=%s&grant_type=password&response_type=code&username=%s&password=%s",
        creds.ClientID, creds.ClientSecret, c.username, c.password)

    req, err := http.NewRequest("POST", c.baseURL+"/api/v1/users/token", strings.NewReader(tokenData))
    if err != nil {
        return fmt.Errorf("creating token request: %w", err)
    }

    req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

    resp, err = c.httpClient.Do(req)
    if err != nil {
        return fmt.Errorf("token request: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        body, _ := io.ReadAll(resp.Body)
        return fmt.Errorf("%w: %s - %s", ErrAuthRejected, resp.Status, string(body))
    }

    var auth authResponse
    if err := json.NewDecoder(resp.Body).Decode(&auth); err != nil {
        return fmt.Errorf("decoding auth response: %w", err)
    }

    c.tokenMu.Lock()
    c.token = auth.AccessToken
    c.tokenMu.Unlock()
    return nil
}

func (c *Client) GetUserChannel() (int, error) {
    if c.currentToken() == "" {
        if err := c.ensureToken(); err != nil {
            return 0, fmt.Errorf("authentication required: %w", err)
        }
    }

    var resp *http.Response
    for reauthed := false; ; reauthed = true {
        req, err := http.NewRequest("GET", c.baseURL+"/api/v1/users/me", nil)
        if err != nil {
            return 0, fmt.Errorf("creating user request: %w", err)
        }

        token := c.currentToken()
        req.Header.Set("Authorization", "Bearer "+token)

        resp, err = c.httpClient.Do(req)
        if err != nil {
            return 0, fmt.Errorf("user request: %w", err)
        }
        if resp.StatusCode != http.StatusUnauthorized || reauthed {
            break
        }
        resp.Body.Close()
        if err := c.reauthenticate(token); err != nil {
            return 0, fmt.Errorf("re-authenticating: %w", err)
        }
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        body, _ := io.ReadAll(resp.Body)
        return 0, fmt.Errorf("getting user info failed: %s - %s", resp.Status, string(body))
    }

    var user userResponse
    if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
        return 0, fmt.Errorf("decoding user response: %w", err)
    }

    if len(user.VideoChannels) == 0 {
        return 0, ErrNoVideoChannel
    }

    return user.VideoChannels[0].ID, nil
}

func (c *Client) FetchMetadata() (*Metadata, error) {
    metadata := &Metadata{
        Categories: make(map[string]string),
        Licences:   make(map[string]string),
        Privacies:  make(map[string]string),
    }

    // Fetch categories
    resp, err := c.httpClient.Get(c.baseURL + "/api/v1/videos/categories")
    if err != nil {
        return nil, fmt.Errorf("fetching categories: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        body, _ := io.ReadAll(resp.Body)
        return nil, fmt.Errorf("categories request failed: %s - %s", resp.Status, string(body))
    }

    if err := json.NewDecoder(resp.Body).Decode(&metadata.Categories); err != nil {
        return nil, fmt.Errorf("decoding categories: %w", err)
    }

    // Fetch licences
    resp, err = c.httpClient.Get(c.baseURL + "/api/v1/videos/licences")
    if err != nil {
        return nil, fmt.Errorf("fetching licences: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        body, _ := io.ReadAll(resp.Body)
        return nil, fmt.Errorf("licences request failed: %s - %s", resp.Status, string(body))
    }

    if err := json.NewDecoder(resp.Body).Decode(&metadata.Licences); err != nil {
        return nil, fmt.Errorf("decoding licences: %w", err)
    }

    // Fetch privacies
    resp, err = c.httpClient.Get(c.baseURL + "/api/v1/videos/privacies")
    if err != nil {
        return nil, fmt.Errorf("fetching privacies: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        body, _ := io.ReadAll(resp.Body)
        return nil, fmt.Errorf("privacies request failed: %s - %s", resp.Status, string(body))
    }

    if err := json.NewDecoder(resp.Body).Decode(&metadata.Privacies); err != nil {
        return nil, fmt.Errorf("decoding privacies: %w", err)
    }

    return metadata, nil
}
