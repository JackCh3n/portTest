package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type benchmarkBody struct {
	*strings.Reader
}

func (*benchmarkBody) Close() error { return nil }

func BenchmarkHTTPHandlers(b *testing.B) {
	cases := []struct {
		name    string
		method  string
		target  string
		body    string
		handler http.HandlerFunc
	}{
		{name: "Health", method: http.MethodGet, target: "/health", handler: handleHealth},
		{name: "RootJSON", method: http.MethodGet, target: "/", handler: handleRoot},
		{name: "Info", method: http.MethodGet, target: "/info", handler: handleInfo},
		{name: "EchoGET", method: http.MethodGet, target: "/echo?a=1", handler: handleEcho},
		{name: "EchoPOST1KB", method: http.MethodPost, target: "/echo", body: strings.Repeat("x", 1024), handler: handleEcho},
		{name: "EchoPOST64KB", method: http.MethodPost, target: "/echo", body: strings.Repeat("x", 64*1024), handler: handleEcho},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			body := &benchmarkBody{Reader: strings.NewReader(tc.body)}
			req := httptest.NewRequest(tc.method, tc.target, body)
			req.RemoteAddr = "127.0.0.1:12345"
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				body.Reset(tc.body)
				req.Body = body
				rec := httptest.NewRecorder()
				tc.handler(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("status = %d, want 200", rec.Code)
				}
			}
		})
	}
}

func BenchmarkStaticDirectory(b *testing.B) {
	for _, count := range []int{100, 1000} {
		b.Run(fmt.Sprintf("Entries%d", count), func(b *testing.B) {
			dir := b.TempDir()
			for i := 0; i < count; i++ {
				name := filepath.Join(dir, fmt.Sprintf("file-%04d.txt", i))
				if err := os.WriteFile(name, nil, 0o644); err != nil {
					b.Fatal(err)
				}
			}

			handler := makeStaticFileHandler(http.Dir(dir), "")
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("status = %d, want 200", rec.Code)
				}
			}
		})
	}
}
