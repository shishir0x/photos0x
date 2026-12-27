package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestSQLiteResumableUploadStore_CRUD(t *testing.T) {
	db, err := OpenDatabase(":memory:")
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	defer func() { _ = db.Close() }()

	store := NewSQLiteResumableUploadStore(db)

	got, err := store.GetResumableUpload("hash-1", 1024, "a@example.com")
	if err != nil {
		t.Fatalf("GetResumableUpload empty: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil record, got %+v", got)
	}

	err = store.SaveResumableUpload(ResumableUploadRecord{
		SHA1B64:       "hash-1",
		FileSize:      1024,
		Account:       "a@example.com",
		UploadToken:   "tok-1",
		BytesUploaded: 512,
	})
	if err != nil {
		t.Fatalf("SaveResumableUpload: %v", err)
	}

	// Account isolation: different account must not see a@example.com's token.
	other, err := store.GetResumableUpload("hash-1", 1024, "b@example.com")
	if err != nil {
		t.Fatalf("GetResumableUpload other account: %v", err)
	}
	if other != nil {
		t.Fatalf("expected nil for other account, got %+v", other)
	}

	// Upsert updates offset.
	err = store.SaveResumableUpload(ResumableUploadRecord{
		SHA1B64:       "hash-1",
		FileSize:      1024,
		Account:       "a@example.com",
		UploadToken:   "tok-1",
		BytesUploaded: 768,
	})
	if err != nil {
		t.Fatalf("SaveResumableUpload upsert: %v", err)
	}

	got, err = store.GetResumableUpload("hash-1", 1024, "a@example.com")
	if err != nil {
		t.Fatalf("GetResumableUpload: %v", err)
	}
	if got == nil || got.UploadToken != "tok-1" || got.BytesUploaded != 768 {
		t.Fatalf("unexpected record: %+v", got)
	}

	if err := store.DeleteResumableUpload("hash-1", 1024, "a@example.com"); err != nil {
		t.Fatalf("DeleteResumableUpload: %v", err)
	}
	got, err = store.GetResumableUpload("hash-1", 1024, "a@example.com")
	if err != nil {
		t.Fatalf("GetResumableUpload after delete: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil after delete, got %+v", got)
	}
}

func TestUploadChunkedWithResume_InterruptAndResume(t *testing.T) {
	db, err := OpenDatabase(":memory:")
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Build a deterministic 2560-byte file (3 chunks at chunkSize=1024: 1024, 1024, 512).
	payload := make([]byte, 2560)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	tmpFile := writeTempUploadTestFile(t, 0)
	if err := os.WriteFile(tmpFile, payload, 0o600); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	sha1B64 := sha1UploadTestFileB64(t, tmpFile)

	var received []byte
	var tokenCalls int32
	var failSecondChunk atomic.Bool
	failSecondChunk.Store(true)
	scottyBody := buildMinimalScottyBody()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			n := atomic.AddInt32(&tokenCalls, 1)
			w.Header().Set("X-GUploader-UploadID", fmt.Sprintf("chunk-sess-%d", n))
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			cr := r.Header.Get("Content-Range")
			if cr == fmt.Sprintf("bytes */%d", len(payload)) {
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(received)-1))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
			chunk, _ := io.ReadAll(r.Body)
			// Simulate Wi-Fi drop on the 2nd chunk during the first run.
			if len(received) == 1024 && failSecondChunk.Swap(false) {
				http.Error(w, "connection dropped", http.StatusServiceUnavailable)
				return
			}
			received = append(received, chunk...)
			if len(received) < len(payload) {
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(received)-1))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(scottyBody)
		}
	}))
	defer srv.Close()

	api := mockUploadAPI(t, srv)
	api.accountEmail = "user@example.com"
	api.chunkSize = 1024
	api.resumeStore = NewSQLiteResumableUploadStore(db)

	// Run 1: fails on chunk 2 after chunk 1 succeeds.
	_, err = api.UploadFileWithProgress(context.Background(), tmpFile, sha1B64, int64(len(payload)), nil)
	if err == nil {
		t.Fatal("expected error on simulated Wi-Fi drop")
	}

	// Verify SQLite saved the session at byte 1024.
	saved, err := api.resumeStore.GetResumableUpload(sha1B64, int64(len(payload)), "user@example.com")
	if err != nil {
		t.Fatalf("GetResumableUpload: %v", err)
	}
	if saved == nil || saved.UploadToken != "chunk-sess-1" || saved.BytesUploaded != 1024 {
		t.Fatalf("unexpected saved session: %+v", saved)
	}

	// Run 2: Wi-Fi is back; must resume from offset 1024 without acquiring a new token.
	var lastProgress int64
	tok, err := api.UploadFileWithProgress(context.Background(), tmpFile, sha1B64, int64(len(payload)), func(up, total int64, attempt int) {
		lastProgress = up
	})
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	if len(tok.Raw) == 0 {
		t.Fatal("expected non-empty finalize token")
	}
	if atomic.LoadInt32(&tokenCalls) != 1 {
		t.Errorf("expected exactly 1 GetUploadToken call across interrupted+resumed run, got %d", tokenCalls)
	}
	if !bytes.Equal(received, payload) {
		t.Errorf("reassembled bytes mismatch: got %d bytes, want %d bytes", len(received), len(payload))
	}
	if lastProgress != int64(len(payload)) {
		t.Errorf("expected final progress %d, got %d", len(payload), lastProgress)
	}

	// Verify SQLite session is cleaned up after completion.
	after, err := api.resumeStore.GetResumableUpload(sha1B64, int64(len(payload)), "user@example.com")
	if err != nil {
		t.Fatalf("GetResumableUpload after completion: %v", err)
	}
	if after != nil {
		t.Fatalf("expected resumable session to be deleted after completion, got %+v", after)
	}
}

func TestUploadChunkedWithResume_ExpiredSessionStartsFresh(t *testing.T) {
	db, err := OpenDatabase(":memory:")
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	defer func() { _ = db.Close() }()

	payload := bytes.Repeat([]byte("A"), 2048)
	tmpFile := writeTempUploadTestFile(t, 0)
	if err := os.WriteFile(tmpFile, payload, 0o600); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	sha1B64 := sha1UploadTestFileB64(t, tmpFile)

	store := NewSQLiteResumableUploadStore(db)
	if err := store.SaveResumableUpload(ResumableUploadRecord{
		SHA1B64:       sha1B64,
		FileSize:      int64(len(payload)),
		Account:       "user@example.com",
		UploadToken:   "expired-token",
		BytesUploaded: 1024,
	}); err != nil {
		t.Fatalf("seed expired session: %v", err)
	}

	var received []byte
	var tokenCalls int32
	scottyBody := buildMinimalScottyBody()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			atomic.AddInt32(&tokenCalls, 1)
			w.Header().Set("X-GUploader-UploadID", "fresh-token")
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			if r.URL.Query().Get("upload_id") == "expired-token" {
				http.Error(w, "session expired", http.StatusNotFound)
				return
			}
			chunk, _ := io.ReadAll(r.Body)
			received = append(received, chunk...)
			if len(received) < len(payload) {
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(received)-1))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(scottyBody)
		}
	}))
	defer srv.Close()

	api := mockUploadAPI(t, srv)
	api.accountEmail = "user@example.com"
	api.chunkSize = 1024
	api.resumeStore = store

	tok, err := api.UploadFileWithProgress(context.Background(), tmpFile, sha1B64, int64(len(payload)), nil)
	if err != nil {
		t.Fatalf("expected fallback to fresh session to succeed, got: %v", err)
	}
	if len(tok.Raw) == 0 {
		t.Fatal("expected non-empty finalize token")
	}
	if atomic.LoadInt32(&tokenCalls) != 1 {
		t.Errorf("expected 1 fresh token call, got %d", tokenCalls)
	}
	if !bytes.Equal(received, payload) {
		t.Errorf("payload mismatch: got %d bytes, want %d", len(received), len(payload))
	}
}

func TestUploadChunkedWithResume_OffsetQueryAlreadyComplete(t *testing.T) {
	db, err := OpenDatabase(":memory:")
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	defer func() { _ = db.Close() }()

	payload := bytes.Repeat([]byte("B"), 2048)
	tmpFile := writeTempUploadTestFile(t, 0)
	if err := os.WriteFile(tmpFile, payload, 0o600); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	sha1B64 := sha1UploadTestFileB64(t, tmpFile)

	store := NewSQLiteResumableUploadStore(db)
	if err := store.SaveResumableUpload(ResumableUploadRecord{
		SHA1B64:       sha1B64,
		FileSize:      int64(len(payload)),
		Account:       "user@example.com",
		UploadToken:   "already-done-token",
		BytesUploaded: 1024,
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	scottyBody := buildMinimalScottyBody()
	var putCalls int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			atomic.AddInt32(&putCalls, 1)
			if r.Header.Get("Content-Range") == fmt.Sprintf("bytes */%d", len(payload)) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(scottyBody)
				return
			}
			t.Errorf("unexpected chunk PUT after 200 on offset query")
		}
	}))
	defer srv.Close()

	api := mockUploadAPI(t, srv)
	api.accountEmail = "user@example.com"
	api.chunkSize = 1024
	api.resumeStore = store

	tok, err := api.UploadFileWithProgress(context.Background(), tmpFile, sha1B64, int64(len(payload)), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tok.Raw) == 0 {
		t.Fatal("expected non-empty finalize token")
	}
	if atomic.LoadInt32(&putCalls) != 1 {
		t.Errorf("expected exactly 1 PUT (offset query), got %d", putCalls)
	}
	after, _ := store.GetResumableUpload(sha1B64, int64(len(payload)), "user@example.com")
	if after != nil {
		t.Fatalf("expected session deleted, got %+v", after)
	}
}

func TestUploadChunkedWithResume_PauseAndResumeSavesState(t *testing.T) {
	db, err := OpenDatabase(":memory:")
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	defer func() { _ = db.Close() }()

	payload := make([]byte, 2560)
	for i := range payload {
		payload[i] = byte(i % 199)
	}
	tmpFile := writeTempUploadTestFile(t, 0)
	if err := os.WriteFile(tmpFile, payload, 0o600); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	sha1B64 := sha1UploadTestFileB64(t, tmpFile)

	var received []byte
	var chunkCount atomic.Int32
	pausedCh := make(chan struct{}, 1)
	scottyBody := buildMinimalScottyBody()

	m := NewUploadManager(NopReporter{}, nil)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			w.Header().Set("X-GUploader-UploadID", "pause-sess-1")
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			chunk, _ := io.ReadAll(r.Body)
			received = append(received, chunk...)
			n := chunkCount.Add(1)
			if n == 1 {
				// Trigger pause immediately after chunk 1 completes.
				m.Pause()
				select {
				case pausedCh <- struct{}{}:
				default:
				}
			}
			if len(received) < len(payload) {
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(received)-1))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(scottyBody)
		}
	}))
	defer srv.Close()

	store := NewSQLiteResumableUploadStore(db)
	api := mockUploadAPI(t, srv)
	api.accountEmail = "user@example.com"
	api.chunkSize = 1024
	api.resumeStore = store
	api.pauseWaiter = func(ctx context.Context, offset, total int64) error {
		return m.waitIfPausedDuringUpload(ctx, 0, tmpFile, offset, total)
	}

	done := make(chan error, 1)
	go func() {
		_, uploadErr := api.UploadFileWithProgress(context.Background(), tmpFile, sha1B64, int64(len(payload)), nil)
		done <- uploadErr
	}()

	<-pausedCh
	// Wait briefly to confirm chunk 2 is NOT sent while paused and SQLite holds offset 1024.
	time.Sleep(50 * time.Millisecond)
	if chunkCount.Load() != 1 {
		t.Fatalf("expected upload to pause after chunk 1, but %d chunks were sent", chunkCount.Load())
	}
	saved, err := store.GetResumableUpload(sha1B64, int64(len(payload)), "user@example.com")
	if err != nil || saved == nil || saved.BytesUploaded != 1024 {
		t.Fatalf("expected SQLite state saved at 1024 while paused, got (%+v, %v)", saved, err)
	}

	m.Resume()
	if err := <-done; err != nil {
		t.Fatalf("upload after resume failed: %v", err)
	}
	if !bytes.Equal(received, payload) {
		t.Fatalf("reassembled payload mismatch: got %d bytes, want %d bytes", len(received), len(payload))
	}
}
