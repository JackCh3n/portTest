package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHandleEchoBodyLimit(t *testing.T) {
	config = Config{Code: http.StatusOK}

	t.Run("AtLimit", func(t *testing.T) {
		body := strings.Repeat("x", maxEchoBodyBytes)
		req := httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader(body))
		rec := httptest.NewRecorder()
		handleEcho(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 = %d, want 200", rec.Code)
		}
	})

	t.Run("OverLimit", func(t *testing.T) {
		body := strings.Repeat("x", maxEchoBodyBytes+1)
		req := httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader(body))
		rec := httptest.NewRecorder()
		handleEcho(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("状态码 = %d, want 413", rec.Code)
		}
	})
}

type failingReadCloser struct{}

func (failingReadCloser) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (failingReadCloser) Close() error             { return nil }

func TestHandleEchoReadError(t *testing.T) {
	config = Config{Code: http.StatusOK}
	req := httptest.NewRequest(http.MethodPost, "/echo", nil)
	req.Body = failingReadCloser{}
	rec := httptest.NewRecorder()
	handleEcho(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
}

func TestDirListCacheSingleflightAndTTL(t *testing.T) {
	cache := newDirListCache(30 * time.Millisecond)
	var builds atomic.Int32
	build := func() []byte {
		builds.Add(1)
		time.Sleep(5 * time.Millisecond)
		return []byte("cached")
	}

	const workers = 32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			if got := string(cache.load("/", build)); got != "cached" {
				t.Errorf("cache load = %q, want cached", got)
			}
		}()
	}
	wg.Wait()
	if got := builds.Load(); got != 1 {
		t.Fatalf("并发回源次数 = %d, want 1", got)
	}

	if got := string(cache.load("/", build)); got != "cached" {
		t.Fatalf("缓存命中值 = %q, want cached", got)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("缓存命中后回源次数 = %d, want 1", got)
	}

	time.Sleep(50 * time.Millisecond)
	_ = cache.load("/", build)
	if got := builds.Load(); got != 2 {
		t.Fatalf("TTL 到期后回源次数 = %d, want 2", got)
	}
}

func TestHasDotSegment(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"/", false},
		{"/static/file.txt", false},
		{"/static/.git/config", true},
		{"/.ssh/", true},
		{"/a/../b", true},
		{"/a/.hidden", true},
		{"", false},
	}
	for _, tt := range tests {
		if got := hasDotSegment(tt.path); got != tt.want {
			t.Errorf("hasDotSegment(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}
