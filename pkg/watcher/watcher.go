package watcher

import (
    "errors"
    "fmt"
    "log"
    "os"
    "path/filepath"
    "strings"
    "sync"
    "time"

    "github.com/fsnotify/fsnotify"
)

type FileHandler interface {
    HandleFile(path string) error
}

// Forgetter is optionally implemented by a FileHandler that keeps per-file
// state; the watcher calls Forget when it stops tracking a file.
type Forgetter interface {
    Forget(path string)
}

// ErrRetryLater is returned (wrapped) by a FileHandler that did not process a
// file for a temporary reason. The watcher offers the file again after
// retryLaterDelay; this does not count as a failed upload.
var ErrRetryLater = errors.New("upload postponed")

// ErrUploadFailed is returned (wrapped) by a FileHandler when an upload attempt
// failed and the file should be tried again. The watcher offers the file again
// after uploadRetryDelay; the handler counts the attempts and gives up itself.
var ErrUploadFailed = errors.New("upload failed")

const (
    retryLaterDelay  = 30 * time.Second
    uploadRetryDelay = 60 * time.Second
)

// Watcher hands settled video files to its handler one at a time.
//
// Each file goes through settling (waiting for settleTime without changes),
// queued, uploading and, after a postponed or failed attempt, waiting (for a
// retry delay) before it is queued again. A single worker goroutine takes files
// off the queue, so at most one file is handled at any time, and a path has at
// most one entry in pendingFiles, so it is never queued twice.
type Watcher struct {
    watchPath        string
    extensions       []string
    settleTime       time.Duration
    retryLaterDelay  time.Duration
    uploadRetryDelay time.Duration
    handler          FileHandler
    fsWatcher        *fsnotify.Watcher
    logger           *log.Logger

    mu           sync.Mutex // guards pendingFiles, queue, stopped
    pendingFiles map[string]*fileState
    queue        []*fileState // files ready for upload, oldest first
    stopped      bool

    wake     chan struct{} // signals the worker that the queue has grown
    done     chan struct{} // closed by Stop
    stopOnce sync.Once
}

type fileStatus int

const (
    statusSettling  fileStatus = iota // waiting for the file to stop changing
    statusQueued                      // ready, waiting for the worker
    statusUploading                   // being handled by the worker
    statusWaiting                     // waiting to be queued again after a retry delay
)

type fileState struct {
    path         string
    lastModified time.Time
    size         int64
    status       fileStatus
    timer        *time.Timer // settle or retry timer
    timerGen     int         // identifies the current timer; a stopped timer may still fire
    changed      bool        // modified while uploading
}

func New(watchPath string, extensions []string, settleTime int, handler FileHandler, logger *log.Logger) (*Watcher, error) {
    fsWatcher, err := fsnotify.NewWatcher()
    if err != nil {
        return nil, fmt.Errorf("creating fsnotify watcher: %w", err)
    }

    w := newWatcher(handler, logger)
    w.watchPath = watchPath
    w.extensions = extensions
    w.settleTime = time.Duration(settleTime) * time.Second
    w.fsWatcher = fsWatcher

    if err := fsWatcher.Add(watchPath); err != nil {
        return nil, fmt.Errorf("watching path %s: %w", watchPath, err)
    }

    w.logger.Printf("Watching: %s", watchPath)
    return w, nil
}

// newWatcher returns a watcher without a file system watch, for New and tests.
func newWatcher(handler FileHandler, logger *log.Logger) *Watcher {
    return &Watcher{
        retryLaterDelay:  retryLaterDelay,
        uploadRetryDelay: uploadRetryDelay,
        handler:          handler,
        logger:           logger,
        pendingFiles:     make(map[string]*fileState),
        wake:             make(chan struct{}, 1),
        done:             make(chan struct{}),
    }
}

func (w *Watcher) Start() error {
    go w.runWorker()

    // Scan for existing files on startup
    if err := w.scanExisting(); err != nil {
        return fmt.Errorf("scanning existing files: %w", err)
    }

    // Watch for new files
    for {
        select {
        case event, ok := <-w.fsWatcher.Events:
            if !ok {
                return nil
            }
            w.handleEvent(event)

        case err, ok := <-w.fsWatcher.Errors:
            if !ok {
                return nil
            }
            w.logger.Printf("Watcher error: %v", err)
        }
    }
}

// Stop ends watching, cancels all settle and retry timers and stops the worker.
// It does not wait for an upload in progress; that upload's outcome is discarded.
func (w *Watcher) Stop() {
    w.stopOnce.Do(func() {
        w.mu.Lock()
        w.stopped = true
        for _, state := range w.pendingFiles {
            if state.timer != nil {
                state.timer.Stop()
            }
        }
        w.pendingFiles = make(map[string]*fileState)
        w.queue = nil
        w.mu.Unlock()

        close(w.done)
        if w.fsWatcher != nil {
            w.fsWatcher.Close()
        }
    })
}

func (w *Watcher) handleEvent(event fsnotify.Event) {
    // Only process video files
    if !w.isVideoFile(event.Name) {
        return
    }

    switch {
    case event.Op&fsnotify.Create == fsnotify.Create:
        w.logger.Printf("New file detected: %s", event.Name)
        w.scheduleFileCheck(event.Name)

    case event.Op&fsnotify.Write == fsnotify.Write:
        // File is being written, reschedule check
        w.scheduleFileCheck(event.Name)

    case event.Op&(fsnotify.Remove|fsnotify.Rename) != 0:
        // File was removed or moved away, cancel processing
        w.forget(event.Name)
    }
}

// forget drops a file that has left the watch folder.
func (w *Watcher) forget(path string) {
    w.mu.Lock()
    defer w.mu.Unlock()

    state, exists := w.pendingFiles[path]
    if !exists {
        return
    }
    w.dropLocked(state)
    // During an upload this is usually the handler itself moving the file away
    if state.status != statusUploading {
        w.logger.Printf("File removed before processing: %s", path)
    }
}

// dropLocked removes state from all bookkeeping. The caller must hold mu.
func (w *Watcher) dropLocked(state *fileState) {
    if state.timer != nil {
        state.timer.Stop()
    }
    w.removeFromQueueLocked(state)
    if w.pendingFiles[state.path] == state {
        delete(w.pendingFiles, state.path)
    }
    w.forgetInHandler(state.path)
}

func (w *Watcher) forgetInHandler(path string) {
    if forgetter, ok := w.handler.(Forgetter); ok {
        forgetter.Forget(path)
    }
}

func (w *Watcher) removeFromQueueLocked(state *fileState) {
    for i, queued := range w.queue {
        if queued == state {
            w.queue = append(w.queue[:i], w.queue[i+1:]...)
            return
        }
    }
}

// scheduleFileCheck (re)starts the settle time of a file that appeared or
// changed. A file that is queued or waiting for a retry goes back to settling;
// a file being uploaded is marked changed and settles once the upload ends.
func (w *Watcher) scheduleFileCheck(path string) {
    w.mu.Lock()
    defer w.mu.Unlock()

    if w.stopped {
        return
    }

    state, exists := w.pendingFiles[path]
    if exists && state.status == statusUploading {
        state.changed = true
        return
    }

    if !exists {
        state = &fileState{path: path}
        w.pendingFiles[path] = state
    }
    w.settleLocked(state)
}

// settleLocked records the file's current size and modification time and
// starts its settle timer. The caller must hold mu.
func (w *Watcher) settleLocked(state *fileState) {
    if state.timer != nil {
        state.timer.Stop()
    }
    w.removeFromQueueLocked(state)

    info, err := os.Stat(state.path)
    if err != nil {
        w.logger.Printf("Error stating file %s: %v", state.path, err)
        w.dropLocked(state)
        return
    }

    state.status = statusSettling
    state.changed = false
    state.lastModified = info.ModTime()
    state.size = info.Size()
    state.timerGen++
    gen := state.timerGen
    state.timer = time.AfterFunc(w.settleTime, func() {
        w.settled(state, gen)
    })
}

// settled runs when a file's settle time is over and queues it unless it changed.
func (w *Watcher) settled(state *fileState, gen int) {
    w.mu.Lock()
    defer w.mu.Unlock()

    if !w.timerCurrentLocked(state, gen, statusSettling) {
        return
    }

    // Verify file hasn't changed
    info, err := os.Stat(state.path)
    if err != nil {
        w.logger.Printf("Error checking file %s: %v", state.path, err)
        w.dropLocked(state)
        return
    }

    if info.ModTime() != state.lastModified || info.Size() != state.size {
        // File is still being modified, reschedule
        w.logger.Printf("File still changing: %s", state.path)
        w.settleLocked(state)
        return
    }

    w.enqueueLocked(state)
}

// enqueueLocked puts the file at the end of the upload queue. The caller must hold mu.
func (w *Watcher) enqueueLocked(state *fileState) {
    state.status = statusQueued
    state.timer = nil
    w.queue = append(w.queue, state)
    w.logger.Printf("Queued for upload: %s (%d in queue)", state.path, len(w.queue))

    select {
    case w.wake <- struct{}{}:
    default:
    }
}

// runWorker handles queued files one at a time until Stop.
func (w *Watcher) runWorker() {
    for {
        state, ok := w.next()
        if !ok {
            return
        }

        w.logger.Printf("Processing file: %s", state.path)
        err := w.handler.HandleFile(state.path)
        w.finish(state, err)
    }
}

// next takes the oldest queued file and marks it uploading, waiting for one
// if the queue is empty. It returns false once the watcher is stopped.
func (w *Watcher) next() (*fileState, bool) {
    for {
        w.mu.Lock()
        if w.stopped {
            w.mu.Unlock()
            return nil, false
        }
        if len(w.queue) > 0 {
            state := w.queue[0]
            w.queue = w.queue[1:]
            if w.ready(state) {
                state.status = statusUploading
                w.mu.Unlock()
                return state, true
            }
            w.mu.Unlock()
            continue
        }
        w.mu.Unlock()

        select {
        case <-w.wake:
        case <-w.done:
            return nil, false
        }
    }
}

// ready checks, before an upload, that a queued file is still there and has
// not changed since it settled; one that changed goes back to settling. This
// covers changes that arrived without an event. The caller must hold mu.
func (w *Watcher) ready(state *fileState) bool {
    info, err := os.Stat(state.path)
    if err != nil {
        w.logger.Printf("Error checking file %s: %v", state.path, err)
        w.dropLocked(state)
        return false
    }
    if info.ModTime() != state.lastModified || info.Size() != state.size {
        w.logger.Printf("File changed while queued: %s", state.path)
        w.settleLocked(state)
        return false
    }
    return true
}

// finish decides what happens to a file after the handler returned err.
func (w *Watcher) finish(state *fileState, err error) {
    w.mu.Lock()
    defer w.mu.Unlock()

    if w.stopped || w.pendingFiles[state.path] != state {
        // Stopped, or the file left the watch folder during the upload
        if err != nil && !w.stopped {
            w.logger.Printf("Error handling file %s: %v", state.path, err)
            // The handler may have counted this attempt after the file was dropped
            w.forgetInHandler(state.path)
        }
        return
    }

    if state.changed {
        // Modified during the upload: whatever the outcome, start over once it settles
        if err != nil {
            w.logger.Printf("Error handling file %s: %v", state.path, err)
        }
        w.logger.Printf("File changed during processing: %s", state.path)
        w.settleLocked(state)
        return
    }

    switch {
    case err == nil:
        w.dropLocked(state)

    case errors.Is(err, ErrRetryLater):
        w.logger.Printf("Not processing %s yet: %v. Trying again in %s", state.path, err, w.retryLaterDelay)
        w.waitLocked(state, w.retryLaterDelay)

    case errors.Is(err, ErrUploadFailed):
        w.logger.Printf("Error handling file %s: %v. Trying again in %s", state.path, err, w.uploadRetryDelay)
        w.waitLocked(state, w.uploadRetryDelay)

    default:
        w.logger.Printf("Error handling file %s: %v", state.path, err)
        w.dropLocked(state)
    }
}

// waitLocked queues the file again after delay, unless it changes or is
// removed in the meantime. The caller must hold mu.
func (w *Watcher) waitLocked(state *fileState, delay time.Duration) {
    state.status = statusWaiting
    state.timerGen++
    gen := state.timerGen
    state.timer = time.AfterFunc(delay, func() {
        w.mu.Lock()
        defer w.mu.Unlock()
        if !w.timerCurrentLocked(state, gen, statusWaiting) {
            return
        }
        w.enqueueLocked(state)
    })
}

// timerCurrentLocked reports whether a timer callback for state is still
// wanted: not stopped, not dropped and not superseded by a newer timer.
// The caller must hold mu.
func (w *Watcher) timerCurrentLocked(state *fileState, gen int, status fileStatus) bool {
    return !w.stopped && w.pendingFiles[state.path] == state && state.timerGen == gen && state.status == status
}

func (w *Watcher) scanExisting() error {
    w.logger.Printf("Scanning for existing files in %s", w.watchPath)

    entries, err := os.ReadDir(w.watchPath)
    if err != nil {
        return fmt.Errorf("reading watch directory: %w", err)
    }

    for _, entry := range entries {
        if entry.IsDir() {
            continue
        }

        path := filepath.Join(w.watchPath, entry.Name())
        if w.isVideoFile(path) {
            w.logger.Printf("Found existing file: %s", path)
            w.scheduleFileCheck(path)
        }
    }

    return nil
}

func (w *Watcher) isVideoFile(path string) bool {
    ext := strings.ToLower(filepath.Ext(path))
    for _, validExt := range w.extensions {
        if ext == strings.ToLower(validExt) {
            return true
        }
    }
    return false
}
