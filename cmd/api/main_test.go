package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInfrastructureBoundary(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		dbError      error
		want         int
	}{
		{"GET", "/healthz", errors.New("offline"), 200},
		{"GET", "/readyz", nil, 200},
		{"GET", "/readyz", errors.New("secret database address"), 503},
		{"PUT", "/media", nil, 405},
		{"POST", "/v1/uploads", nil, 405},
		{"GET", "/v1/materials", nil, 404},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			h := routes(func(context.Context) error { return tc.dbError }, nil)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader("media")))
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d", w.Code, tc.want)
			}
			if strings.Contains(w.Body.String(), "secret") {
				t.Fatal("database detail leaked")
			}
		})
	}
}
