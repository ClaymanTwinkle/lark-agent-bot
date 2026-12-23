package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ClaymanTwinkle/lark-agent-bot/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkdrive "github.com/larksuite/oapi-sdk-go/v3/service/drive/v1"
)

// maxDriveRetentionDays bounds drive_file_retention_days, so a typo cannot
// push the cutoff outside the range of dates.
const maxDriveRetentionDays = 3650

// driveSweepInterval is how often expired cloud-space files are looked for.
// A sweep that finds none makes no requests.
const driveSweepInterval = 6 * time.Hour

// driveDeleteInterval spaces the deletes of one sweep: Feishu allows five a
// second and none in parallel. Tests shorten it.
var driveDeleteInterval = 300 * time.Millisecond

// Feishu codes for cloud-space calls.
const (
	driveCodeNotFound       = 1061003
	driveCodeDeleted        = 1061007
	driveCodeSourceNotFound = 1065200
	driveCodeNoScope        = 1061073
	driveCodeFolderFull     = 1062507
)

// driveAPIError is a non-success response from the cloud-space API.
type driveAPIError struct {
	code int
	msg  string
}

func (e *driveAPIError) Error() string {
	return fmt.Sprintf("code=%d msg=%s", e.code, e.msg)
}

func driveErrorCode(err error) int {
	var apiErr *driveAPIError
	if errors.As(err, &apiErr) {
		return apiErr.code
	}
	return 0
}

// isDriveFileGone reports whether err says the file no longer exists, so
// there is nothing left to delete.
func isDriveFileGone(err error) bool {
	switch driveErrorCode(err) {
	case driveCodeNotFound, driveCodeDeleted, driveCodeSourceNotFound:
		return true
	}
	return false
}

// isDriveScopeMissing reports whether err says the app may not call the
// delete API at all, so trying other files is pointless.
func isDriveScopeMissing(err error) bool {
	switch driveErrorCode(err) {
	case feishuCodeAppScopeMissing, driveCodeNoScope:
		return true
	}
	return false
}

// driveFile is a file this bot uploaded to the cloud space.
type driveFile struct {
	FileToken  string    `json:"file_token"`
	FileName   string    `json:"file_name"`
	Size       int64     `json:"size"`
	UploadedAt time.Time `json:"uploaded_at"`
}

// driveFileLedger lists the files this bot uploaded to the cloud space and
// has not deleted. Cleanup deletes only files listed here, never by looking
// through a folder, so it cannot touch anything else the app keeps there.
//
// The file on disk is the only copy: every call reads it, so entries added
// to it by hand are honoured, and one that cannot be read is reported and
// left alone instead of being overwritten.
type driveFileLedger struct {
	mu   sync.Mutex
	path string
}

func driveFileLedgerPath(dataDir, platformName, project, appID string) string {
	return platformStatePath(dataDir, platformName, "drive_files", project, appID)
}

// openDriveFileLedger returns the ledger kept at path, or nil when path is
// empty, which disables it; every method accepts a nil ledger.
func openDriveFileLedger(path string) *driveFileLedger {
	if path == "" {
		return nil
	}
	return &driveFileLedger{path: path}
}

func (l *driveFileLedger) add(f driveFile) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	files, err := l.loadLocked()
	if err != nil {
		return err
	}
	return l.saveLocked(append(files, f))
}

func (l *driveFileLedger) remove(fileToken string) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	files, err := l.loadLocked()
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(files, func(f driveFile) bool { return f.FileToken == fileToken })
	if len(kept) == len(files) {
		return nil
	}
	return l.saveLocked(kept)
}

// uploadedBefore returns the files uploaded before cutoff. Entries without a
// token or an upload time are skipped: their age is unknown.
func (l *driveFileLedger) uploadedBefore(cutoff time.Time) ([]driveFile, error) {
	if l == nil {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	files, err := l.loadLocked()
	if err != nil {
		return nil, err
	}
	var old []driveFile
	for _, f := range files {
		if f.FileToken != "" && !f.UploadedAt.IsZero() && f.UploadedAt.Before(cutoff) {
			old = append(old, f)
		}
	}
	return old, nil
}

func (l *driveFileLedger) loadLocked() ([]driveFile, error) {
	data, err := os.ReadFile(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read cloud-space file list: %w", err)
	}
	var files []driveFile
	if err := json.Unmarshal(data, &files); err != nil {
		return nil, fmt.Errorf("parse cloud-space file list %s: %w", l.path, err)
	}
	return files, nil
}

func (l *driveFileLedger) saveLocked(files []driveFile) error {
	if files == nil {
		files = []driveFile{}
	}
	data, err := json.MarshalIndent(files, "", "  ")
	if err != nil {
		return fmt.Errorf("encode cloud-space file list: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil {
		return fmt.Errorf("create cloud-space file list dir: %w", err)
	}
	if err := core.AtomicWriteFile(l.path, data, 0o600); err != nil {
		return fmt.Errorf("write cloud-space file list: %w", err)
	}
	return nil
}

// parseDriveRetentionDays reads drive_file_retention_days: whole days, 0 or
// unset to keep files forever.
func parseDriveRetentionDays(name string, opts map[string]any) (int, error) {
	raw, ok := opts["drive_file_retention_days"]
	if !ok {
		return 0, nil
	}
	invalid := fmt.Errorf("%s: invalid drive_file_retention_days %v: want a whole number from 0 to %d", name, raw, maxDriveRetentionDays)
	if f, isFloat := raw.(float64); isFloat && f != math.Trunc(f) {
		return 0, invalid
	}
	days, err := coerceMilliseconds(raw)
	if err != nil || days < 0 || days > maxDriveRetentionDays {
		return 0, invalid
	}
	return int(days), nil
}

// removeDriveFile deletes a file from the cloud space and drops it from the
// ledger. A file that is already gone counts as deleted.
func (p *Platform) removeDriveFile(ctx context.Context, fileToken string) error {
	const op = "delete cloud-space file"
	err := p.withTransientRetry(ctx, op, func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, op, func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			req := larkdrive.NewDeleteFileReqBuilder().FileToken(fileToken).Type(driveDocTypeFile).Build()
			resp, err := client.Drive.File.Delete(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: %s: %w", p.tag(), op, err)
			}
			if !resp.Success() {
				return fmt.Errorf("%s: %s: %w", p.tag(), op, &driveAPIError{code: resp.Code, msg: resp.Msg})
			}
			return nil
		})
	})
	if err != nil && !isDriveFileGone(err) {
		return err
	}
	if err := p.driveFiles.remove(fileToken); err != nil {
		// The file is gone; the next sweep finds that out and tries again.
		slog.Warn(p.tag()+": deleted cloud-space file still listed", "file_token", fileToken, "error", err)
	}
	return nil
}

// startDriveSweep deletes expired cloud-space files now and then every
// driveSweepInterval, until stopDriveSweep. It does nothing unless
// drive_file_retention_days is set.
func (p *Platform) startDriveSweep() {
	if p.driveRetentionDays <= 0 || p.driveFiles == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	previous := p.driveSweepCancel
	p.driveSweepCancel = cancel
	p.mu.Unlock()
	if previous != nil {
		previous()
	}
	go func() {
		ticker := time.NewTicker(driveSweepInterval)
		defer ticker.Stop()
		for {
			p.sweepDriveFiles(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (p *Platform) stopDriveSweep() {
	p.mu.Lock()
	cancel := p.driveSweepCancel
	p.driveSweepCancel = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// sweepDriveFiles deletes the files uploaded more than driveRetentionDays
// ago. Files it cannot delete stay listed for the next sweep.
func (p *Platform) sweepDriveFiles(ctx context.Context) {
	files, err := p.driveFiles.uploadedBefore(time.Now().AddDate(0, 0, -p.driveRetentionDays))
	if err != nil {
		slog.Warn(p.tag()+": expired cloud-space files not deleted", "error", err)
		return
	}
	if len(files) == 0 {
		return
	}
	var (
		deleted  int
		freed    int64
		firstErr error
	)
	for i, f := range files {
		if i > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(driveDeleteInterval):
			}
		}
		if ctx.Err() != nil {
			return
		}
		err := p.removeDriveFile(ctx, f.FileToken)
		if err == nil {
			deleted++
			freed += f.Size
			continue
		}
		if isDriveScopeMissing(err) {
			slog.Warn(p.tag()+": expired cloud-space files not deleted: the app needs the space:document:delete (or drive:drive) permission; add it in the developer console and publish a new version",
				"expired", len(files)-deleted, "error", err)
			return
		}
		slog.Debug(p.tag()+": expired cloud-space file not deleted", "file_name", f.FileName, "file_token", f.FileToken, "error", err)
		if firstErr == nil {
			firstErr = err
		}
	}
	if deleted > 0 {
		slog.Info(p.tag()+": deleted expired cloud-space files",
			"deleted", deleted, "size", formatFileSize(freed), "retention_days", p.driveRetentionDays)
	}
	if firstErr != nil {
		slog.Warn(p.tag()+": some expired cloud-space files not deleted, will retry",
			"failed", len(files)-deleted, "error", firstErr)
	}
}
