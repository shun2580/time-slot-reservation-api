package middleware_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 利用者の用意でも、503 にするのは error の中身が期限切れの時だけ。期限を過ぎた要求でも、別の error は 500 のまま。
func TestAuth_EnsureUserDeadlineErrorIs503AndOtherErrorsStay500(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
	}{
		{"期限切れの error", fmt.Errorf("利用者を確保できない: %w", context.DeadlineExceeded), http.StatusServiceUnavailable},
		{"期限切れでない error", errors.New("利用者を確保できない: invalid connection"), http.StatusInternalServerError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.users.err = c.err
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()
			req := httptest.NewRequest(http.MethodGet, "/reservations", nil).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+e.valid())
			rec := httptest.NewRecorder()
			e.handle.ServeHTTP(rec, req)

			if rec.Code != c.status {
				t.Fatalf("status = %d, want %d", rec.Code, c.status)
			}
			if p := decodeProblem(t, rec); p.Type != "about:blank" || p.Status != c.status {
				t.Errorf("problem = %+v", p)
			}
			if e.nextN.Load() != 0 {
				t.Error("EnsureUser が失敗したのに次の handler が呼ばれた")
			}
		})
	}
}
