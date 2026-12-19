package middleware

import "net/http"

// NoSniffHeader は、ブラウザに Content-Type を信じさせ、本文から種類を推測させないヘッダ名。
const NoSniffHeader = "X-Content-Type-Options"

// NoSniff は、全てのレスポンスに X-Content-Type-Options: nosniff を付ける。
// 本文は json.Marshal の出力で、Content-Type は application/json か application/problem+json である。
// このヘッダで、ブラウザが本文を HTML などと推測することを止める。ヘッダは next が動く前に付けるので、
// 後続の処理が panic しても、回収された 500 のレスポンスにも付く。
func NoSniff(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(NoSniffHeader, "nosniff")
		next.ServeHTTP(w, r)
	})
}
