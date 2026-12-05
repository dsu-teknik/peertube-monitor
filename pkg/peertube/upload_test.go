package peertube

import (
    "bytes"
    "encoding/json"
    "fmt"
    "io"
    "math/rand"
    "net/http"
    "net/http/httptest"
    "os"
    "path/filepath"
    "strconv"
    "strings"
    "sync"
    "testing"
    "time"
)

const (
    uploadPath = "/api/v1/videos/upload-resumable"
    uploadID   = "471e97554f21dec3b8bb5d4602939c51"
)

// fakePeerTube simulates the server side of PeerTube's resumable upload protocol.
type fakePeerTube struct {
    t *testing.T

    absoluteLocation bool
    // existing, if set, is already stored when the upload starts; init then answers 200.
    existing []byte
    // failChunk, if set, is called for every chunk PUT with its 1-based number and
    // the chunk body; returning a status != 0 stores the first `keep` bytes and fails.
    failChunk func(n int, body []byte) (status int, keep int)
    // retryAfter, if set, is sent as the Retry-After header of simulated failures.
    retryAfter string
    // checkInitToken makes the init POST answer 401 unless it carries the fresh token.
    checkInitToken bool

    // waits records the client's sleeps; only touched by the client goroutine.
    waits []time.Duration

    mu            sync.Mutex
    initHeaders   http.Header
    initBody      map[string]interface{}
    received      []byte
    total         int64
    chunkPuts     int
    contentRanges []string
    tokens        []string
    initTokens    []string
    tokenRequests int
    deleted       bool
}

func (f *fakePeerTube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
    f.mu.Lock()
    defer f.mu.Unlock()

    switch {
    case r.Method == http.MethodGet && r.URL.Path == "/api/v1/oauth-clients/local":
        fmt.Fprint(w, `{"client_id":"id","client_secret":"secret"}`)
    case r.Method == http.MethodPost && r.URL.Path == "/api/v1/users/token":
        f.tokenRequests++
        fmt.Fprint(w, `{"access_token":"fresh-token"}`)
    case r.Method == http.MethodPost && r.URL.Path == uploadPath:
        f.initTokens = append(f.initTokens, r.Header.Get("Authorization"))
        if f.checkInitToken && r.Header.Get("Authorization") != "Bearer fresh-token" {
            http.Error(w, "unauthorized", http.StatusUnauthorized)
            return
        }
        f.initHeaders = r.Header.Clone()
        if err := json.NewDecoder(r.Body).Decode(&f.initBody); err != nil {
            f.t.Errorf("init body is not JSON: %v", err)
        }
        f.total, _ = strconv.ParseInt(r.Header.Get("X-Upload-Content-Length"), 10, 64)
        location := uploadPath + "?upload_id=" + uploadID
        if f.absoluteLocation {
            location = "http://" + r.Host + location
        }
        w.Header().Set("Location", location)
        if len(f.existing) > 0 {
            f.received = append([]byte(nil), f.existing...)
            w.WriteHeader(http.StatusOK)
            return
        }
        w.WriteHeader(http.StatusCreated)
    case r.URL.Path == uploadPath && r.URL.Query().Get("upload_id") != uploadID:
        http.Error(w, "upload not found", http.StatusNotFound)
    case r.Method == http.MethodPut:
        f.handlePut(w, r)
    case r.Method == http.MethodDelete:
        f.deleted = true
        w.WriteHeader(http.StatusNoContent)
    default:
        http.Error(w, "unexpected request", http.StatusBadRequest)
    }
}

func (f *fakePeerTube) handlePut(w http.ResponseWriter, r *http.Request) {
    contentRange := r.Header.Get("Content-Range")
    f.contentRanges = append(f.contentRanges, contentRange)
    f.tokens = append(f.tokens, r.Header.Get("Authorization"))

    if r.Header.Get("Authorization") != "Bearer fresh-token" {
        http.Error(w, "unauthorized", http.StatusUnauthorized)
        return
    }

    if contentRange != fmt.Sprintf("bytes */%d", f.total) {
        var start, end, total int64
        if _, err := fmt.Sscanf(contentRange, "bytes %d-%d/%d", &start, &end, &total); err != nil {
            http.Error(w, "bad Content-Range", http.StatusBadRequest)
            return
        }
        if start != int64(len(f.received)) || total != f.total {
            http.Error(w, "chunk doesn't match range", http.StatusConflict)
            return
        }
        body, _ := io.ReadAll(r.Body)
        if int64(len(body)) != end-start+1 || r.ContentLength != int64(len(body)) {
            f.t.Errorf("chunk %s: got %d bytes, Content-Length %d", contentRange, len(body), r.ContentLength)
        }
        f.chunkPuts++
        if f.failChunk != nil {
            if status, keep := f.failChunk(f.chunkPuts, body); status != 0 {
                f.received = append(f.received, body[:keep]...)
                if f.retryAfter != "" {
                    w.Header().Set("Retry-After", f.retryAfter)
                }
                http.Error(w, "simulated failure", status)
                return
            }
        }
        f.received = append(f.received, body...)
    }

    if int64(len(f.received)) == f.total {
        fmt.Fprint(w, `{"video":{"id":42,"uuid":"9c9de5e8-0a1e-484a-b099-e80766180a6d","name":"clip"}}`)
        return
    }
    // Like node-uploadx, always send Range; with nothing stored it reads "bytes=0--1"
    w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(f.received)-1))
    w.WriteHeader(http.StatusPermanentRedirect)
}

func writeTestVideo(t *testing.T, size int) (string, []byte) {
    t.Helper()
    data := make([]byte, size)
    rand.New(rand.NewSource(1)).Read(data)
    path := filepath.Join(t.TempDir(), "clip.mp4")
    if err := os.WriteFile(path, data, 0644); err != nil {
        t.Fatal(err)
    }
    return path, data
}

func newTestClient(t *testing.T, fake *fakePeerTube, chunkSize int64) *Client {
    t.Helper()
    fake.t = t
    srv := httptest.NewServer(fake)
    t.Cleanup(srv.Close)

    c := NewClient(srv.URL, "user", "pass")
    c.sleep = func(d time.Duration) { fake.waits = append(fake.waits, d) }
    c.token = "fresh-token"
    c.SetChunkSize(chunkSize)
    return c
}

func testAttrs() VideoAttributes {
    return VideoAttributes{ChannelID: 3, Name: "clip", Category: 5, Licence: 7, Language: "da", Privacy: 1, CommentsEnabled: true}
}

func TestUploadSendsChunksAndReassemblesFile(t *testing.T) {
    fake := &fakePeerTube{absoluteLocation: true}
    c := newTestClient(t, fake, 64*1024)
    path, data := writeTestVideo(t, 300*1024)

    result, err := c.Upload(path, testAttrs())
    if err != nil {
        t.Fatalf("Upload: %v", err)
    }

    if result.Video.UUID != "9c9de5e8-0a1e-484a-b099-e80766180a6d" || result.Video.ID != 42 {
        t.Errorf("unexpected result: %+v", result.Video)
    }
    if !bytes.Equal(fake.received, data) {
        t.Errorf("server received %d bytes that differ from the %d-byte file", len(fake.received), len(data))
    }
    want := []string{
        "bytes 0-65535/307200",
        "bytes 65536-131071/307200",
        "bytes 131072-196607/307200",
        "bytes 196608-262143/307200",
        "bytes 262144-307199/307200",
    }
    if strings.Join(fake.contentRanges, "|") != strings.Join(want, "|") {
        t.Errorf("Content-Range headers:\n got %q\nwant %q", fake.contentRanges, want)
    }
    if got := fake.initHeaders.Get("X-Upload-Content-Length"); got != "307200" {
        t.Errorf("X-Upload-Content-Length = %q", got)
    }
    if got := fake.initHeaders.Get("X-Upload-Content-Type"); got != "video/mp4" {
        t.Errorf("X-Upload-Content-Type = %q", got)
    }
    if got := fake.initHeaders.Get("Content-Type"); got != "application/json" {
        t.Errorf("init Content-Type = %q", got)
    }
    if fake.initBody["filename"] != "clip.mp4" || fake.initBody["name"] != "clip" || fake.initBody["channelId"] != 3.0 {
        t.Errorf("unexpected init body: %v", fake.initBody)
    }
    if _, ok := fake.initBody["commentsPolicy"]; ok {
        t.Errorf("commentsPolicy sent although comments are enabled")
    }
    if fake.deleted {
        t.Errorf("successful upload must not be deleted")
    }
}

func TestUploadResumesFromServerOffsetAfterFailedChunk(t *testing.T) {
    fake := &fakePeerTube{
        failChunk: func(n int, body []byte) (int, int) {
            if n == 2 {
                return http.StatusBadGateway, 1000 // server kept part of the chunk
            }
            return 0, 0
        },
    }
    c := newTestClient(t, fake, 64*1024)
    path, data := writeTestVideo(t, 200*1024)

    if _, err := c.Upload(path, testAttrs()); err != nil {
        t.Fatalf("Upload: %v", err)
    }

    if !bytes.Equal(fake.received, data) {
        t.Errorf("server received %d bytes that differ from the %d-byte file", len(fake.received), len(data))
    }
    want := []string{
        "bytes 0-65535/204800",
        "bytes 65536-131071/204800",
        "bytes */204800",
        "bytes 66536-132071/204800",
        "bytes 132072-197607/204800",
        "bytes 197608-204799/204800",
    }
    if strings.Join(fake.contentRanges, "|") != strings.Join(want, "|") {
        t.Errorf("Content-Range headers:\n got %q\nwant %q", fake.contentRanges, want)
    }
}

func TestUploadExactMultipleOfChunkSize(t *testing.T) {
    fake := &fakePeerTube{}
    c := newTestClient(t, fake, 64*1024)
    path, data := writeTestVideo(t, 256*1024)

    if _, err := c.Upload(path, testAttrs()); err != nil {
        t.Fatalf("Upload: %v", err)
    }
    if !bytes.Equal(fake.received, data) {
        t.Errorf("server received %d bytes that differ from the %d-byte file", len(fake.received), len(data))
    }
    want := []string{
        "bytes 0-65535/262144",
        "bytes 65536-131071/262144",
        "bytes 131072-196607/262144",
        "bytes 196608-262143/262144",
    }
    if strings.Join(fake.contentRanges, "|") != strings.Join(want, "|") {
        t.Errorf("Content-Range headers:\n got %q\nwant %q", fake.contentRanges, want)
    }
}

func TestUploadContinuesExistingSession(t *testing.T) {
    path, data := writeTestVideo(t, 200*1024)
    fake := &fakePeerTube{existing: data[:70000]}
    c := newTestClient(t, fake, 64*1024)

    if _, err := c.Upload(path, testAttrs()); err != nil {
        t.Fatalf("Upload: %v", err)
    }
    if !bytes.Equal(fake.received, data) {
        t.Errorf("server received %d bytes that differ from the %d-byte file", len(fake.received), len(data))
    }
    want := []string{
        "bytes */204800",
        "bytes 70000-135535/204800",
        "bytes 135536-201071/204800",
        "bytes 201072-204799/204800",
    }
    if strings.Join(fake.contentRanges, "|") != strings.Join(want, "|") {
        t.Errorf("Content-Range headers:\n got %q\nwant %q", fake.contentRanges, want)
    }
    if len(fake.waits) != 0 {
        t.Errorf("waits = %v, want none", fake.waits)
    }
}

func TestUploadRetryAfterDoesNotUseRetryBudget(t *testing.T) {
    fake := &fakePeerTube{}
    // Three plain failures use up the retry budget; two Retry-After waits must still be allowed.
    fake.failChunk = func(n int, body []byte) (int, int) {
        switch {
        case n <= 3:
            return http.StatusInternalServerError, 0
        case n <= 5:
            fake.retryAfter = "300"
            return http.StatusServiceUnavailable, 0
        }
        return 0, 0
    }
    c := newTestClient(t, fake, 64*1024)
    path, data := writeTestVideo(t, 100*1024)

    if _, err := c.Upload(path, testAttrs()); err != nil {
        t.Fatalf("Upload: %v", err)
    }
    if !bytes.Equal(fake.received, data) {
        t.Errorf("server received %d bytes that differ from the %d-byte file", len(fake.received), len(data))
    }
    want := append(append([]time.Duration{}, chunkRetryDelays...), 300*time.Second, 300*time.Second)
    if fmt.Sprint(fake.waits) != fmt.Sprint(want) {
        t.Errorf("waits = %v, want %v", fake.waits, want)
    }
}

func TestUploadResolvesRelativeLocation(t *testing.T) {
    fake := &fakePeerTube{absoluteLocation: false}
    c := newTestClient(t, fake, 128*1024)
    path, data := writeTestVideo(t, 100*1024)

    if _, err := c.Upload(path, testAttrs()); err != nil {
        t.Fatalf("Upload: %v", err)
    }
    if !bytes.Equal(fake.received, data) {
        t.Errorf("file not uploaded through the relative Location")
    }
}

func TestUploadGivesUpAndDeletesSession(t *testing.T) {
    fake := &fakePeerTube{
        failChunk: func(n int, body []byte) (int, int) { return http.StatusInternalServerError, 0 },
    }
    c := newTestClient(t, fake, 64*1024)
    path, _ := writeTestVideo(t, 200*1024)

    _, err := c.Upload(path, testAttrs())
    if err == nil {
        t.Fatal("expected Upload to fail")
    }
    if fake.chunkPuts != 1+len(chunkRetryDelays) {
        t.Errorf("chunk sent %d times, want %d", fake.chunkPuts, 1+len(chunkRetryDelays))
    }
    if !fake.deleted {
        t.Errorf("upload session was not deleted after giving up")
    }
    if want := chunkRetryDelays; fmt.Sprint(fake.waits) != fmt.Sprint(want) {
        t.Errorf("waits = %v, want %v", fake.waits, want)
    }
}

func TestUploadHonoursRetryAfterOnFinalChunk(t *testing.T) {
    fake := &fakePeerTube{
        retryAfter: "300",
        failChunk: func(n int, body []byte) (int, int) {
            if n == 2 || n == 3 { // the final chunk, twice
                return http.StatusServiceUnavailable, 0
            }
            return 0, 0
        },
    }
    c := newTestClient(t, fake, 64*1024)
    path, data := writeTestVideo(t, 100*1024)

    if _, err := c.Upload(path, testAttrs()); err != nil {
        t.Fatalf("Upload: %v", err)
    }
    if !bytes.Equal(fake.received, data) {
        t.Errorf("server received %d bytes that differ from the %d-byte file", len(fake.received), len(data))
    }
    if fake.deleted {
        t.Errorf("successful upload must not be deleted")
    }
    want := []time.Duration{300 * time.Second, 300 * time.Second}
    if fmt.Sprint(fake.waits) != fmt.Sprint(want) {
        t.Errorf("waits = %v, want %v", fake.waits, want)
    }
}

func TestUploadGivesUpAfterRepeatedRetryAfter(t *testing.T) {
    fake := &fakePeerTube{
        retryAfter: "300",
        failChunk:  func(n int, body []byte) (int, int) { return http.StatusServiceUnavailable, 0 },
    }
    c := newTestClient(t, fake, 64*1024)
    path, _ := writeTestVideo(t, 100*1024)

    if _, err := c.Upload(path, testAttrs()); err == nil {
        t.Fatal("expected Upload to fail")
    }
    if fake.chunkPuts != 1+maxRetryAfterWaits {
        t.Errorf("chunk sent %d times, want %d", fake.chunkPuts, 1+maxRetryAfterWaits)
    }
    if want := []time.Duration{300 * time.Second, 300 * time.Second, 300 * time.Second}; fmt.Sprint(fake.waits) != fmt.Sprint(want) {
        t.Errorf("waits = %v, want %v", fake.waits, want)
    }
    if !fake.deleted {
        t.Errorf("upload session was not deleted after giving up")
    }
}

func TestParseRetryAfter(t *testing.T) {
    now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
    tests := []struct {
        header string
        want   time.Duration
    }{
        {"", 0},
        {"300", 300 * time.Second},
        {"0", 0},
        {"-5", 0},
        {"86400", maxRetryAfter},
        {"soon", 0},
        {now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second},
        {now.Add(-time.Minute).Format(http.TimeFormat), 0},
        {now.Add(time.Hour).Format(http.TimeFormat), maxRetryAfter},
    }
    for _, tt := range tests {
        if got := parseRetryAfter(tt.header, now); got != tt.want {
            t.Errorf("parseRetryAfter(%q) = %v, want %v", tt.header, got, tt.want)
        }
    }
}

func TestUploadDoesNotRetryNonRetryableStatus(t *testing.T) {
    fake := &fakePeerTube{
        failChunk: func(n int, body []byte) (int, int) { return http.StatusUnprocessableEntity, 0 },
    }
    c := newTestClient(t, fake, 64*1024)
    path, _ := writeTestVideo(t, 200*1024)

    if _, err := c.Upload(path, testAttrs()); err == nil {
        t.Fatal("expected Upload to fail")
    }
    if fake.chunkPuts != 1 {
        t.Errorf("chunk sent %d times, want 1", fake.chunkPuts)
    }
    if !fake.deleted {
        t.Errorf("upload session was not deleted after giving up")
    }
}

func TestUploadReauthenticatesOnUnauthorized(t *testing.T) {
    fake := &fakePeerTube{}
    c := newTestClient(t, fake, 64*1024)
    path, data := writeTestVideo(t, 100*1024)
    // The init request is not token-checked by the fake; chunk PUTs reject the stale token.
    c.token = "expired-token"

    if _, err := c.Upload(path, testAttrs()); err != nil {
        t.Fatalf("Upload: %v", err)
    }
    if !bytes.Equal(fake.received, data) {
        t.Errorf("file not uploaded after re-authentication")
    }
    if fake.tokens[0] != "Bearer expired-token" || c.token != "fresh-token" {
        t.Errorf("expected a 401 with the old token followed by re-authentication, tokens: %v", fake.tokens)
    }
}

func TestUploadReauthenticatesOnUnauthorizedInit(t *testing.T) {
    fake := &fakePeerTube{checkInitToken: true}
    c := newTestClient(t, fake, 64*1024)
    path, data := writeTestVideo(t, 100*1024)
    c.token = "expired-token"

    if _, err := c.Upload(path, testAttrs()); err != nil {
        t.Fatalf("Upload: %v", err)
    }
    if !bytes.Equal(fake.received, data) {
        t.Errorf("file not uploaded after re-authentication")
    }
    if fake.tokenRequests != 1 {
        t.Errorf("authenticated %d times, want 1", fake.tokenRequests)
    }
    want := []string{"Bearer expired-token", "Bearer fresh-token"}
    if strings.Join(fake.initTokens, "|") != strings.Join(want, "|") {
        t.Errorf("init tokens = %q, want %q", fake.initTokens, want)
    }
    for _, tok := range fake.tokens {
        if tok != "Bearer fresh-token" {
            t.Errorf("chunk sent with stale token: %v", fake.tokens)
            break
        }
    }
}

func TestNextOffset(t *testing.T) {
    tests := []struct {
        header string
        want   int64
        ok     bool
    }{
        {"", 0, true},
        {"bytes=0-262143", 262144, true},
        {"bytes=0-0", 1, true},
        {"bytes=0--1", 0, true}, // what node-uploadx sends when nothing is stored
        {"0-100", 0, false},
        {"bytes=0-x", 0, false},
    }
    for _, tt := range tests {
        got, err := nextOffset(tt.header)
        if (err == nil) != tt.ok || got != tt.want {
            t.Errorf("nextOffset(%q) = %d, %v; want %d, ok=%v", tt.header, got, err, tt.want, tt.ok)
        }
    }
}
