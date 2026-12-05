package peertube

import (
    "bytes"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "mime"
    "net/http"
    "net/url"
    "os"
    "path/filepath"
    "strconv"
    "strings"
    "time"
)

const defaultChunkSize int64 = 10 * 1024 * 1024

// chunkRetryDelays is the backoff before each retry of a failed chunk; its
// length is the number of retries per chunk.
var chunkRetryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second}

const (
    // maxRetryAfterWaits bounds the server-requested (Retry-After) waits per chunk;
    // these waits do not use up the chunkRetryDelays budget.
    maxRetryAfterWaits = 3
    maxRetryAfter      = 10 * time.Minute
)

// videoMimeTypes covers the default watched extensions; mime.TypeByExtension
// depends on the OS (registry on Windows) and is only used as a fallback.
var videoMimeTypes = map[string]string{
    ".mp4":  "video/mp4",
    ".m4v":  "video/mp4",
    ".webm": "video/webm",
    ".mkv":  "video/x-matroska",
    ".avi":  "video/x-msvideo",
    ".mov":  "video/quicktime",
    ".flv":  "video/x-flv",
    ".ogv":  "video/ogg",
    ".mpeg": "video/mpeg",
    ".mpg":  "video/mpeg",
    ".ts":   "video/mp2t",
}

// statusError is an unexpected HTTP status from the PeerTube server.
type statusError struct {
    op     string
    status int
    text   string
    body   string
    // retryAfter is the server-requested wait on 429/503; 0 if none was given.
    retryAfter time.Duration
}

func (e *statusError) Error() string {
    return fmt.Sprintf("%s failed: %s - %s", e.op, e.text, e.body)
}

func newStatusError(op string, resp *http.Response) *statusError {
    body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
    se := &statusError{op: op, status: resp.StatusCode, text: resp.Status, body: string(body)}
    if resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests {
        se.retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
    }
    return se
}

// parseRetryAfter reads a Retry-After header (delta-seconds or HTTP-date),
// capped at maxRetryAfter. Returns 0 if the header is absent or invalid.
func parseRetryAfter(header string, now time.Time) time.Duration {
    if header == "" {
        return 0
    }
    var wait time.Duration
    if secs, err := strconv.ParseInt(header, 10, 64); err == nil {
        if secs < 0 {
            return 0
        }
        if secs > int64(maxRetryAfter/time.Second) {
            return maxRetryAfter
        }
        wait = time.Duration(secs) * time.Second
    } else if at, err := http.ParseTime(header); err == nil {
        wait = at.Sub(now)
    } else {
        return 0
    }
    if wait < 0 {
        return 0
    }
    return min(wait, maxRetryAfter)
}

func retryAfterOf(err error) time.Duration {
    var se *statusError
    if errors.As(err, &se) {
        return se.retryAfter
    }
    return 0
}

func isStatus(err error, status int) bool {
    var se *statusError
    return errors.As(err, &se) && se.status == status
}

// isRetryable reports whether retrying after err may help. Network errors,
// server errors, timeouts, range mismatches and rate limiting are retried;
// other client errors (bad request, quota, unsupported type, unknown upload) are not.
func isRetryable(err error) bool {
    var se *statusError
    if !errors.As(err, &se) {
        return true
    }
    switch se.status {
    case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests:
        return true
    }
    return se.status >= 500
}

// uploadState is the server's view of an upload session: either finished
// (video set) or waiting for bytes from offset onwards.
type uploadState struct {
    offset int64
    video  *uploadResponse
}

// SetChunkSize sets the size of each uploaded chunk in bytes; 0 or less selects the default (10 MB).
func (c *Client) SetChunkSize(size int64) {
    c.chunkSize = size
}

func (c *Client) effectiveChunkSize() int64 {
    if c.chunkSize <= 0 {
        return defaultChunkSize
    }
    return c.chunkSize
}

// Upload sends a video using PeerTube's resumable upload protocol, streaming
// it from disk in chunks. A failed chunk is retried from the offset the server
// reports; when retries run out the upload session is cancelled.
func (c *Client) Upload(videoPath string, attrs VideoAttributes) (*uploadResponse, error) {
    if c.currentToken() == "" {
        if err := c.ensureToken(); err != nil {
            return nil, fmt.Errorf("authentication required: %w", err)
        }
    }

    file, err := os.Open(videoPath)
    if err != nil {
        return nil, fmt.Errorf("opening video file: %w", err)
    }
    defer file.Close()

    info, err := file.Stat()
    if err != nil {
        return nil, fmt.Errorf("reading video file size: %w", err)
    }
    size := info.Size()
    if size == 0 {
        return nil, fmt.Errorf("video file is empty")
    }

    uploadURL, existing, err := c.initResumableUpload(videoPath, size, attrs)
    if err != nil {
        return nil, err
    }

    result, err := c.sendChunks(file, size, uploadURL, existing)
    if err != nil {
        c.cancelResumableUpload(uploadURL)
        return nil, err
    }
    return result, nil
}

// initResumableUpload creates the upload session and returns its absolute URL.
// existing is true when the server reports a session for this file already exists.
func (c *Client) initResumableUpload(videoPath string, size int64, attrs VideoAttributes) (string, bool, error) {
    body, err := json.Marshal(resumableInitBody(filepath.Base(videoPath), attrs))
    if err != nil {
        return "", false, fmt.Errorf("encoding upload metadata: %w", err)
    }

    var resp *http.Response
    for reauthed := false; ; reauthed = true {
        req, err := http.NewRequest(http.MethodPost, c.baseURL+"/api/v1/videos/upload-resumable", bytes.NewReader(body))
        if err != nil {
            return "", false, fmt.Errorf("creating upload init request: %w", err)
        }
        token := c.currentToken()
        req.Header.Set("Authorization", "Bearer "+token)
        req.Header.Set("Content-Type", "application/json")
        req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(size, 10))
        req.Header.Set("X-Upload-Content-Type", videoMimeType(videoPath))

        resp, err = c.httpClient.Do(req)
        if err != nil {
            return "", false, fmt.Errorf("upload init request: %w", err)
        }
        if resp.StatusCode != http.StatusUnauthorized || reauthed {
            break
        }
        resp.Body.Close()
        if err := c.reauthenticate(token); err != nil {
            return "", false, fmt.Errorf("re-authenticating: %w", err)
        }
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
        return "", false, newStatusError("upload init", resp)
    }

    location := resp.Header.Get("Location")
    if location == "" {
        return "", false, fmt.Errorf("upload init: server returned %s without a Location header", resp.Status)
    }
    uploadURL, err := c.resolveURL(location)
    if err != nil {
        return "", false, fmt.Errorf("upload init: invalid Location header %q: %w", location, err)
    }
    return uploadURL, resp.StatusCode == http.StatusOK, nil
}

func resumableInitBody(filename string, attrs VideoAttributes) map[string]interface{} {
    fields := map[string]interface{}{
        "channelId":       attrs.ChannelID,
        "name":            attrs.Name,
        "filename":        filename,
        "language":        attrs.Language,
        "downloadEnabled": attrs.DownloadEnabled,
        "waitTranscoding": attrs.WaitTranscoding,
        "nsfw":            attrs.NSFW,
    }

    // 0 means not set; omitting the field lets the server apply its default
    if attrs.Category > 0 {
        fields["category"] = attrs.Category
    }
    if attrs.Licence > 0 {
        fields["licence"] = attrs.Licence
    }
    if attrs.Privacy > 0 {
        fields["privacy"] = attrs.Privacy
    }

    if attrs.Description != "" {
        fields["description"] = attrs.Description
    }

    if !attrs.CommentsEnabled {
        fields["commentsPolicy"] = 2 // DISABLED = 2
    }

    // PeerTube rejects an empty tags array (minItems: 1)
    if len(attrs.Tags) > 0 {
        fields["tags"] = attrs.Tags
    }

    return fields
}

// sendChunks uploads the file from wherever the server's session stands
// until the server answers with the created video.
func (c *Client) sendChunks(file *os.File, size int64, uploadURL string, resync bool) (*uploadResponse, error) {
    chunkSize := c.effectiveChunkSize()
    var offset int64
    retries := 0
    retryAfterWaits := 0
    reauthed := false

    for {
        var state *uploadState
        var err error
        token := c.currentToken()
        if resync {
            state, err = c.queryUploadOffset(uploadURL, size)
        } else {
            state, err = c.putChunk(uploadURL, file, offset, min(offset+chunkSize, size), size)
        }

        if err == nil {
            if state.video != nil {
                return state.video, nil
            }
            if state.offset >= size {
                return nil, fmt.Errorf("server reports %d of %d bytes received but returned no video", state.offset, size)
            }
            if !resync {
                retries = 0
                retryAfterWaits = 0
            }
            offset = state.offset
            resync = false
            continue
        }

        if isStatus(err, http.StatusUnauthorized) && !reauthed {
            reauthed = true
            if aerr := c.reauthenticate(token); aerr != nil {
                return nil, fmt.Errorf("re-authenticating: %w", aerr)
            }
            resync = true
            continue
        }

        if wait := retryAfterOf(err); wait > 0 {
            if retryAfterWaits >= maxRetryAfterWaits {
                return nil, fmt.Errorf("uploading chunk at offset %d of %d (after %d server-requested waits): %w", offset, size, retryAfterWaits, err)
            }
            c.sleep(wait)
            retryAfterWaits++
            resync = true
            continue
        }

        if !isRetryable(err) || retries >= len(chunkRetryDelays) {
            return nil, fmt.Errorf("uploading chunk at offset %d of %d (after %d retries): %w", offset, size, retries, err)
        }
        c.sleep(chunkRetryDelays[retries])
        retries++
        resync = true
    }
}

// putChunk sends bytes [start, end) of the file, streamed straight from disk.
func (c *Client) putChunk(uploadURL string, file *os.File, start, end, size int64) (*uploadState, error) {
    length := end - start
    req, err := http.NewRequest(http.MethodPut, uploadURL, io.NewSectionReader(file, start, length))
    if err != nil {
        return nil, fmt.Errorf("creating chunk request: %w", err)
    }
    req.ContentLength = length
    req.Header.Set("Content-Type", "application/octet-stream")
    req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, size))

    state, err := c.doUploadRequest(req, "chunk upload")
    if err != nil {
        return nil, err
    }
    if state.video == nil && state.offset <= start {
        return nil, fmt.Errorf("chunk upload: server stored no new bytes (next offset %d)", state.offset)
    }
    return state, nil
}

// queryUploadOffset asks the server how many bytes of the upload it holds.
func (c *Client) queryUploadOffset(uploadURL string, size int64) (*uploadState, error) {
    req, err := http.NewRequest(http.MethodPut, uploadURL, http.NoBody)
    if err != nil {
        return nil, fmt.Errorf("creating upload status request: %w", err)
    }
    req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
    return c.doUploadRequest(req, "upload status")
}

// doUploadRequest sends a PUT to the upload session and interprets
// 308 (incomplete, Range tells what is stored) and 200 (video created).
func (c *Client) doUploadRequest(req *http.Request, op string) (*uploadState, error) {
    req.Header.Set("Authorization", "Bearer "+c.currentToken())

    resp, err := c.httpClient.Do(req)
    if err != nil {
        return nil, fmt.Errorf("%s request: %w", op, err)
    }
    defer resp.Body.Close()

    switch resp.StatusCode {
    case http.StatusPermanentRedirect:
        offset, err := nextOffset(resp.Header.Get("Range"))
        if err != nil {
            return nil, fmt.Errorf("%s: %w", op, err)
        }
        return &uploadState{offset: offset}, nil
    case http.StatusOK, http.StatusCreated:
        var result uploadResponse
        if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
            return nil, fmt.Errorf("decoding upload response: %w", err)
        }
        return &uploadState{video: &result}, nil
    }
    return nil, newStatusError(op, resp)
}

// cancelResumableUpload deletes the upload session so the server discards
// the partial file. Best effort: errors are ignored.
func (c *Client) cancelResumableUpload(uploadURL string) {
    req, err := http.NewRequest(http.MethodDelete, uploadURL, http.NoBody)
    if err != nil {
        return
    }
    // PeerTube documents Content-Length: 0 as required; "identity" makes Go send it for DELETE
    req.TransferEncoding = []string{"identity"}
    req.Header.Set("Authorization", "Bearer "+c.currentToken())

    resp, err := c.httpClient.Do(req)
    if err != nil {
        return
    }
    io.Copy(io.Discard, resp.Body)
    resp.Body.Close()
}

// nextOffset parses a "bytes=0-<last>" Range header into the next byte to send.
// No header means the server holds nothing yet.
func nextOffset(rangeHeader string) (int64, error) {
    if rangeHeader == "" {
        return 0, nil
    }
    spec, ok := strings.CutPrefix(rangeHeader, "bytes=")
    if !ok {
        return 0, fmt.Errorf("unexpected Range header %q", rangeHeader)
    }
    _, last, ok := strings.Cut(spec, "-")
    if !ok {
        return 0, fmt.Errorf("unexpected Range header %q", rangeHeader)
    }
    n, err := strconv.ParseInt(last, 10, 64)
    if err != nil {
        return 0, fmt.Errorf("unexpected Range header %q", rangeHeader)
    }
    return n + 1, nil
}

func (c *Client) resolveURL(location string) (string, error) {
    base, err := url.Parse(c.baseURL + "/")
    if err != nil {
        return "", err
    }
    ref, err := url.Parse(location)
    if err != nil {
        return "", err
    }
    return base.ResolveReference(ref).String(), nil
}

func videoMimeType(path string) string {
    ext := strings.ToLower(filepath.Ext(path))
    if t, ok := videoMimeTypes[ext]; ok {
        return t
    }
    if t := mime.TypeByExtension(ext); t != "" {
        return t
    }
    return "application/octet-stream"
}
