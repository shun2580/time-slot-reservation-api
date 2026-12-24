package middleware_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// 利用者の用意の失敗が usecase.ErrUnavailable(ロックの待ちの時間切れ・デッドロック)なら 503、ほかは 500。
// どちらも next を呼ばず、ログに sub を出さない。
func TestAuth_EnsureUserFailure_StatusAndLog(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
	}{
		{"一時的に利用できない", fmt.Errorf("利用者を確保できない: %w", usecase.ErrUnavailable), http.StatusServiceUnavailable},
		{"ほかの失敗", errors.New("connection refused"), http.StatusInternalServerError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.users.err = c.err
			rec := e.callToken(e.valid())
			if rec.Code != c.status {
				t.Errorf("status = %d, want %d", rec.Code, c.status)
			}
			p := decodeProblem(t, rec)
			if p.Type != "about:blank" || p.Title != http.StatusText(c.status) || p.Status != c.status {
				t.Errorf("problem = %+v", p)
			}
			if e.nextN.Load() != 0 {
				t.Error("EnsureUser が失敗したのに next を呼んだ")
			}
			logs := e.logs.String()
			if !strings.Contains(logs, `"msg":"ensure user failed"`) || !strings.Contains(logs, `"request_id":`) {
				t.Errorf("失敗の記録の行が無い: %s", logs)
			}
			if strings.Contains(logs, testSub) {
				t.Error("ログに sub が出ている")
			}
		})
	}
}
