package peertube

import (
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "net/http"
    "strings"
    "time"
)

// ErrAuthRejected is returned (wrapped) by Authenticate when the server
// rejects the login, as opposed to being unreachable.
var ErrAuthRejected = errors.New("authentication failed")

type Client struct {
    baseURL    string
    username   string
    password   string
    token      string
    chunkSize  int64
    httpClient *http.Client
    sleep      func(time.Duration) // waits between upload retries; replaced in tests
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

func (c *Client) Authenticate() error {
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

    c.token = auth.AccessToken
    return nil
}

func (c *Client) GetUserChannel() (int, error) {
    if c.token == "" {
        if err := c.Authenticate(); err != nil {
            return 0, fmt.Errorf("authentication required: %w", err)
        }
    }

    req, err := http.NewRequest("GET", c.baseURL+"/api/v1/users/me", nil)
    if err != nil {
        return 0, fmt.Errorf("creating user request: %w", err)
    }

    req.Header.Set("Authorization", "Bearer "+c.token)

    resp, err := c.httpClient.Do(req)
    if err != nil {
        return 0, fmt.Errorf("user request: %w", err)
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
        return 0, fmt.Errorf("user has no video channels")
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
