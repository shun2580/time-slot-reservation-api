package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// どの要求にも期限が付き、応答を書く期限(writeTimeout)より前に切れる。
func TestBuildHandler_requestHasDeadline(t *testing.T) {
	logger, _ := testLogger()
	var left time.Duration
	var has bool
	h := buildHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var dl time.Time
		if dl, has = r.Context().Deadline(); has {
			left = time.Until(dl)
		}
	}), logger)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if !has {
		t.Fatal("要求の context に期限が無い")
	}
	if left <= 0 || left >= writeTimeout {
		t.Fatalf("期限までの残り %v は 0 より大きく writeTimeout(%v)より短いはず", left, writeTimeout)
	}
}
