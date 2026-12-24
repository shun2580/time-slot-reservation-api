package middleware

import (
	"context"
	"net/http"
	"time"
)

// Deadline は、要求の context に期限 d を付ける。期限を過ぎると、接続の空きの待ちと実行中の SQL が打ち切られる。
// 始まった COMMIT は打ち切られない。応答は下流が書く(期限切れの error を 503 にする)。
func Deadline(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
