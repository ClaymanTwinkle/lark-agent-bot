package feishu

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClaymanTwinkle/lark-agent-bot/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
)

// driveDeleteServer is a fake Feishu server for deleting cloud-space files.
// It answers each file token with the code in codes, 0 by default.
type driveDeleteServer struct {
	mu       sync.Mutex
	codes    map[string]int
	requests []string
}

func (s *driveDeleteServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// newDriveSweepPlatform returns a platform that keeps files for 15 days and
// lists them in a temporary data dir.
func newDriveSweepPlatform(t *testing.T, s *driveDeleteServer) *Platform {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "expire": 7200, "tenant_access_token": "valid-token"})
			return
		}
		token, ok := strings.CutPrefix(r.URL.Path, "/open-apis/drive/v1/files/")
		if !ok || r.Method != http.MethodDelete || r.URL.Query().Get("type") != "file" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		s.mu.Lock()
		s.requests = append(s.requests, token)
		code := s.codes[token]
		s.mu.Unlock()
		writeJSON(t, w, map[string]any{"code": code, "msg": "answer", "data": map[string]any{}})
	}))
	t.Cleanup(srv.Close)

	interval := driveDeleteInterval
	driveDeleteInterval = time.Millisecond
	t.Cleanup(func() { driveDeleteInterval = interval })

	const appID, appSecret = "cli_drive_sweep", "secret"
	return &Platform{
		platformName:       "feishu",
		domain:             srv.URL,
		appID:              appID,
		appSecret:          appSecret,
		client:             lark.NewClient(appID, appSecret, lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client())),
		driveFiles:         openDriveFileLedger(driveFileLedgerPath(t.TempDir(), "feishu", "proj", appID)),
		driveRetentionDays: 15,
	}
}

func listDriveFiles(t *testing.T, p *Platform, files ...driveFile) {
	t.Helper()
	for _, f := range files {
		if err := p.driveFiles.add(f); err != nil {
			t.Fatalf("add(%s) error = %v", f.FileToken, err)
		}
	}
}

func listedDriveFiles(t *testing.T, p *Platform) []string {
	t.Helper()
	p.driveFiles.mu.Lock()
	defer p.driveFiles.mu.Unlock()
	files, err := p.driveFiles.loadLocked()
	if err != nil {
		t.Fatalf("load ledger: %v", err)
	}
	tokens := []string{}
	for _, f := range files {
		tokens = append(tokens, f.FileToken)
	}
	return tokens
}

func daysAgo(n int) time.Time { return time.Now().AddDate(0, 0, -n) }

// Only files past the retention period are deleted. Files already gone are
// dropped from the list, and files Feishu refuses to delete stay on it.
func TestSweepDriveFiles_DeletesOnlyExpired(t *testing.T) {
	s := &driveDeleteServer{codes: map[string]int{"refused": 1061004, "gone": driveCodeDeleted, "unknown": driveCodeNotFound}}
	p := newDriveSweepPlatform(t, s)
	listDriveFiles(t, p,
		driveFile{FileToken: "old", UploadedAt: daysAgo(16)},
		driveFile{FileToken: "fresh", UploadedAt: daysAgo(14)},
		driveFile{FileToken: "refused", UploadedAt: daysAgo(40)},
		driveFile{FileToken: "gone", UploadedAt: daysAgo(40)},
		driveFile{FileToken: "unknown", UploadedAt: daysAgo(40)},
		driveFile{FileToken: "undated"},
		driveFile{FileToken: "last", UploadedAt: daysAgo(20)},
	)

	p.sweepDriveFiles(context.Background())

	if got, want := s.seen(), []string{"old", "refused", "gone", "unknown", "last"}; !slices.Equal(got, want) {
		t.Fatalf("delete requests = %v, want %v", got, want)
	}
	if got, want := listedDriveFiles(t, p), []string{"fresh", "refused", "undated"}; !slices.Equal(got, want) {
		t.Fatalf("still listed = %v, want %v", got, want)
	}
}

// Without the delete permission every file would fail the same way, so the
// sweep stops at the first and keeps the list for when it is granted.
func TestSweepDriveFiles_StopsWithoutPermission(t *testing.T) {
	for _, code := range []int{feishuCodeAppScopeMissing, driveCodeNoScope} {
		s := &driveDeleteServer{codes: map[string]int{"a": code, "b": code}}
		p := newDriveSweepPlatform(t, s)
		listDriveFiles(t, p,
			driveFile{FileToken: "a", UploadedAt: daysAgo(16)},
			driveFile{FileToken: "b", UploadedAt: daysAgo(16)},
		)

		p.sweepDriveFiles(context.Background())

		if got := s.seen(); !slices.Equal(got, []string{"a"}) {
			t.Fatalf("code %d: delete requests = %v, want only the first file", code, got)
		}
		if got := listedDriveFiles(t, p); !slices.Equal(got, []string{"a", "b"}) {
			t.Fatalf("code %d: still listed = %v, want both", code, got)
		}
	}
}

// A list that cannot be read is left as it is, not replaced by a shorter one.
func TestDriveFileLedger_KeepsUnreadableList(t *testing.T) {
	s := &driveDeleteServer{}
	p := newDriveSweepPlatform(t, s)
	const broken = `[{"file_token":"a"`
	if err := os.MkdirAll(filepath.Dir(p.driveFiles.path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.driveFiles.path, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := p.driveFiles.add(driveFile{FileToken: "b", UploadedAt: daysAgo(16)}); err == nil {
		t.Fatal("add() to an unreadable list succeeded, want an error")
	}
	p.sweepDriveFiles(context.Background())

	if got := s.seen(); len(got) != 0 {
		t.Fatalf("delete requests = %v, want none", got)
	}
	if data, err := os.ReadFile(p.driveFiles.path); err != nil || string(data) != broken {
		t.Fatalf("list = %q (error %v), want it unchanged", data, err)
	}
}

// The sweep runs when the platform starts, picks up entries written by a
// previous process, and is off without a retention period.
func TestStartDriveSweep(t *testing.T) {
	s := &driveDeleteServer{}
	p := newDriveSweepPlatform(t, s)
	listDriveFiles(t, p, driveFile{FileToken: "old", UploadedAt: daysAgo(16)})

	p.driveRetentionDays = 0
	p.startDriveSweep()
	if p.driveSweepCancel != nil {
		t.Fatal("sweep started without a retention period")
	}

	p.driveRetentionDays = 15
	p.startDriveSweep()
	deadline := time.Now().Add(5 * time.Second)
	for len(listedDriveFiles(t, p)) > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := listedDriveFiles(t, p); len(got) != 0 {
		t.Fatalf("still listed after start = %v, want none", got)
	}
	p.stopDriveSweep()
	if p.driveSweepCancel != nil {
		t.Fatal("sweep still running after stop")
	}
	p.stopDriveSweep() // stopping twice is fine
}

// Every uploaded file is listed, with or without a retention period, so
// turning cleanup on later covers files sent before.
func TestSendFile_ListsUploadedFile(t *testing.T) {
	rec := &driveRecorder{blockSize: 10}
	p := newDriveTestPlatform(t, rec)
	p.imFileMaxBytes = 5
	p.driveFiles = openDriveFileLedger(filepath.Join(t.TempDir(), "run", "files.json"))

	before := time.Now()
	if err := p.SendFile(context.Background(), replyContext{chatID: testDriveChat}, core.FileAttachment{
		FileName: "a.bin", Data: []byte("0123456789"),
	}); err != nil {
		t.Fatalf("SendFile() error = %v", err)
	}
	files, err := p.driveFiles.uploadedBefore(time.Now().Add(time.Minute))
	if err != nil || len(files) != 1 {
		t.Fatalf("listed = %+v (error %v), want one file", files, err)
	}
	f := files[0]
	if f.FileToken != testDriveFile || f.FileName != "a.bin" || f.Size != 10 || f.UploadedAt.Before(before.Truncate(0)) {
		t.Fatalf("listed = %+v", f)
	}
}

// A failed send deletes its upload. The file stays listed only when that
// delete fails too, so a later sweep removes it.
func TestSendFile_FailedSendListing(t *testing.T) {
	for _, c := range []struct {
		name       string
		deleteCode int
		want       []string
	}{
		{"deleted", 0, []string{}},
		{"delete refused", feishuCodeAppScopeMissing, []string{testDriveFile}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := &driveRecorder{blockSize: 10, rejectMembers: map[string]bool{"openchat": true}, deleteCode: c.deleteCode}
			p := newDriveTestPlatform(t, rec)
			p.imFileMaxBytes = 5
			p.driveFiles = openDriveFileLedger(filepath.Join(t.TempDir(), "files.json"))

			if err := p.SendFile(context.Background(), replyContext{chatID: testDriveChat}, core.FileAttachment{
				FileName: "a.bin", Data: []byte("0123456789"),
			}); err == nil {
				t.Fatal("SendFile() succeeded, want a share error")
			}
			if got := listedDriveFiles(t, p); !slices.Equal(got, c.want) {
				t.Fatalf("still listed = %v, want %v", got, c.want)
			}
		})
	}
}

// A full upload folder is reported with what to do about it.
func TestSendFile_FullFolderError(t *testing.T) {
	rec := &driveRecorder{blockSize: 10, prepareCode: driveCodeFolderFull}
	p := newDriveTestPlatform(t, rec)
	p.imFileMaxBytes = 5

	err := p.SendFile(context.Background(), replyContext{chatID: testDriveChat}, core.FileAttachment{
		FileName: "a.bin", Data: []byte("0123456789"),
	})
	if err == nil || !strings.Contains(err.Error(), "1062507") || !strings.Contains(err.Error(), "drive_file_retention_days") {
		t.Fatalf("SendFile() error = %v, want Feishu's code and the option to set", err)
	}
}

func TestNewPlatform_DriveRetentionDays(t *testing.T) {
	newWith := func(v any) (*Platform, error) {
		opts := map[string]any{"app_id": "cli_x", "app_secret": "s", "enable_feishu_card": false, "cc_data_dir": t.TempDir(), "cc_project": "proj"}
		if v != nil {
			opts["drive_file_retention_days"] = v
		}
		plat, err := New(opts)
		if err != nil {
			return nil, err
		}
		return plat.(*Platform), nil
	}
	for _, c := range []struct {
		value any
		want  int
	}{{nil, 0}, {int64(0), 0}, {int64(15), 15}, {float64(15), 15}} {
		p, err := newWith(c.value)
		if err != nil {
			t.Fatalf("New() with %v error = %v", c.value, err)
		}
		if p.driveRetentionDays != c.want || p.driveFiles == nil {
			t.Fatalf("with %v: retention = %d, ledger = %v; want %d and a ledger", c.value, p.driveRetentionDays, p.driveFiles, c.want)
		}
	}
	for _, v := range []any{int64(-1), 0.5, "15", true, int64(maxDriveRetentionDays + 1)} {
		if _, err := newWith(v); err == nil || !strings.Contains(err.Error(), "drive_file_retention_days") {
			t.Fatalf("New() with %v error = %v, want an invalid drive_file_retention_days error", v, err)
		}
	}
}
