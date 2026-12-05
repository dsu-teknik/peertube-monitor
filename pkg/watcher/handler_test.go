package watcher

import (
    "bytes"
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "log"
    "net/http"
    "net/http/httptest"
    "os"
    "path/filepath"
    "strings"
    "sync"
    "sync/atomic"
    "testing"
    "time"

    "github.com/dsu-teknik/peertube-monitor/pkg/config"
    "github.com/dsu-teknik/peertube-monitor/pkg/peertube"
)

// fakeServer serves PeerTube's metadata endpoints and a single-chunk resumable upload.
type fakeServer struct {
    mu              sync.Mutex
    metadataDown    bool
    uploadDown      bool
    userResponse    string // body of /api/v1/users/me; "" = 503
    rejectLogin     bool
    logins          int
    expiredToken    string // a token /api/v1/users/me answers 401 to
    categoryFetches int
    uploadInits     int
    initBody        map[string]interface{}
}

func (f *fakeServer) setMetadataDown(down bool) {
    f.mu.Lock()
    defer f.mu.Unlock()
    f.metadataDown = down
}

func (f *fakeServer) setUserResponse(body string) {
    f.mu.Lock()
    defer f.mu.Unlock()
    f.userResponse = body
}

func (f *fakeServer) setUploadDown(down bool) {
    f.mu.Lock()
    defer f.mu.Unlock()
    f.uploadDown = down
}

// stats returns what the server has seen so far.
func (f *fakeServer) stats() (categoryFetches, uploadInits int, initBody map[string]interface{}) {
    f.mu.Lock()
    defer f.mu.Unlock()
    return f.categoryFetches, f.uploadInits, f.initBody
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
    f.mu.Lock()
    defer f.mu.Unlock()

    switch {
    case strings.HasPrefix(r.URL.Path, "/api/v1/videos/") && r.Method == http.MethodGet:
        if r.URL.Path == "/api/v1/videos/categories" {
            f.categoryFetches++
        }
        if f.metadataDown {
            http.Error(w, "unavailable", http.StatusServiceUnavailable)
            return
        }
        switch r.URL.Path {
        case "/api/v1/videos/categories":
            fmt.Fprint(w, `{"1":"Music","5":"Sports"}`)
        case "/api/v1/videos/licences":
            fmt.Fprint(w, `{"1":"Attribution","7":"Public Domain Dedication"}`)
        case "/api/v1/videos/privacies":
            fmt.Fprint(w, `{"1":"Public","2":"Unlisted","3":"Private"}`)
        default:
            http.NotFound(w, r)
        }
    case r.URL.Path == "/api/v1/oauth-clients/local":
        fmt.Fprint(w, `{"client_id":"id","client_secret":"secret"}`)
    case r.URL.Path == "/api/v1/users/token":
        if f.rejectLogin {
            http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
            return
        }
        f.logins++
        fmt.Fprintf(w, `{"access_token":"token-%d"}`, f.logins)
    case r.URL.Path == "/api/v1/users/me":
        if f.expiredToken != "" && r.Header.Get("Authorization") == "Bearer "+f.expiredToken {
            http.Error(w, "token expired", http.StatusUnauthorized)
            return
        }
        if f.userResponse == "" {
            http.Error(w, "unavailable", http.StatusServiceUnavailable)
            return
        }
        fmt.Fprint(w, f.userResponse)
    case r.URL.Path == "/api/v1/videos/upload-resumable" && r.Method == http.MethodPost:
        f.uploadInits++
        if f.uploadDown {
            http.Error(w, "unavailable", http.StatusInternalServerError)
            return
        }
        f.initBody = nil
        json.NewDecoder(r.Body).Decode(&f.initBody)
        w.Header().Set("Location", "/api/v1/videos/upload-resumable?upload_id=1")
        w.WriteHeader(http.StatusCreated)
    case r.URL.Path == "/api/v1/videos/upload-resumable" && r.Method == http.MethodPut:
        io.Copy(io.Discard, r.Body)
        fmt.Fprint(w, `{"video":{"id":1,"uuid":"u","name":"clip"}}`)
    default:
        http.Error(w, "unexpected request", http.StatusBadRequest)
    }
}

type handlerFixture struct {
    cfg       *config.Config
    server    *fakeServer
    handler   *UploadHandler
    video     string
    donePath  string
    failedDir string
}

func newHandlerFixture(t *testing.T, defaults string) *handlerFixture {
    t.Helper()
    fake := &fakeServer{}
    srv := httptest.NewServer(fake)
    t.Cleanup(srv.Close)

    var cfg config.Config
    if err := json.Unmarshal([]byte(`{"peertube":{"defaults":`+defaults+`}}`), &cfg); err != nil {
        t.Fatal(err)
    }
    dir := t.TempDir()
    cfg.PeerTube.Defaults.ChannelID = 3
    cfg.Watcher.WatchPath = filepath.Join(dir, "watch")
    cfg.Watcher.DonePath = filepath.Join(dir, "done")
    cfg.Watcher.FailedPath = filepath.Join(dir, "failed")
    cfg.Watcher.MaxRetries = 1 // a single counted failure would move the file to failed
    if err := cfg.Validate(); err != nil {
        t.Fatal(err)
    }

    video := filepath.Join(cfg.Watcher.WatchPath, "clip.mp4")
    if err := os.WriteFile(video, []byte("video data"), 0644); err != nil {
        t.Fatal(err)
    }

    client := peertube.NewClient(srv.URL, "user", "pass")
    return &handlerFixture{
        cfg:       &cfg,
        server:    fake,
        handler:   NewUploadHandler(client, &cfg, log.New(io.Discard, "", 0)),
        video:     video,
        donePath:  cfg.Watcher.DonePath,
        failedDir: cfg.Watcher.FailedPath,
    }
}

// assertNotUploaded checks that the file was left in place untouched by a postponed upload.
func (f *handlerFixture) assertNotUploaded(t *testing.T, err error) {
    t.Helper()
    if !errors.Is(err, ErrRetryLater) {
        t.Errorf("HandleFile error = %v, want ErrRetryLater", err)
    }
    if _, inits, _ := f.server.stats(); inits != 0 {
        t.Errorf("upload was started %d times", inits)
    }
    if _, err := os.Stat(f.video); err != nil {
        t.Errorf("video no longer in watch folder: %v", err)
    }
    if entries, _ := os.ReadDir(f.failedDir); len(entries) != 0 {
        t.Errorf("failed folder has %d entries", len(entries))
    }
    if n := f.handler.retryCount[f.video]; n != 0 {
        t.Errorf("retry count = %d, want 0", n)
    }
}

func TestHandleFileWaitsForMetadataThenUploadsResolvedValues(t *testing.T) {
    f := newHandlerFixture(t, `{"category":"Sports","licence":7,"privacy":"public"}`)
    f.server.setMetadataDown(true)

    err := f.handler.HandleFile(f.video)
    if !errors.Is(err, ErrMetadataUnavailable) {
        t.Errorf("HandleFile error = %v, want ErrMetadataUnavailable", err)
    }
    f.assertNotUploaded(t, err)

    f.server.setMetadataDown(false)
    if err := f.handler.HandleFile(f.video); err != nil {
        t.Fatalf("HandleFile after metadata became available: %v", err)
    }

    _, _, initBody := f.server.stats()
    want := map[string]float64{"category": 5, "licence": 7, "privacy": 1}
    for field, id := range want {
        if got := initBody[field]; got != id {
            t.Errorf("uploaded %s = %v, want %v", field, got, id)
        }
    }
    if _, err := os.Stat(filepath.Join(f.donePath, "clip.mp4")); err != nil {
        t.Errorf("video not moved to done folder: %v", err)
    }
}

func TestHandleFileRefusesUnknownConfigValue(t *testing.T) {
    f := newHandlerFixture(t, `{"category":"Sport","privacy":"Public"}`)

    err := f.handler.HandleFile(f.video)
    if errors.Is(err, ErrMetadataUnavailable) {
        t.Errorf("unknown value reported as unavailable metadata: %v", err)
    }
    if err == nil || !strings.Contains(err.Error(), `category: unknown value "Sport"`) {
        t.Errorf("error %v does not name the bad field and value", err)
    }
    f.assertNotUploaded(t, err)
}

func TestHandleFileOmitsUnsetFields(t *testing.T) {
    f := newHandlerFixture(t, `{"category":"Music"}`)

    if err := f.handler.HandleFile(f.video); err != nil {
        t.Fatal(err)
    }

    _, _, initBody := f.server.stats()
    if got := initBody["category"]; got != float64(1) {
        t.Errorf("uploaded category = %v, want 1", got)
    }
    for _, field := range []string{"licence", "privacy"} {
        if got, sent := initBody[field]; sent {
            t.Errorf("unset %s was sent as %v", field, got)
        }
    }
}

func TestResolveMetadataFetchesOnceUnderConcurrency(t *testing.T) {
    f := newHandlerFixture(t, `{"category":"Sports"}`)

    var wg sync.WaitGroup
    for i := 0; i < 10; i++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            if _, err := f.handler.ResolveMetadata(context.Background()); err != nil {
                t.Error(err)
            }
        }()
    }
    wg.Wait()

    if fetches, _, _ := f.server.stats(); fetches != 1 {
        t.Errorf("metadata fetched %d times, want 1", fetches)
    }
}

func TestResolveMetadataGivesUpWhenContextExpires(t *testing.T) {
    var slow atomic.Bool
    slow.Store(true)
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if slow.Load() {
            // A server that silently drops packets: no answer until the client gives up
            <-r.Context().Done()
            return
        }
        (&fakeServer{}).ServeHTTP(w, r)
    }))
    t.Cleanup(srv.Close)

    var cfg config.Config
    if err := json.Unmarshal([]byte(`{"peertube":{"defaults":{"category":"Sports"}}}`), &cfg); err != nil {
        t.Fatal(err)
    }
    handler := NewUploadHandler(peertube.NewClient(srv.URL, "user", "pass"), &cfg, log.New(io.Discard, "", 0))

    ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
    defer cancel()
    start := time.Now()
    _, err := handler.ResolveMetadata(ctx)
    if !errors.Is(err, ErrMetadataUnavailable) {
        t.Errorf("error = %v, want ErrMetadataUnavailable", err)
    }
    if elapsed := time.Since(start); elapsed > 2*time.Second {
        t.Errorf("ResolveMetadata took %s despite a 200ms deadline", elapsed)
    }

    // The expired startup context does not affect later, lazy resolution
    slow.Store(false)
    if _, err := handler.ResolveMetadata(context.Background()); err != nil {
        t.Fatalf("lazy resolution after startup timeout: %v", err)
    }
    if cfg.PeerTube.Defaults.Category != 5 {
        t.Errorf("category = %d, want 5", cfg.PeerTube.Defaults.Category)
    }
}

func TestHandleFileBoundsMetadataFetch(t *testing.T) {
    f := newHandlerFixture(t, `{"category":"Sports"}`)
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        <-r.Context().Done() // never answers
    }))
    t.Cleanup(srv.Close)
    f.handler.client = peertube.NewClient(srv.URL, "user", "pass")
    f.handler.metadataTimeout = 200 * time.Millisecond

    start := time.Now()
    err := f.handler.HandleFile(f.video)
    if !errors.Is(err, ErrMetadataUnavailable) {
        t.Errorf("HandleFile error = %v, want ErrMetadataUnavailable", err)
    }
    if elapsed := time.Since(start); elapsed > 2*time.Second {
        t.Errorf("HandleFile took %s despite a 200ms metadata timeout", elapsed)
    }
    f.assertNotUploaded(t, err)
}

func TestWatcherRetriesFailedUploadUntilMovedToFailed(t *testing.T) {
    f := newHandlerFixture(t, `{"category":"Sports"}`)
    f.cfg.Watcher.MaxRetries = 3
    f.server.setUploadDown(true)
    before, err := os.Stat(f.video)
    if err != nil {
        t.Fatal(err)
    }

    // The file is never touched: only the watcher's retries bring it back
    startWatcherIn(t, f.cfg.Watcher.WatchPath, f.handler)

    failed := filepath.Join(f.failedDir, "clip.mp4")
    waitFor(t, "file moved to failed folder", func() bool {
        _, err := os.Stat(failed)
        return err == nil
    })
    if _, inits, _ := f.server.stats(); inits != 3 {
        t.Errorf("upload attempted %d times, want 3 (maxRetries)", inits)
    }
    if after, err := os.Stat(failed); err != nil || !after.ModTime().Equal(before.ModTime()) {
        t.Errorf("failed file was modified: %v", err)
    }
    if _, err := os.Stat(f.video); !os.IsNotExist(err) {
        t.Errorf("video still in watch folder: %v", err)
    }

    time.Sleep(200 * time.Millisecond)
    if _, inits, _ := f.server.stats(); inits != 3 {
        t.Errorf("upload attempted %d times after the move, want 3", inits)
    }
}

func TestWatcherPostponesWithoutUsingRetries(t *testing.T) {
    f := newHandlerFixture(t, `{"category":"Sports"}`) // maxRetries 1
    f.server.setMetadataDown(true)

    startWatcherIn(t, f.cfg.Watcher.WatchPath, f.handler)

    waitFor(t, "three postponed attempts", func() bool {
        fetches, _, _ := f.server.stats()
        return fetches >= 3
    })
    if entries, _ := os.ReadDir(f.failedDir); len(entries) != 0 {
        t.Errorf("failed folder has %d entries", len(entries))
    }

    f.server.setMetadataDown(false)
    waitFor(t, "file moved to done folder", func() bool {
        _, err := os.Stat(filepath.Join(f.donePath, "clip.mp4"))
        return err == nil
    })
    if _, inits, _ := f.server.stats(); inits != 1 {
        t.Errorf("upload started %d times, want 1", inits)
    }
}

func TestHandleFileWaitsForUserChannel(t *testing.T) {
    f := newHandlerFixture(t, `{"category":"Sports"}`)
    f.cfg.PeerTube.Defaults.ChannelID = 0
    var logs bytes.Buffer
    f.handler.logger = log.New(&logs, "", 0)

    // Server error: postponed, no upload, retries untouched
    f.assertNotUploaded(t, f.handler.HandleFile(f.video))
    if strings.Contains(logs.String(), "ERROR") {
        t.Errorf("unreachable channel lookup logged as a config error:\n%s", logs.String())
    }

    // No channel: a config problem, reported, file still postponed
    f.server.setUserResponse(`{"videoChannels":[]}`)
    err := f.handler.HandleFile(f.video)
    if !errors.Is(err, peertube.ErrNoVideoChannel) {
        t.Errorf("HandleFile error = %v, want ErrNoVideoChannel", err)
    }
    f.assertNotUploaded(t, err)
    if !strings.Contains(logs.String(), "ERROR: no channelId") {
        t.Errorf("missing channel not reported as an error:\n%s", logs.String())
    }

    f.server.setUserResponse(`{"videoChannels":[{"id":7}]}`)
    if err := f.handler.HandleFile(f.video); err != nil {
        t.Fatalf("HandleFile once the user has a channel: %v", err)
    }
    if _, _, initBody := f.server.stats(); initBody["channelId"] != float64(7) {
        t.Errorf("uploaded channelId = %v, want 7", initBody["channelId"])
    }
}

func TestRemovedFileDoesNotPassRetriesToNewFileWithSameName(t *testing.T) {
    f := newHandlerFixture(t, `{"category":"Sports"}`)
    f.cfg.Watcher.MaxRetries = 2
    f.server.setUploadDown(true)

    w := startWatcherIn(t, f.cfg.Watcher.WatchPath, f.handler)
    w.mu.Lock()
    w.uploadRetryDelay = time.Hour // the first file waits after its failure
    w.mu.Unlock()

    waitFor(t, "first attempt", func() bool {
        _, inits, _ := f.server.stats()
        return inits == 1 && pendingCount(w) == 1 && w.statusOf(f.video) == statusWaiting
    })
    if err := os.Remove(f.video); err != nil {
        t.Fatal(err)
    }
    waitFor(t, "removed file dropped", func() bool { return pendingCount(w) == 0 })

    w.mu.Lock()
    w.uploadRetryDelay = 50 * time.Millisecond
    w.mu.Unlock()
    writeFile(t, f.video, "another video")

    waitFor(t, "new file moved to failed folder", func() bool {
        _, err := os.Stat(filepath.Join(f.failedDir, "clip.mp4"))
        return err == nil
    })
    if _, inits, _ := f.server.stats(); inits != 3 {
        t.Errorf("upload attempted %d times, want 1 + 2 (full maxRetries for the new file)", inits)
    }
}

func TestHandleFileUploadsAfterChannelLookupRejectsExpiredToken(t *testing.T) {
    f := newHandlerFixture(t, `{"category":"Sports"}`)
    f.cfg.PeerTube.Defaults.ChannelID = 0
    f.server.setUserResponse(`{"videoChannels":[{"id":7}]}`)
    f.server.mu.Lock()
    f.server.expiredToken = "token-1" // the first login's token has expired by the lookup
    f.server.mu.Unlock()

    if err := f.handler.HandleFile(f.video); err != nil {
        t.Fatalf("HandleFile: %v", err)
    }
    if _, _, initBody := f.server.stats(); initBody["channelId"] != float64(7) {
        t.Errorf("uploaded channelId = %v, want 7", initBody["channelId"])
    }
    if _, err := os.Stat(filepath.Join(f.donePath, "clip.mp4")); err != nil {
        t.Errorf("video not moved to done folder: %v", err)
    }
}

func TestHandleFileReportsRejectedCredentials(t *testing.T) {
    f := newHandlerFixture(t, `{"category":"Sports"}`)
    f.cfg.PeerTube.Defaults.ChannelID = 0
    f.server.mu.Lock()
    f.server.rejectLogin = true
    f.server.mu.Unlock()
    var logs bytes.Buffer
    f.handler.logger = log.New(&logs, "", 0)

    err := f.handler.HandleFile(f.video)
    if !errors.Is(err, peertube.ErrAuthRejected) {
        t.Errorf("HandleFile error = %v, want ErrAuthRejected", err)
    }
    f.assertNotUploaded(t, err)
    if !strings.Contains(logs.String(), "ERROR: PeerTube rejected the credentials") {
        t.Errorf("rejected credentials not reported as an error:\n%s", logs.String())
    }
}
