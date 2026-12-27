package core

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestUploadRateLimiter_EnforcesLimitAndCancel(t *testing.T) {
	if NewUploadRateLimiter(0) != nil {
		t.Fatal("expected nil rate limiter for unlimited (0)")
	}

	// 0.25 MiB/s (~256 KiB/s) with 256 KiB initial burst.
	limiter := NewUploadRateLimiter(0.25)
	if limiter == nil {
		t.Fatal("expected non-nil rate limiter")
	}

	// Drain initial burst (256 KiB), then verify cancellation interrupts Wait.
	data := make([]byte, 300*1024)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	r := newRateLimitedReader(ctx, bytes.NewReader(data), limiter)
	buf := make([]byte, 64*1024)
	var total int
	var gotErr error
	for {
		n, err := r.Read(buf)
		total += n
		if err != nil {
			gotErr = err
			break
		}
	}
	if !errors.Is(gotErr, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded after burst drain, got %v (read %d bytes)", gotErr, total)
	}
}

func TestSQLiteResumableUploadStore_CountAndClearSafety(t *testing.T) {
	db, err := OpenDatabase(":memory:")
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Seed backup_history and upload_sessions to verify ClearAllResumableUploads
	// never touches completed upload history.
	history := NewAutoBackupHistoryWithDB(db)
	if err := history.MarkUploaded("done.jpg", 123, 456); err != nil {
		t.Fatalf("MarkUploaded: %v", err)
	}
	sessStore := &SessionHistoryStore{db: db}
	if err := sessStore.RecordSession(UploadSession{ID: "sess-1", TotalFiles: 1, SuccessCount: 1}, nil); err != nil {
		t.Fatalf("RecordSession: %v", err)
	}

	store := NewSQLiteResumableUploadStore(db)
	_ = store.SaveResumableUpload(ResumableUploadRecord{SHA1B64: "h1", FileSize: 100, Account: "a", UploadToken: "t1", BytesUploaded: 50})
	_ = store.SaveResumableUpload(ResumableUploadRecord{SHA1B64: "h2", FileSize: 200, Account: "a", UploadToken: "t2", BytesUploaded: 100})

	count, err := store.CountResumableUploads()
	if err != nil || count != 2 {
		t.Fatalf("CountResumableUploads = (%d, %v), want (2, nil)", count, err)
	}

	deleted, err := store.ClearAllResumableUploads()
	if err != nil || deleted != 2 {
		t.Fatalf("ClearAllResumableUploads = (%d, %v), want (2, nil)", deleted, err)
	}

	countAfter, _ := store.CountResumableUploads()
	if countAfter != 0 {
		t.Fatalf("expected 0 resumable uploads after clear, got %d", countAfter)
	}
	if history.Count() != 1 {
		t.Fatalf("expected backup_history untouched (1), got %d", history.Count())
	}
	sessions, err := sessStore.ListSessions(10)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("expected upload_sessions untouched (1), got (%d, %v)", len(sessions), err)
	}
}

func TestClearResumableUploads_BlockedWhileUploading(t *testing.T) {
	activeUploadRunCount.Add(1)
	defer activeUploadRunCount.Add(-1)

	cm := &ConfigManager{}
	_, err := cm.ClearResumableUploads()
	if err == nil {
		t.Fatal("expected ClearResumableUploads to fail while upload is active")
	}
}

func TestPreviewBackupFolder_ReadOnlySummary(t *testing.T) {
	dir := t.TempDir()
	imgNew := filepath.Join(dir, "new.jpg")
	imgUnsupported := filepath.Join(dir, "notes.txt")
	tmpPartial := filepath.Join(dir, "downloading.crdownload")

	if err := os.WriteFile(imgNew, make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imgUnsupported, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmpPartial, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := PreviewBackupFolder(dir)
	if err != nil {
		t.Fatalf("PreviewBackupFolder: %v", err)
	}
	if res.TotalFiles != 2 {
		t.Errorf("TotalFiles = %d, want 2 (ignoring .crdownload)", res.TotalFiles)
	}
	if res.SupportedFiles != 1 {
		t.Errorf("SupportedFiles = %d, want 1", res.SupportedFiles)
	}
	if res.UnsupportedFiles != 1 {
		t.Errorf("UnsupportedFiles = %d, want 1", res.UnsupportedFiles)
	}
	if res.NewFiles != 1 {
		t.Errorf("NewFiles = %d, want 1", res.NewFiles)
	}
	if res.EstimatedUploadBytes != 2048 {
		t.Errorf("EstimatedUploadBytes = %d, want 2048", res.EstimatedUploadBytes)
	}
}

func TestAutoBackupManager_ScanCallback(t *testing.T) {
	var called atomic.Int32
	done := make(chan struct{})

	m := NewAutoBackupManager(nil, nil, nil)
	m.SetOnScanComplete(func(newFiles int) {
		if called.Add(1) == 1 {
			close(done)
		}
	})

	// Test direct scanFolders with running=true on an empty temp dir.
	dir := t.TempDir()
	m.mu.Lock()
	m.running = true
	m.mu.Unlock()

	m.scanFolders([]string{dir})

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for onScanComplete callback")
	}
}
