package core

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"
)

func TestNewHTTPClientWithProxy_PreservesTLSVerification(t *testing.T) {
	cases := []struct {
		name     string
		proxyURL string
		wantErr  bool
	}{
		{name: "no proxy", proxyURL: "", wantErr: false},
		{name: "http proxy", proxyURL: "http://127.0.0.1:8080", wantErr: false},
		{name: "https proxy", proxyURL: "https://proxy.example.com:8443", wantErr: false},
		{name: "invalid proxy missing scheme", proxyURL: "127.0.0.1:8080", wantErr: true},
		{name: "invalid proxy bad url", proxyURL: "://bad", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, err := NewHTTPClientWithProxy(tc.proxyURL)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for proxy %q, got nil", tc.proxyURL)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			tr, ok := client.Transport.(*http.Transport)
			if !ok {
				t.Fatalf("expected *http.Transport, got %T", client.Transport)
			}
			if tr.TLSClientConfig == nil {
				t.Fatal("TLSClientConfig must be initialized")
			}
			if tr.TLSClientConfig.InsecureSkipVerify {
				t.Fatalf("InsecureSkipVerify must remain false even when proxy %q is configured", tc.proxyURL)
			}
			if tr.TLSClientConfig.MinVersion < tls.VersionTLS12 {
				t.Fatalf("expected MinVersion >= TLS 1.2, got %d", tr.TLSClientConfig.MinVersion)
			}
		})
	}
}

func TestApi_MetadataContextCancellation(t *testing.T) {
	unblock := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer srv.Close()
	defer close(unblock)

	api := mockUploadAPI(t, srv)
	api.commitEndpoint = srv.URL

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	_, err := api.FindRemoteMediaByHashContext(ctx, make([]byte, 20))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FindRemoteMediaByHashContext: expected context.DeadlineExceeded, got %v", err)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	_, err = api.GetUploadTokenContext(ctx2, "abc", 123)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("GetUploadTokenContext: expected context.Canceled, got %v", err)
	}
}

func TestUploadManager_WorkerInitFailureDrainsQueue(t *testing.T) {
	m := NewUploadManager(NopReporter{}, nil)
	workChan := make(chan UploadWorkItem, 3)
	results := make(chan FileUploadResult, 3)

	paths := []string{"a.jpg", "b.jpg", "c.jpg"}
	for _, p := range paths {
		workChan <- UploadWorkItem{
			Kind:   UploadWorkSingle,
			Single: &SingleMedia{Path: p},
		}
	}
	close(workChan)

	m.wg.Add(1)
	go m.runWorker(0, workChan, results, UploadOptions{
		Api: ApiOptions{Account: "nonexistent@example.com"},
	})
	m.wg.Wait()
	close(results)

	var got []FileUploadResult
	for res := range results {
		got = append(got, res)
	}
	if len(got) != len(paths) {
		t.Fatalf("expected %d terminal results, got %d", len(paths), len(got))
	}
	for i, res := range got {
		if !res.IsError || res.Error == nil {
			t.Errorf("result[%d] expected error result, got %+v", i, res)
		}
	}
}

func TestUploadManager_ProcessWorkerItem_NoGoroutineLeak(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	api := mockUploadAPI(t, srv)
	m := NewUploadManager(NopReporter{}, nil)
	batchCancel := make(chan struct{})
	defer close(batchCancel)

	tmpFile := writeTempUploadTestFile(t, 64)
	results := make(chan FileUploadResult, 20)

	// Warm up once, then measure goroutine count across 20 items.
	m.processWorkerItem(0, batchCancel, api, UploadWorkItem{
		Kind:   UploadWorkSingle,
		Single: &SingleMedia{Path: tmpFile},
	}, results, UploadOptions{})
	<-results

	runtime.GC()
	before := runtime.NumGoroutine()

	for i := 0; i < 20; i++ {
		m.processWorkerItem(0, batchCancel, api, UploadWorkItem{
			Kind:   UploadWorkSingle,
			Single: &SingleMedia{Path: tmpFile},
		}, results, UploadOptions{})
		<-results
	}

	// Give runtime a brief moment to park/reap any finished goroutines.
	time.Sleep(20 * time.Millisecond)
	runtime.GC()
	after := runtime.NumGoroutine()

	// Before the fix, 20 iterations leaked 20 watcher goroutines.
	if after-before > 2 {
		t.Fatalf("goroutine leak detected: before=%d after=%d (delta=%d)", before, after, after-before)
	}
}
