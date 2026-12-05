package watcher

import (
    "context"
    "errors"
    "fmt"
    "log"
    "os"
    "path/filepath"
    "strings"
    "sync"
    "time"

    "github.com/dsu-teknik/peertube-monitor/pkg/config"
    "github.com/dsu-teknik/peertube-monitor/pkg/peertube"
)

// ErrMetadataUnavailable wraps a failure to fetch the server's categories,
// licences and privacy levels (network or server error).
var ErrMetadataUnavailable = errors.New("video metadata unavailable")

// lazyMetadataTimeout bounds a metadata fetch before an upload, so a hanging
// server cannot hold metadataMu (and every waiting upload) for long.
const lazyMetadataTimeout = 60 * time.Second

type UploadHandler struct {
    client     *peertube.Client
    config     *config.Config
    logger     *log.Logger

    retryMu    sync.Mutex // guards retryCount
    retryCount map[string]int

    metadataTimeout time.Duration // limit for a metadata fetch before an upload

    // metadataMu guards metadataResolved and the resolved Category, Licence
    // and Privacy in config, and serialises metadata fetches.
    metadataMu       sync.Mutex
    metadataResolved bool
}

func NewUploadHandler(client *peertube.Client, cfg *config.Config, logger *log.Logger) *UploadHandler {
    return &UploadHandler{
        client:     client,
        config:     cfg,
        logger:     logger,
        retryCount: make(map[string]int),

        metadataTimeout: lazyMetadataTimeout,
    }
}

// ResolveMetadata fetches the server's categories, licences and privacy levels
// and resolves the configured video defaults against them. After the first
// success the result is kept and further calls return (nil, nil) without a fetch.
// A fetch failure, including ctx expiring, wraps ErrMetadataUnavailable; any
// other error means a configured value matches no option on the server.
func (h *UploadHandler) ResolveMetadata(ctx context.Context) (*peertube.Metadata, error) {
    h.metadataMu.Lock()
    defer h.metadataMu.Unlock()

    if h.metadataResolved {
        return nil, nil
    }

    metadata, err := h.client.WithContext(ctx).FetchMetadata()
    if err != nil {
        return nil, fmt.Errorf("%w: %w", ErrMetadataUnavailable, err)
    }

    if err := h.config.ResolveMetadata(metadata.Categories, metadata.Licences, metadata.Privacies); err != nil {
        return metadata, fmt.Errorf("invalid video defaults in config: %w", err)
    }

    defaults := h.config.PeerTube.Defaults
    h.logger.Printf("Video defaults: category=%s, licence=%s, privacy=%s",
        describeOption(metadata.Categories, defaults.Category),
        describeOption(metadata.Licences, defaults.Licence),
        describeOption(metadata.Privacies, defaults.Privacy))

    h.metadataResolved = true
    return metadata, nil
}

func describeOption(options map[string]string, id int) string {
    if id == 0 {
        return "(not set)"
    }
    return fmt.Sprintf("%q", options[fmt.Sprintf("%d", id)])
}

// resolvedDefaults returns the resolved category, licence and privacy,
// resolving them first if that has not succeeded yet.
func (h *UploadHandler) resolvedDefaults() (category, licence, privacy int, err error) {
    ctx, cancel := context.WithTimeout(context.Background(), h.metadataTimeout)
    defer cancel()
    if _, err := h.ResolveMetadata(ctx); err != nil {
        return 0, 0, 0, err
    }

    h.metadataMu.Lock()
    defer h.metadataMu.Unlock()
    defaults := h.config.PeerTube.Defaults
    return defaults.Category, defaults.Licence, defaults.Privacy, nil
}

func (h *UploadHandler) HandleFile(path string) error {
    // Never upload with unresolved metadata. The file stays where it is and
    // does not use up its upload retries; the watcher offers it again later.
    category, licence, privacy, err := h.resolvedDefaults()
    if err != nil {
        if !errors.Is(err, ErrMetadataUnavailable) {
            h.logger.Printf("ERROR: %v", err)
            h.logger.Printf("No files will be uploaded until this is fixed; restart the service after editing the config")
        }
        return fmt.Errorf("%w: %w", ErrRetryLater, err)
    }

    h.logger.Printf("Starting upload: %s", path)

    // Extract video name from filename (without extension)
    filename := filepath.Base(path)
    videoName := strings.TrimSuffix(filename, filepath.Ext(filename))

    // Get channel ID from config or fetch from API
    channelID := h.config.PeerTube.Defaults.ChannelID
    if channelID == 0 {
        var err error
        channelID, err = h.client.GetUserChannel()
        if err != nil {
            // Like unresolved metadata: the file stays and keeps its upload retries
            if errors.Is(err, peertube.ErrNoVideoChannel) {
                h.logger.Printf("ERROR: no channelId in config and the PeerTube user has no video channel")
                h.logger.Printf("No files will be uploaded until this is fixed")
            } else if errors.Is(err, peertube.ErrAuthRejected) {
                h.logger.Printf("ERROR: PeerTube rejected the credentials; no files will be uploaded until they are fixed")
            }
            return fmt.Errorf("%w: getting user channel: %w", ErrRetryLater, err)
        }
        h.logger.Printf("Using default channel ID: %d", channelID)
    }

    // Build video attributes from config defaults
    attrs := peertube.VideoAttributes{
        ChannelID:       channelID,
        Name:            videoName,
        Category:        category,
        Licence:         licence,
        Language:        h.config.PeerTube.Defaults.Language,
        Privacy:         privacy,
        Description:     h.config.PeerTube.Defaults.Description,
        Tags:            h.config.PeerTube.Defaults.Tags,
        DownloadEnabled: h.config.PeerTube.Defaults.DownloadEnabled,
        CommentsEnabled: h.config.PeerTube.Defaults.CommentsEnabled,
        WaitTranscoding: h.config.PeerTube.Defaults.WaitTranscoding,
        NSFW:            h.config.PeerTube.Defaults.NSFW,
    }

    // Attempt upload
    result, err := h.client.Upload(path, attrs)
    if err != nil {
        return h.handleFailure(path, err)
    }

    h.logger.Printf("Upload successful: %s (UUID: %s)", result.Video.Name, result.Video.UUID)

    // Move to done folder or delete
    return h.handleSuccess(path)
}

func (h *UploadHandler) handleSuccess(path string) error {
    if h.config.Watcher.DonePath != "" {
        // Move to done folder
        destPath := filepath.Join(h.config.Watcher.DonePath, filepath.Base(path))

        // Handle filename collision
        destPath = h.ensureUniqueFilename(destPath)

        if err := os.Rename(path, destPath); err != nil {
            h.logger.Printf("Error moving file to done folder: %v", err)
            // Try copying instead
            if err := h.copyFile(path, destPath); err != nil {
                return fmt.Errorf("copying to done folder: %w", err)
            }
            if err := os.Remove(path); err != nil {
                h.logger.Printf("Warning: could not remove original file: %v", err)
            }
        }
        h.logger.Printf("Moved to done: %s", destPath)
    } else {
        // Delete file
        if err := os.Remove(path); err != nil {
            return fmt.Errorf("deleting file: %w", err)
        }
        h.logger.Printf("Deleted: %s", path)
    }

    h.clearRetryCount(path)
    return nil
}

// Forget clears the upload attempts counted for path. The watcher calls it
// when it stops tracking the file, so a new file with the same name starts afresh.
func (h *UploadHandler) Forget(path string) {
    h.clearRetryCount(path)
}

func (h *UploadHandler) clearRetryCount(path string) {
    h.retryMu.Lock()
    defer h.retryMu.Unlock()
    delete(h.retryCount, path)
}

func (h *UploadHandler) handleFailure(path string, uploadErr error) error {
    h.logger.Printf("Upload failed: %v", uploadErr)

    // Increment retry count
    h.retryMu.Lock()
    h.retryCount[path]++
    retries := h.retryCount[path]
    h.retryMu.Unlock()

    if retries < h.config.Watcher.MaxRetries {
        h.logger.Printf("Will retry (%d/%d)", retries, h.config.Watcher.MaxRetries)
        return fmt.Errorf("%w: %w", ErrUploadFailed, uploadErr)
    }

    // Max retries reached, move to failed folder
    h.logger.Printf("Max retries reached, moving to failed folder")

    if h.config.Watcher.FailedPath != "" {
        destPath := filepath.Join(h.config.Watcher.FailedPath, filepath.Base(path))
        destPath = h.ensureUniqueFilename(destPath)

        if err := os.Rename(path, destPath); err != nil {
            h.logger.Printf("Error moving file to failed folder: %v", err)
            // Try copying instead
            if err := h.copyFile(path, destPath); err != nil {
                return fmt.Errorf("copying to failed folder: %w", err)
            }
            if err := os.Remove(path); err != nil {
                h.logger.Printf("Warning: could not remove original file: %v", err)
            }
        }
        h.logger.Printf("Moved to failed: %s", destPath)
    } else {
        // Rename with .failed extension
        failedPath := path + ".failed"
        if err := os.Rename(path, failedPath); err != nil {
            return fmt.Errorf("renaming to .failed: %w", err)
        }
        h.logger.Printf("Renamed to: %s", failedPath)
    }

    h.clearRetryCount(path)
    return nil
}

func (h *UploadHandler) ensureUniqueFilename(path string) string {
    if _, err := os.Stat(path); os.IsNotExist(err) {
        return path
    }

    // File exists, add counter
    ext := filepath.Ext(path)
    nameWithoutExt := strings.TrimSuffix(path, ext)

    for i := 1; ; i++ {
        newPath := fmt.Sprintf("%s_%d%s", nameWithoutExt, i, ext)
        if _, err := os.Stat(newPath); os.IsNotExist(err) {
            return newPath
        }
    }
}

func (h *UploadHandler) copyFile(src, dst string) error {
    sourceFile, err := os.Open(src)
    if err != nil {
        return err
    }
    defer sourceFile.Close()

    destFile, err := os.Create(dst)
    if err != nil {
        return err
    }
    defer destFile.Close()

    if _, err := destFile.ReadFrom(sourceFile); err != nil {
        return err
    }

    return destFile.Sync()
}
