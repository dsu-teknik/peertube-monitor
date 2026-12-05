package watcher

import (
    "fmt"
    "io"
    "log"
    "os"
    "path/filepath"
    "sync"
    "sync/atomic"
    "testing"
    "time"
)

const testTimeout = 5 * time.Second

// startWatcher watches a new temp dir for .mp4 files with short delays and
// stops the watcher when the test ends.
func startWatcher(t *testing.T, handler FileHandler) (*Watcher, string) {
    t.Helper()
    dir := t.TempDir()
    return startWatcherIn(t, dir, handler), dir
}

func startWatcherIn(t *testing.T, dir string, handler FileHandler) *Watcher {
    t.Helper()
    w, err := New(dir, []string{".mp4"}, 0, handler, log.New(io.Discard, "", 0))
    if err != nil {
        t.Fatal(err)
    }
    w.settleTime = 50 * time.Millisecond
    w.retryLaterDelay = 50 * time.Millisecond
    w.uploadRetryDelay = 50 * time.Millisecond

    started := make(chan error, 1)
    go func() { started <- w.Start() }()
    t.Cleanup(func() {
        w.Stop()
        select {
        case err := <-started:
            if err != nil {
                t.Errorf("Start: %v", err)
            }
        case <-time.After(testTimeout):
            t.Error("Start did not return after Stop")
        }
    })
    return w
}

func writeFile(t *testing.T, path, data string) {
    t.Helper()
    if err := os.WriteFile(path, []byte(data), 0644); err != nil {
        t.Fatal(err)
    }
}

func appendFile(t *testing.T, path, data string) {
    t.Helper()
    if err := appendTo(path, data); err != nil {
        t.Fatal(err)
    }
}

func appendTo(path, data string) error {
    f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
    if err != nil {
        return err
    }
    defer f.Close()
    _, err = f.WriteString(data)
    return err
}

// expectCall waits for the handler to be called with want.
func expectCall(t *testing.T, calls <-chan string, want string) {
    t.Helper()
    select {
    case got := <-calls:
        if got != want {
            t.Fatalf("handled %s, want %s", got, want)
        }
    case <-time.After(testTimeout):
        t.Fatalf("%s was not handled", want)
    }
}

// expectNoCall checks that the handler is not called for a while.
func expectNoCall(t *testing.T, calls <-chan string, wait time.Duration) {
    t.Helper()
    select {
    case got := <-calls:
        t.Fatalf("%s was handled again", got)
    case <-time.After(wait):
    }
}

func pendingCount(w *Watcher) int {
    w.mu.Lock()
    defer w.mu.Unlock()
    return len(w.pendingFiles)
}

// changedRecorded reports whether path is being handled and marked changed.
func (w *Watcher) changedRecorded(path string) bool {
    w.mu.Lock()
    defer w.mu.Unlock()
    state, ok := w.pendingFiles[path]
    return ok && state.status == statusUploading && state.changed
}

// statusOf returns the tracked status of path, or -1 if it is not tracked.
func (w *Watcher) statusOf(path string) fileStatus {
    w.mu.Lock()
    defer w.mu.Unlock()
    if state, ok := w.pendingFiles[path]; ok {
        return state.status
    }
    return -1
}

// recordingHandler records calls and the highest number of concurrent calls.
type recordingHandler struct {
    duration time.Duration
    calls    chan string

    mu          sync.Mutex
    inFlight    int
    maxInFlight int
}

func (h *recordingHandler) HandleFile(path string) error {
    h.mu.Lock()
    h.inFlight++
    if h.inFlight > h.maxInFlight {
        h.maxInFlight = h.inFlight
    }
    h.mu.Unlock()

    time.Sleep(h.duration)

    h.mu.Lock()
    h.inFlight--
    h.mu.Unlock()
    h.calls <- path
    return nil
}

func (h *recordingHandler) peak() int {
    h.mu.Lock()
    defer h.mu.Unlock()
    return h.maxInFlight
}

func TestFilesDroppedTogetherAreUploadedOneAtATime(t *testing.T) {
    handler := &recordingHandler{duration: 100 * time.Millisecond, calls: make(chan string, 20)}
    w, dir := startWatcher(t, handler)

    want := map[string]bool{}
    for i := 1; i <= 4; i++ {
        path := filepath.Join(dir, fmt.Sprintf("clip%d.mp4", i))
        want[path] = true
        // Several writes per file: repeated events must not queue it twice
        writeFile(t, path, "video")
        appendFile(t, path, " data")
        appendFile(t, path, " more")
    }

    for i := 0; i < 4; i++ {
        select {
        case got := <-handler.calls:
            if !want[got] {
                t.Fatalf("unexpected or repeated call for %s", got)
            }
            delete(want, got)
        case <-time.After(testTimeout):
            t.Fatalf("not handled: %v", want)
        }
    }
    expectNoCall(t, handler.calls, 300*time.Millisecond)

    if n := handler.peak(); n != 1 {
        t.Errorf("%d files were handled at the same time, want 1", n)
    }
    if n := pendingCount(w); n != 0 {
        t.Errorf("%d files still pending", n)
    }
}

func TestExistingFilesAreQueued(t *testing.T) {
    dir := t.TempDir()
    for i := 1; i <= 3; i++ {
        writeFile(t, filepath.Join(dir, fmt.Sprintf("clip%d.mp4", i)), "video data")
    }
    writeFile(t, filepath.Join(dir, "notes.txt"), "not a video")

    handler := &recordingHandler{duration: 50 * time.Millisecond, calls: make(chan string, 20)}
    startWatcherIn(t, dir, handler)

    for i := 1; i <= 3; i++ {
        select {
        case <-handler.calls:
        case <-time.After(testTimeout):
            t.Fatalf("%d of 3 existing files handled", i-1)
        }
    }
    expectNoCall(t, handler.calls, 300*time.Millisecond)
    if n := handler.peak(); n != 1 {
        t.Errorf("%d files were handled at the same time, want 1", n)
    }
}

// postponingHandler returns ErrRetryLater for the first `postpone` calls.
type postponingHandler struct {
    mu       sync.Mutex
    postpone int
    calls    chan string
}

func (h *postponingHandler) HandleFile(path string) error {
    h.calls <- path
    h.mu.Lock()
    defer h.mu.Unlock()
    if h.postpone > 0 {
        h.postpone--
        return fmt.Errorf("%w: server unreachable", ErrRetryLater)
    }
    return nil
}

func TestPostponedFileIsOfferedAgain(t *testing.T) {
    handler := &postponingHandler{postpone: 2, calls: make(chan string, 10)}
    w, dir := startWatcher(t, handler)
    path := filepath.Join(dir, "clip.mp4")
    writeFile(t, path, "video data")

    for i := 0; i < 3; i++ {
        expectCall(t, handler.calls, path)
    }
    expectNoCall(t, handler.calls, 300*time.Millisecond)
    if n := pendingCount(w); n != 0 {
        t.Errorf("%d files still pending", n)
    }
}

// changingHandler modifies the file during its first call, as if it were
// still being written, waits until the watcher has recorded the change, then
// postpones the file.
type changingHandler struct {
    w     atomic.Pointer[Watcher]
    calls chan string

    mu         sync.Mutex
    first      bool
    err        error // from modifying the file
    sawChanged bool  // the watcher recorded the change during the call
}

func (h *changingHandler) HandleFile(path string) error {
    h.mu.Lock()
    first := !h.first
    h.first = true
    h.mu.Unlock()

    if first {
        err := appendTo(path, " more")
        saw := false
        for deadline := time.Now().Add(testTimeout); err == nil && time.Now().Before(deadline); {
            if h.w.Load().changedRecorded(path) {
                saw = true
                break
            }
            time.Sleep(10 * time.Millisecond)
        }
        h.mu.Lock()
        h.err, h.sawChanged = err, saw
        h.mu.Unlock()
    }
    h.calls <- path
    if first {
        return fmt.Errorf("%w: server unreachable", ErrRetryLater)
    }
    return nil
}

func TestFileChangedDuringHandlingIsOfferedOnceAfterSettling(t *testing.T) {
    handler := &changingHandler{calls: make(chan string, 10)}
    w, dir := startWatcher(t, handler)
    handler.w.Store(w)
    w.mu.Lock()
    w.retryLaterDelay = time.Hour // only settling can bring it back in time
    w.mu.Unlock()
    path := filepath.Join(dir, "clip.mp4")
    writeFile(t, path, "video data")

    expectCall(t, handler.calls, path)
    handler.mu.Lock()
    err, saw := handler.err, handler.sawChanged
    handler.mu.Unlock()
    if err != nil {
        t.Fatal(err)
    }
    if !saw {
        t.Fatal("the change during handling was not recorded before the handler returned")
    }
    expectCall(t, handler.calls, path)
    expectNoCall(t, handler.calls, 300*time.Millisecond)
}

// failingHandler fails every upload attempt.
type failingHandler struct {
    calls chan string
}

func (h *failingHandler) HandleFile(path string) error {
    h.calls <- path
    return fmt.Errorf("%w: connection reset", ErrUploadFailed)
}

func TestFileRemovedWhileWaitingForRetryIsDropped(t *testing.T) {
    handler := &failingHandler{calls: make(chan string, 10)}
    w, dir := startWatcher(t, handler)
    w.mu.Lock()
    w.uploadRetryDelay = 300 * time.Millisecond
    w.mu.Unlock()
    path := filepath.Join(dir, "clip.mp4")
    writeFile(t, path, "video data")

    expectCall(t, handler.calls, path)
    if err := os.Remove(path); err != nil {
        t.Fatal(err)
    }
    expectNoCall(t, handler.calls, 600*time.Millisecond)
    if n := pendingCount(w); n != 0 {
        t.Errorf("%d files still pending", n)
    }
}

// blockingHandler blocks on its first call until released.
type blockingHandler struct {
    started chan string
    release chan struct{}
    calls   chan string
    once    sync.Once
}

func (h *blockingHandler) HandleFile(path string) error {
    first := false
    h.once.Do(func() { first = true })
    if first {
        h.started <- path
        <-h.release
    }
    h.calls <- path
    return nil
}

func TestFileRemovedWhileQueuedIsDropped(t *testing.T) {
    handler := &blockingHandler{started: make(chan string, 1), release: make(chan struct{}), calls: make(chan string, 10)}
    w, dir := startWatcher(t, handler)
    first := filepath.Join(dir, "first.mp4")
    second := filepath.Join(dir, "second.mp4")

    writeFile(t, first, "video data")
    select {
    case <-handler.started:
    case <-time.After(testTimeout):
        t.Fatal("first file was not handled")
    }

    writeFile(t, second, "video data")
    waitFor(t, "second file queued", func() bool {
        w.mu.Lock()
        defer w.mu.Unlock()
        return len(w.queue) == 1
    })
    if err := os.Remove(second); err != nil {
        t.Fatal(err)
    }
    waitFor(t, "second file dropped", func() bool {
        w.mu.Lock()
        defer w.mu.Unlock()
        return len(w.queue) == 0
    })

    close(handler.release)
    expectCall(t, handler.calls, first)
    expectNoCall(t, handler.calls, 300*time.Millisecond)
}

func TestFileRenamedWhileQueuedIsDropped(t *testing.T) {
    handler := &blockingHandler{started: make(chan string, 1), release: make(chan struct{}), calls: make(chan string, 10)}
    w, dir := startWatcher(t, handler)
    first := filepath.Join(dir, "first.mp4")
    second := filepath.Join(dir, "second.mp4")
    renamed := filepath.Join(dir, "renamed.mp4")

    writeFile(t, first, "video data")
    select {
    case <-handler.started:
    case <-time.After(testTimeout):
        t.Fatal("first file was not handled")
    }

    writeFile(t, second, "video data")
    waitFor(t, "second file queued", func() bool { return w.statusOf(second) == statusQueued })
    if err := os.Rename(second, renamed); err != nil {
        t.Fatal(err)
    }
    waitFor(t, "old name dropped", func() bool { return w.statusOf(second) == -1 })

    // The new name is a new file to the watcher
    close(handler.release)
    expectCall(t, handler.calls, first)
    expectCall(t, handler.calls, renamed)
    expectNoCall(t, handler.calls, 300*time.Millisecond)
}

func TestStopDoesNotWaitForUploadInProgress(t *testing.T) {
    handler := &blockingHandler{started: make(chan string, 1), release: make(chan struct{}), calls: make(chan string, 10)}
    w, dir := startWatcher(t, handler)
    defer close(handler.release)
    writeFile(t, filepath.Join(dir, "uploading.mp4"), "video data")
    select {
    case <-handler.started:
    case <-time.After(testTimeout):
        t.Fatal("file was not handled")
    }

    // A file waiting to settle, so Stop has a timer to cancel
    writeFile(t, filepath.Join(dir, "settling.mp4"), "video data")
    waitFor(t, "second file pending", func() bool { return pendingCount(w) == 2 })

    stopped := make(chan struct{})
    go func() {
        w.Stop()
        w.Stop() // a second Stop is harmless
        close(stopped)
    }()
    select {
    case <-stopped:
    case <-time.After(testTimeout):
        t.Fatal("Stop blocked on the upload in progress")
    }
    if n := pendingCount(w); n != 0 {
        t.Errorf("%d files still pending after Stop", n)
    }
}

func waitFor(t *testing.T, what string, cond func() bool) {
    t.Helper()
    deadline := time.Now().Add(testTimeout)
    for !cond() {
        if time.Now().After(deadline) {
            t.Fatalf("timed out waiting for %s", what)
        }
        time.Sleep(10 * time.Millisecond)
    }
}

