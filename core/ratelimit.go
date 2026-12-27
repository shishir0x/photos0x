package core

import (
	"context"
	"io"
	"sync"
	"time"
)

// UploadRateLimiter enforces a shared bytes-per-second cap across one or more
// concurrent upload workers using a token-bucket algorithm.
type UploadRateLimiter struct {
	mu           sync.Mutex
	bytesPerSec  float64
	burstBytes   float64
	tokens       float64
	lastRefillAt time.Time
}

// NewUploadRateLimiter creates a limiter for maxSpeedMBps (in MiB/s).
// Returns nil when maxSpeedMBps <= 0 (unlimited).
func NewUploadRateLimiter(maxSpeedMBps float64) *UploadRateLimiter {
	if maxSpeedMBps <= 0 {
		return nil
	}
	bps := maxSpeedMBps * 1024 * 1024
	burst := max(bps, 256*1024) // Allow at least 256 KiB burst for smooth HTTP writes
	return &UploadRateLimiter{
		bytesPerSec:  bps,
		burstBytes:   burst,
		tokens:       burst,
		lastRefillAt: time.Now(),
	}
}

// Wait blocks until n bytes are permitted or ctx is cancelled.
func (l *UploadRateLimiter) Wait(ctx context.Context, n int) error {
	if l == nil || n <= 0 {
		return nil
	}
	need := float64(n)
	for {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}

		l.mu.Lock()
		now := time.Now()
		elapsed := now.Sub(l.lastRefillAt).Seconds()
		if elapsed > 0 {
			l.tokens += elapsed * l.bytesPerSec
			if l.tokens > l.burstBytes {
				l.tokens = l.burstBytes
			}
			l.lastRefillAt = now
		}

		if l.tokens >= need || l.tokens >= l.burstBytes {
			l.tokens -= need
			l.mu.Unlock()
			return nil
		}

		deficit := need - l.tokens
		waitDur := time.Duration((deficit / l.bytesPerSec) * float64(time.Second))
		if waitDur < time.Millisecond {
			waitDur = time.Millisecond
		}
		l.mu.Unlock()

		timer := time.NewTimer(waitDur)
		if ctx != nil {
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		} else {
			<-timer.C
		}
	}
}

type rateLimitedReader struct {
	ctx     context.Context
	reader  io.Reader
	limiter *UploadRateLimiter
}

func newRateLimitedReader(ctx context.Context, reader io.Reader, limiter *UploadRateLimiter) io.Reader {
	if limiter == nil {
		return reader
	}
	return &rateLimitedReader{
		ctx:     ctx,
		reader:  reader,
		limiter: limiter,
	}
}

func (r *rateLimitedReader) Read(p []byte) (int, error) {
	// Cap per-Read slice to 64 KiB so progress and throttling remain smooth.
	if len(p) > 64*1024 {
		p = p[:64*1024]
	}
	n, err := r.reader.Read(p)
	if n > 0 {
		if waitErr := r.limiter.Wait(r.ctx, n); waitErr != nil {
			return n, waitErr
		}
	}
	return n, err
}
