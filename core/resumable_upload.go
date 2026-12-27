package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// defaultChunkSize is 16 MiB (a multiple of 256 KiB, as required by Scotty
// intermediate chunks). Files larger than this are uploaded in chunks with
// SQLite-backed resume state.
const defaultChunkSize int64 = 16 * 1024 * 1024

// ResumableUploadRecord tracks an in-progress chunked upload session so that
// interrupted large uploads can resume from the last server-confirmed offset.
type ResumableUploadRecord struct {
	SHA1B64       string
	FileSize      int64
	Account       string
	UploadToken   string
	BytesUploaded int64
	UpdatedAt     int64
}

// ResumableUploadStore persists chunked upload session state across restarts
// and network interruptions.
type ResumableUploadStore interface {
	GetResumableUpload(sha1B64 string, fileSize int64, account string) (*ResumableUploadRecord, error)
	SaveResumableUpload(rec ResumableUploadRecord) error
	DeleteResumableUpload(sha1B64 string, fileSize int64, account string) error
}

// SQLiteResumableUploadStore implements ResumableUploadStore backed by SQLite.
type SQLiteResumableUploadStore struct {
	db *sql.DB
}

// NewSQLiteResumableUploadStore creates a SQLite-backed ResumableUploadStore.
func NewSQLiteResumableUploadStore(db *sql.DB) *SQLiteResumableUploadStore {
	if db == nil {
		return nil
	}
	return &SQLiteResumableUploadStore{db: db}
}

func (s *SQLiteResumableUploadStore) GetResumableUpload(sha1B64 string, fileSize int64, account string) (*ResumableUploadRecord, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	var rec ResumableUploadRecord
	err := s.db.QueryRow(`
		SELECT sha1_b64, file_size, account, upload_token, bytes_uploaded, updated_at
		FROM resumable_uploads
		WHERE sha1_b64 = ? AND file_size = ? AND account = ?;
	`, sha1B64, fileSize, account).Scan(
		&rec.SHA1B64,
		&rec.FileSize,
		&rec.Account,
		&rec.UploadToken,
		&rec.BytesUploaded,
		&rec.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *SQLiteResumableUploadStore) SaveResumableUpload(rec ResumableUploadRecord) error {
	if s == nil || s.db == nil {
		return nil
	}
	now := rec.UpdatedAt
	if now == 0 {
		now = time.Now().Unix()
	}
	_, err := s.db.Exec(`
		INSERT INTO resumable_uploads (sha1_b64, file_size, account, upload_token, bytes_uploaded, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(sha1_b64, file_size, account) DO UPDATE SET
			upload_token = excluded.upload_token,
			bytes_uploaded = excluded.bytes_uploaded,
			updated_at = excluded.updated_at;
	`, rec.SHA1B64, rec.FileSize, rec.Account, rec.UploadToken, rec.BytesUploaded, now)
	return err
}

func (s *SQLiteResumableUploadStore) DeleteResumableUpload(sha1B64 string, fileSize int64, account string) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.Exec(`
		DELETE FROM resumable_uploads
		WHERE sha1_b64 = ? AND file_size = ? AND account = ?;
	`, sha1B64, fileSize, account)
	return err
}

// CountResumableUploads returns the number of saved partial upload sessions.
func (s *SQLiteResumableUploadStore) CountResumableUploads() (int, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM resumable_uploads;`).Scan(&count)
	return count, err
}

// ClearAllResumableUploads removes all saved partial upload sessions and returns
// the number of rows deleted.
func (s *SQLiteResumableUploadStore) ClearAllResumableUploads() (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	res, err := s.db.Exec(`DELETE FROM resumable_uploads;`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (a *Api) effectiveChunkSize() int64 {
	if a.chunkSize > 0 {
		return a.chunkSize
	}
	return defaultChunkSize
}

func uploadInteractiveURL(uploadToken string) string {
	return "https://photos.googleapis.com/data/upload/uploadmedia/interactive?upload_id=" + uploadToken
}

// parseRangeLastByte parses a Scotty Range header like "bytes=0-16777215" and
// returns the inclusive last byte index.
func parseRangeLastByte(rangeHeader string) (int64, bool) {
	v := strings.TrimSpace(rangeHeader)
	if v == "" {
		return 0, false
	}
	v = strings.TrimPrefix(v, "bytes=")
	parts := strings.SplitN(v, "-", 2)
	if len(parts) != 2 {
		return 0, false
	}
	lastByte, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil || lastByte < 0 {
		return 0, false
	}
	return lastByte, true
}

func (a *Api) setCommonUploadHeaders(req *http.Request, bearerToken string) {
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Accept-Language", a.language)
	req.Header.Set("User-Agent", a.userAgent)
	req.Header.Set("Authorization", "Bearer "+bearerToken)
}

// uploadChunkedWithResume uploads a file in chunks, saving the Scotty session
// token and confirmed byte offset in SQLite after each chunk. If a saved
// session exists from an earlier interrupted run, it queries the server's
// confirmed offset (308 Resume Incomplete) and resumes from that byte.
func (a *Api) uploadChunkedWithResume(
	ctx context.Context,
	filePath string,
	sha1HashB64 string,
	fileSize int64,
	onProgress UploadProgressCallback,
) (ScottyFinalizeToken, error) {
	if ctx.Err() != nil {
		return ScottyFinalizeToken{}, ctx.Err()
	}

	chunkSize := a.effectiveChunkSize()
	var uploadToken string
	var offset int64

	// Check for a previously saved upload session for this file and account.
	if a.resumeStore != nil {
		rec, err := a.resumeStore.GetResumableUpload(sha1HashB64, fileSize, a.accountEmail)
		if err == nil && rec != nil && rec.UploadToken != "" {
			uploadURL := uploadInteractiveURL(rec.UploadToken)
			serverOffset, completed, expired, qErr := a.queryUploadOffset(ctx, uploadURL, fileSize)
			if qErr != nil {
				// Network / transient failure: keep the saved session so the next run can resume.
				return ScottyFinalizeToken{}, fmt.Errorf("failed to query resumable upload offset: %w", qErr)
			}
			if completed != nil {
				_ = a.resumeStore.DeleteResumableUpload(sha1HashB64, fileSize, a.accountEmail)
				if onProgress != nil {
					onProgress(fileSize, fileSize, 1)
				}
				return *completed, nil
			}
			if expired || serverOffset < 0 || serverOffset >= fileSize {
				_ = a.resumeStore.DeleteResumableUpload(sha1HashB64, fileSize, a.accountEmail)
			} else {
				uploadToken = rec.UploadToken
				offset = serverOffset
			}
		}
	}

	// Acquire a new upload session if none could be resumed.
	if uploadToken == "" {
		tok, err := a.GetUploadTokenContext(ctx, sha1HashB64, fileSize)
		if err != nil {
			return ScottyFinalizeToken{}, fmt.Errorf("failed to acquire upload token: %w", err)
		}
		uploadToken = tok
		offset = 0
		if a.resumeStore != nil {
			_ = a.resumeStore.SaveResumableUpload(ResumableUploadRecord{
				SHA1B64:       sha1HashB64,
				FileSize:      fileSize,
				Account:       a.accountEmail,
				UploadToken:   uploadToken,
				BytesUploaded: 0,
			})
		}
	}

	file, err := os.Open(filePath)
	if err != nil {
		return ScottyFinalizeToken{}, fmt.Errorf("error opening file: %w", err)
	}
	defer func() { _ = file.Close() }()

	if onProgress != nil {
		onProgress(offset, fileSize, 1)
	}

	uploadURL := uploadInteractiveURL(uploadToken)
	for offset < fileSize {
		if ctx.Err() != nil {
			return ScottyFinalizeToken{}, ctx.Err()
		}

		// If paused, block here AFTER the last confirmed offset has already been
		// saved to SQLite so Resume continues seamlessly or a later restart picks
		// up from this exact byte offset.
		if a.pauseWaiter != nil {
			if err := a.pauseWaiter(ctx, offset, fileSize); err != nil {
				return ScottyFinalizeToken{}, err
			}
		}

		end := offset + chunkSize - 1
		if end >= fileSize {
			end = fileSize - 1
		}
		chunkLen := end - offset + 1

		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			return ScottyFinalizeToken{}, fmt.Errorf("error seeking file to offset %d: %w", offset, err)
		}

		var reader io.Reader = io.LimitReader(file, chunkLen)
		if onProgress != nil {
			baseOffset := offset
			reader = NewProgressReader(reader, chunkLen, func(bytesRead, _ int64) {
				onProgress(baseOffset+bytesRead, fileSize, 1)
			})
		}

		completed, nextOffset, expired, err := a.doChunkUploadRequest(ctx, uploadURL, reader, chunkLen, offset, end, fileSize)
		if err != nil {
			if expired && a.resumeStore != nil {
				_ = a.resumeStore.DeleteResumableUpload(sha1HashB64, fileSize, a.accountEmail)
			}
			return ScottyFinalizeToken{}, err
		}

		if completed != nil {
			if a.resumeStore != nil {
				_ = a.resumeStore.DeleteResumableUpload(sha1HashB64, fileSize, a.accountEmail)
			}
			if onProgress != nil {
				onProgress(fileSize, fileSize, 1)
			}
			return *completed, nil
		}

		if nextOffset <= offset {
			return ScottyFinalizeToken{}, fmt.Errorf("chunked upload did not advance offset (stuck at %d)", offset)
		}
		offset = nextOffset

		if a.resumeStore != nil {
			_ = a.resumeStore.SaveResumableUpload(ResumableUploadRecord{
				SHA1B64:       sha1HashB64,
				FileSize:      fileSize,
				Account:       a.accountEmail,
				UploadToken:   uploadToken,
				BytesUploaded: offset,
			})
		}
		if onProgress != nil {
			onProgress(offset, fileSize, 1)
		}
	}

	return ScottyFinalizeToken{}, fmt.Errorf("chunked upload finished without finalize token")
}

// queryUploadOffset asks the Scotty server how many bytes have been received
// for an existing upload session using Content-Range: bytes */<fileSize>.
func (a *Api) queryUploadOffset(ctx context.Context, uploadURL string, fileSize int64) (int64, *ScottyFinalizeToken, bool, error) {
	reqCtx, cancel := withMetadataTimeout(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPut, uploadURL, http.NoBody)
	if err != nil {
		return 0, nil, false, fmt.Errorf("error creating offset query request: %w", err)
	}
	req.ContentLength = 0

	bearerToken, err := a.BearerTokenContext(reqCtx)
	if err != nil {
		return 0, nil, false, fmt.Errorf("failed to get bearer token: %w", err)
	}
	a.setCommonUploadHeaders(req, bearerToken)
	req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", fileSize))

	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, false, fmt.Errorf("offset query request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusPermanentRedirect {
		if lastByte, ok := parseRangeLastByte(resp.Header.Get("Range")); ok {
			return lastByte + 1, nil, false, nil
		}
		return 0, nil, false, nil
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		bodyBytes, err := ReadResponseBody(resp)
		if err != nil {
			return 0, nil, false, fmt.Errorf("failed to read offset query response: %w", err)
		}
		token, err := ParseScottyFinalizeToken(bodyBytes)
		if err != nil {
			return 0, nil, false, fmt.Errorf("invalid finalize response on offset query: %w", err)
		}
		return fileSize, &token, false, nil
	}

	// 404 / 410 / other non-retryable 4xx means the saved upload session expired or is invalid.
	retryable, _ := ShouldRetryUpload(resp.StatusCode)
	if !retryable {
		return 0, nil, true, nil
	}

	body, _ := ReadResponseBody(resp)
	return 0, nil, false, fmt.Errorf("offset query failed with status %d: %s", resp.StatusCode, string(body))
}

// doChunkUploadRequest sends a single Content-Range PUT chunk.
func (a *Api) doChunkUploadRequest(
	ctx context.Context,
	uploadURL string,
	reader io.Reader,
	chunkLen int64,
	offset int64,
	end int64,
	fileSize int64,
) (*ScottyFinalizeToken, int64, bool, error) {
	limitedReader := newRateLimitedReader(ctx, reader, a.rateLimiter)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, io.NopCloser(limitedReader))
	if err != nil {
		return nil, 0, false, fmt.Errorf("error creating chunk request: %w", err)
	}
	req.ContentLength = chunkLen

	bearerToken, err := a.BearerTokenContext(ctx)
	if err != nil {
		return nil, 0, false, fmt.Errorf("failed to get bearer token: %w", err)
	}
	a.setCommonUploadHeaders(req, bearerToken)
	req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, end, fileSize))

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, 0, false, fmt.Errorf("chunk upload request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusPermanentRedirect {
		if lastByte, ok := parseRangeLastByte(resp.Header.Get("Range")); ok {
			return nil, lastByte + 1, false, nil
		}
		return nil, end + 1, false, nil
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		bodyBytes, err := ReadResponseBody(resp)
		if err != nil {
			return nil, 0, false, fmt.Errorf("failed to read chunk response body: %w", err)
		}
		token, err := ParseScottyFinalizeToken(bodyBytes)
		if err != nil {
			return nil, 0, false, fmt.Errorf("invalid upload finalize response: %w", err)
		}
		return &token, fileSize, false, nil
	}

	body, _ := ReadResponseBody(resp)
	bodyStr := string(body)
	retryable, _ := ShouldRetryUpload(resp.StatusCode)
	if !retryable {
		expired := resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone
		return nil, 0, expired, &PermanentUploadError{
			StatusCode: resp.StatusCode,
			Body:       bodyStr,
		}
	}

	return nil, 0, false, fmt.Errorf("chunk upload failed with status %d: %s", resp.StatusCode, bodyStr)
}

func formatByteCount(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
