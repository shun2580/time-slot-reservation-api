package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNoSniff_setsHeaderOnEveryStatus(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNoContent, http.StatusNotFound, http.StatusInternalServerError} {
		h := NoSniff(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
		}))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
		if got := rr.Header().Get(NoSniffHeader); got != "nosniff" {
			t.Fatalf("status %d: %s = %q, want nosniff", status, NoSniffHeader, got)
		}
	}
}

func TestNoSniff_headerIsSetBeforeNextRuns(t *testing.T) {
	var seen string
	h := NoSniff(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = w.Header().Get(NoSniffHeader)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if seen != "nosniff" {
		t.Fatalf("次のハンドラが動く時にヘッダが未設定: %q", seen)
	}
}
