package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 503 にするのは、返ってきた error の中身が期限切れの時だけ。期限を過ぎた要求でも、別の error は 500 のまま
// (書き込みの確定の返事が届かぬ時は、予約が残っている事がある。503 は「残っていない」と読まれる)。
func TestReservationCreate_DeadlineErrorIs503AndOtherErrorsStay500(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
	}{
		{"期限切れの error", fmt.Errorf("枠を読めない: %w", context.DeadlineExceeded), http.StatusServiceUnavailable},
		{"期限切れでない error", errors.New("コミットできない: invalid connection"), http.StatusInternalServerError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()
			req := httptest.NewRequest(http.MethodPost, "/slots/"+rsvTestSlotID+"/reservations", nil).WithContext(ctx)
			req.Header.Set("X-Test-Role", "user")
			rr := httptest.NewRecorder()
			rsvRouter(t, &rsvStub{err: c.err}).ServeHTTP(rr, req)

			var p map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &p); err != nil {
				t.Fatal(err)
			}
			if rr.Code != c.status || p["type"] != "about:blank" || rr.Header().Get("Content-Type") != "application/problem+json" {
				t.Fatalf("status=%d type=%v ct=%q, want %d", rr.Code, p["type"], rr.Header().Get("Content-Type"), c.status)
			}
		})
	}
}
