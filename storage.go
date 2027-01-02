// File: storage.go
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/storage"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

// Global reusable GCS client to avoid per-command initialization overhead
var (
	globalStorageClient     *storage.Client
	globalStorageClientLock sync.Mutex
	globalStorageConfig     *Config // Config for WIF authentication
)

// SetStorageConfig sets the config for WIF authentication (call during startup)
func SetStorageConfig(cfg *Config) {
	globalStorageClientLock.Lock()
	defer globalStorageClientLock.Unlock()
	globalStorageConfig = cfg
}

// GetStorageClient returns a reusable GCS client (creates one if needed). It signs
// in as this computer's registration or not at all: left to itself the library
// takes the Google login of whoever uses this computer.
func GetStorageClient(ctx context.Context) (*storage.Client, error) {
	globalStorageClientLock.Lock()
	defer globalStorageClientLock.Unlock()

	if globalStorageClient != nil {
		return globalStorageClient, nil
	}

	if globalStorageConfig == nil || !IsWIFConfigured(globalStorageConfig) {
		return nil, errors.New("this computer's registration has no cloud sign-in")
	}
	fmt.Println("[storage] using Workload Identity Federation for authentication")
	fmt.Printf("[storage]   Token endpoint:  %s\n", globalStorageConfig.TokenEndpoint)
	fmt.Printf("[storage]   WIF audience:    %s\n", globalStorageConfig.WIFAudience)
	fmt.Printf("[storage]   Service account: %s\n", globalStorageConfig.WIFServiceAccount)
	fmt.Printf("[storage]   Bucket:          %s\n", globalStorageConfig.StorageBucket)

	// Wrap with ReuseTokenSource to cache and auto-refresh tokens
	client, err := storage.NewClient(ctx, option.WithTokenSource(
		oauth2.ReuseTokenSource(nil, NewWIFTokenSource(globalStorageConfig)),
	))
	if err != nil {
		return nil, fmt.Errorf("failed to create GCS client: %w", err)
	}

	// Validate auth by checking bucket exists (catches WIF token exchange errors early)
	if globalStorageConfig.StorageBucket != "" {
		_, err = client.Bucket(globalStorageConfig.StorageBucket).Attrs(ctx)
		if err != nil {
			client.Close()
			return nil, fmt.Errorf("GCS auth validation failed (bucket: %s): %w", globalStorageConfig.StorageBucket, err)
		}
		fmt.Printf("[storage] Auth validated - bucket %s accessible\n", globalStorageConfig.StorageBucket)
	}

	globalStorageClient = client
	fmt.Println("[storage] GCS client initialized and cached")
	return client, nil
}

// CloseStorageClient closes the global storage client (call on app exit)
func CloseStorageClient() {
	globalStorageClientLock.Lock()
	defer globalStorageClientLock.Unlock()

	if globalStorageClient != nil {
		globalStorageClient.Close()
		globalStorageClient = nil
		fmt.Println("[storage] GCS client closed")
	}
}

// FileInfo represents uploaded file metadata
type FileInfo struct {
	Path string `json:"path"` // GCS path (gs://bucket/path)
	Name string `json:"name"` // Original filename
	Size int64  `json:"size"` // File size in bytes
	Type string `json:"type"` // MIME type
}

// UploadResult contains upload operation results
type UploadResult struct {
	Successful []FileInfo    `json:"successful"`
	Failed     []UploadError `json:"failed"`
}

// UploadError represents a failed file upload
type UploadError struct {
	File  string `json:"file"`
	Error string `json:"error"`
	// refused: what was in the file's place is never uploaded (artifact_upload.go).
	// Reported like a failure, so the agent can write a real file instead, but it
	// says nothing about the command that ran.
	refused bool
}

// uploadArtifact uploads the file found at localPath to GCS with workspace isolation
func uploadArtifact(
	ctx context.Context,
	client *storage.Client,
	bucketName string,
	found *foundArtifacts,
	localPath string,
	workspaceID string,
	executionID string,
	log *slog.Logger,
) (FileInfo, error) {
	// Count this upload as in-flight work so a pending automatic update drains
	// until the artifact has been uploaded (or failed durably) rather than
	// restarting mid-upload (drain.go).
	trackUploadStart()
	defer trackUploadEnd()

	file, stat, err := found.open(localPath)
	if err != nil {
		return FileInfo{}, fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	if stat.Size() > maxUploadFileSize {
		return FileInfo{}, uploadTooLarge(stat.Size())
	}

	// Build GCS path with workspace isolation
	filename := filepath.Base(localPath)
	gcsPath := fmt.Sprintf(
		"private/workspace/%s/terminal-uploads/%s/%s",
		workspaceID,
		executionID,
		filename,
	)

	log.Info("Uploading file to GCS",
		"file", filename,
		"size", stat.Size(),
		"gcsPath", gcsPath)

	contentType := detectContentType(filename)
	size, err := storeObject(ctx, client.Bucket(bucketName).Object(gcsPath), contentType, map[string]string{
		"uploaded-by":   "aiexpedite-local-terminal",
		"workspace-id":  workspaceID,
		"execution-id":  executionID,
		"original-name": filename,
	}, file)
	if err != nil {
		return FileInfo{}, err
	}

	log.Info("File uploaded successfully", "file", filename, "gcsPath", gcsPath)

	return FileInfo{
		Path: fmt.Sprintf("gs://%s/%s", bucketName, gcsPath),
		Name: filename,
		Size: size,
		Type: contentType,
	}, nil
}

// storeObject stores all that file holds as obj, or nothing. The file can still be
// growing, so the limit on an upload is held while it is read.
func storeObject(ctx context.Context, obj *storage.ObjectHandle, contentType string, metadata map[string]string, file io.Reader) (int64, error) {
	// Closing a writer stores what it was given so far. Cancelling its context is
	// what abandons it.
	ctx, abandon := context.WithCancel(ctx)
	defer abandon()
	writer := obj.NewWriter(ctx)

	// Set metadata. Custom-Time marks the object as TRANSIENT: the bucket's
	// lifecycle rule sweeps media by `daysSinceCustomTime`, which GCS never
	// satisfies for an object without it, so permanent workspace media under
	// the same `private/workspace/` root (scene clips, uploads, renders) is
	// left alone and only these session uploads age out.
	writer.ContentType = contentType
	writer.CustomTime = time.Now().UTC()
	writer.Metadata = metadata

	size, err := io.Copy(writer, io.LimitReader(file, maxUploadFileSize+1))
	if err == nil && size > maxUploadFileSize {
		err = uploadTooLarge(size)
	}
	if err != nil {
		// Close the writer to release the GCS connection; ignore the close error
		// here since the copy error is the root cause we want to surface.
		abandon()
		_ = writer.Close()
		return 0, fmt.Errorf("failed to upload: %w", err)
	}
	if err := writer.Close(); err != nil {
		return 0, fmt.Errorf("failed to finalize upload: %w", err)
	}
	return size, nil
}

// uploadArtifacts uploads what a scan found, several files at once. A non-nil
// onResult is told each result as soon as its worker completes, which lets a
// bounded caller retain metadata for successful objects even when another worker
// does not unwind promptly after cancellation.
func uploadArtifacts(
	ctx context.Context,
	client *storage.Client,
	bucketName string,
	found *foundArtifacts,
	workspaceID string,
	executionID string,
	log *slog.Logger,
	onResult func(FileInfo, *UploadError),
) UploadResult {
	result := UploadResult{
		Successful: make([]FileInfo, 0),
		Failed:     make([]UploadError, 0),
	}

	if len(found.paths) == 0 {
		return result
	}

	log.Info("Starting batch file upload",
		"fileCount", len(found.paths),
		"workspaceID", workspaceID,
		"executionID", executionID)

	// Upload files concurrently (max 10 at a time)
	semaphore := make(chan struct{}, 10)
	resultChan := make(chan interface{}, len(found.paths))
	var wg sync.WaitGroup

	for _, localPath := range found.paths {
		wg.Add(1)
		go func(path string) {
			defer wg.Done()

			semaphore <- struct{}{}        // Acquire
			defer func() { <-semaphore }() // Release

			fileInfo, err := uploadArtifact(ctx, client, bucketName, found, path, workspaceID, executionID, log)
			if err != nil {
				uploadErr := UploadError{File: path, Error: err.Error(), refused: isRefusedArtifact(err)}
				if uploadErr.refused {
					LogSecurityEvent(SecEvtPathTraversal, "blocked what was in a found file's place from upload",
						"path", path, "error", err.Error(), "site", "uploadArtifacts")
				} else {
					log.Error("Upload failed", "file", path, "error", err.Error())
				}
				if onResult != nil {
					onResult(FileInfo{}, &uploadErr)
				}
				resultChan <- uploadErr
			} else {
				if onResult != nil {
					onResult(fileInfo, nil)
				}
				resultChan <- fileInfo
			}
		}(localPath)
	}

	// Wait for all uploads to complete
	go func() {
		wg.Wait()
		close(resultChan)
	}()

	// Collect results
	for res := range resultChan {
		switch v := res.(type) {
		case FileInfo:
			result.Successful = append(result.Successful, v)
		case UploadError:
			result.Failed = append(result.Failed, v)
		}
	}

	log.Info("Batch file upload complete",
		"successful", len(result.Successful),
		"failed", len(result.Failed))

	return result
}

// detectContentType returns MIME type based on file extension
func detectContentType(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	case ".webm":
		return "video/webm"
	case ".mp4":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".json":
		return "application/json"
	case ".html", ".htm":
		return "text/html"
	case ".txt":
		return "text/plain"
	case ".pdf":
		return "application/pdf"
	case ".zip":
		return "application/zip"
	case ".tar":
		return "application/x-tar"
	case ".gz":
		return "application/gzip"
	default:
		return "application/octet-stream"
	}
}
