package watcher

import (
    "fmt"
    "io"
    "log"
    "os"
    "path/filepath"
    "testing"
    "time"
)

// postponingHandler returns ErrRetryLater for the first `postpone` calls.
type postponingHandler struct {
    postpone int
    calls    chan string
}

func (h *postponingHandler) HandleFile(path string) error {
    h.calls <- path
    if h.postpone > 0 {
        h.postpone--
        return fmt.Errorf("%w: server unreachable", ErrRetryLater)
    }
    return nil
}

func TestProcessFileOffersPostponedFileAgain(t *testing.T) {
    path := filepath.Join(t.TempDir(), "clip.mp4")
    if err := os.WriteFile(path, []byte("video data"), 0644); err != nil {
        t.Fatal(err)
    }
    info, err := os.Stat(path)
    if err != nil {
        t.Fatal(err)
    }

    handler := &postponingHandler{postpone: 2, calls: make(chan string, 10)}
    w := &Watcher{
        settleTime:   10 * time.Millisecond,
        retryDelay:   10 * time.Millisecond,
        handler:      handler,
        pendingFiles: map[string]*fileState{path: {path: path, lastModified: info.ModTime(), size: info.Size()}},
        logger:       log.New(io.Discard, "", 0),
    }

    w.processFile(path)

    for i := 1; i <= 3; i++ {
        select {
        case got := <-handler.calls:
            if got != path {
                t.Fatalf("call %d: handled %s, want %s", i, got, path)
            }
        case <-time.After(5 * time.Second):
            t.Fatalf("file was offered to the handler %d times, want 3", i-1)
        }
    }

    select {
    case <-handler.calls:
        t.Error("file was offered again after it was handled")
    case <-time.After(100 * time.Millisecond):
    }
}

// insertingHandler simulates an fsnotify event during HandleFile: on its first
// call it schedules the file itself, then postpones it.
type insertingHandler struct {
    w        *Watcher
    inserted *fileState
    calls    chan string
}

func (h *insertingHandler) HandleFile(path string) error {
    h.calls <- path
    if h.inserted != nil {
        return nil
    }
    info, err := os.Stat(path)
    if err != nil {
        return err
    }
    h.inserted = &fileState{path: path, lastModified: info.ModTime(), size: info.Size()}
    h.inserted.timer = time.AfterFunc(time.Hour, func() {})
    h.w.pendingFiles[path] = h.inserted
    return fmt.Errorf("%w: server unreachable", ErrRetryLater)
}

func TestProcessFileDoesNotRescheduleAlreadyPendingFile(t *testing.T) {
    path := filepath.Join(t.TempDir(), "clip.mp4")
    if err := os.WriteFile(path, []byte("video data"), 0644); err != nil {
        t.Fatal(err)
    }
    info, err := os.Stat(path)
    if err != nil {
        t.Fatal(err)
    }

    handler := &insertingHandler{calls: make(chan string, 10)}
    w := &Watcher{
        settleTime:   10 * time.Millisecond,
        retryDelay:   10 * time.Millisecond,
        handler:      handler,
        pendingFiles: map[string]*fileState{path: {path: path, lastModified: info.ModTime(), size: info.Size()}},
        logger:       log.New(io.Discard, "", 0),
    }
    handler.w = w

    w.processFile(path)
    <-handler.calls

    if got := w.pendingFiles[path]; got != handler.inserted {
        t.Fatalf("pending entry was replaced: got %p, want the one inserted during HandleFile %p", got, handler.inserted)
    }
    if !handler.inserted.timer.Stop() {
        t.Fatal("the inserted timer was stopped or fired")
    }

    // scheduleRetry would have offered the file again after retryDelay
    select {
    case <-handler.calls:
        t.Fatal("file was rescheduled although it was already pending")
    case <-time.After(100 * time.Millisecond):
    }

    // Fire the inserted entry's check by hand: exactly one more call
    w.processFile(path)
    <-handler.calls
    select {
    case <-handler.calls:
        t.Error("file was offered again after it was handled")
    case <-time.After(100 * time.Millisecond):
    }
}
