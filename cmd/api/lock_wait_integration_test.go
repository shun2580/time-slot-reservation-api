package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/golang-jwt/jwt/v5"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/repository"
	"github.com/shun2580/time-slot-reservation-api/internal/repository/repotest"
)

// StartMySQL が使い回すコンテナを、試験の後に止める。
func TestMain(m *testing.M) {
	os.Exit(repotest.Main(m))
}

const (
	itIssuer   = "http://issuer.invalid/realms/test"
	itAudience = "reservation-api"
	itKID      = "test-key"
)

// apiEnv は、製品の環境変数の組と、試験の利用者の token を作る鍵を持つ。
type apiEnv struct {
	db     *sql.DB
	getenv func(string) string
	key    *rsa.PrivateKey
}

func newAPIEnv(t *testing.T) *apiEnv {
	t.Helper()
	db, dsn := repotest.StartMySQLWithDSN(t)
	c, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	host, port, found := strings.Cut(c.Addr, ":")
	if !found {
		t.Fatalf("DB の宛先を読めない: %q", c.Addr)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "use": "sig", "alg": "RS256", "kid": itKID,
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	t.Cleanup(jwks.Close)
	env := map[string]string{
		"APP_HTTP_ADDR": "127.0.0.1:0", "APP_DB_HOST": host, "APP_DB_PORT": port,
		"APP_DB_USER": c.User, "APP_DB_PASSWORD": c.Passwd, "APP_DB_NAME": c.DBName,
		"APP_KEYCLOAK_ISSUER": itIssuer, "APP_KEYCLOAK_JWKS_URL": jwks.URL, "APP_JWT_AUDIENCE": itAudience,
	}
	return &apiEnv{db: db, getenv: func(k string) string { return env[k] }, key: key}
}

func (e *apiEnv) token(t *testing.T, sub string) string {
	t.Helper()
	tk := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": itIssuer, "aud": itAudience, "sub": sub, "exp": time.Now().Add(10 * time.Minute).Unix(),
	})
	tk.Header["kid"] = itKID
	s, err := tk.SignedString(e.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *apiEnv) publishedSlot(t *testing.T) entity.Slot {
	t.Helper()
	now := time.Now().In(entity.JST)
	start := now.Add(240 * time.Hour).Truncate(time.Second)
	s, err := repository.NewSlotRepository(e.db).Insert(context.Background(), entity.Slot{PublicID: entity.NewPublicID(), Title: "朝の枠", Capacity: 10,
		StartAt: start, EndAt: start.Add(time.Hour), ReservationDeadlineAt: start.Add(-time.Hour), Status: entity.SlotPublished, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// holdSlot は、別の接続で枠の行を FOR UPDATE で握る。返る関数で放す(2 度呼んでもよい)。
func (e *apiEnv) holdSlot(t *testing.T, id int64) (release func()) {
	t.Helper()
	tx, err := e.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(func() {
		if err := tx.Rollback(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(release)
	var got int64
	if err := tx.QueryRow(`SELECT id FROM slots WHERE id = ? FOR UPDATE`, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return release
}

// lockWaiters は、この database で、FOR UPDATE の文を打ったまま返っていない接続の数を返す。
// 枠の行が握られている間、その枠を FOR UPDATE で読む文は終われないので、待っている接続の数になる。
func (e *apiEnv) lockWaiters(t *testing.T) (n int) {
	t.Helper()
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM information_schema.processlist
WHERE ID <> CONNECTION_ID() AND DB = DATABASE() AND INFO LIKE '%FOR UPDATE%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// waitFor は cond が真になるまで見続ける。within を過ぎたら試験を止める。
func waitFor(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	end := time.Now().Add(within)
	for !cond() {
		if time.Now().After(end) {
			t.Fatalf("%v のうちに%sを確かめられない", within, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// rows は、枠の予約の行・有効な予約・履歴・通知待ちの数を返す。
func (e *apiEnv) rows(t *testing.T, slotID int64) (got [4]int) {
	t.Helper()
	for i, q := range []string{
		`SELECT COUNT(*) FROM reservations WHERE slot_id = ?`,
		`SELECT COUNT(*) FROM reservations WHERE slot_id = ? AND status = 'active'`,
		`SELECT COUNT(*) FROM reservation_histories h JOIN reservations r ON r.id = h.reservation_id WHERE r.slot_id = ?`,
		`SELECT COUNT(*) FROM notification_outbox o JOIN reservations r ON r.id = o.reservation_id WHERE r.slot_id = ?`,
	} {
		if err := e.db.QueryRow(q, slotID).Scan(&got[i]); err != nil {
			t.Fatal(err)
		}
	}
	return got
}

type apiResponse struct {
	status      int
	contentType string
	body        map[string]any
	err         error
}

func apiPost(url, token string) apiResponse {
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		return apiResponse{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return apiResponse{err: err}
	}
	defer res.Body.Close()
	r := apiResponse{status: res.StatusCode, contentType: res.Header.Get("Content-Type")}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return apiResponse{err: err}
	}
	_ = json.Unmarshal(b, &r.body)
	return r
}

func wantUnavailable(t *testing.T, what string, r apiResponse) {
	t.Helper()
	if r.err != nil {
		t.Errorf("%s: 応答が届かない: %v", what, r.err)
		return
	}
	if r.status != http.StatusServiceUnavailable || r.contentType != "application/problem+json" || r.body["status"] != float64(http.StatusServiceUnavailable) {
		t.Errorf("%s: status=%d Content-Type=%q body=%v, want 503 の Problem Details", what, r.status, r.contentType, r.body)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startRun は、製品の run() をそのまま動かし、待ち受けた宛先の URL を返す。
func startRun(t *testing.T, e *apiEnv, logs *lockedBuffer) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, e.getenv, slog.New(slog.NewJSONHandler(logs, nil))) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	addr := ""
	waitFor(t, "待ち受けの開始", 10*time.Second, func() bool {
		for _, line := range strings.Split(logs.String(), "\n") {
			var m map[string]any
			if json.Unmarshal([]byte(line), &m) == nil && m["msg"] == "サーバーを起動した" {
				addr, _ = m["addr"].(string)
			}
		}
		return addr != ""
	})
	return "http://" + addr
}

// 枠の行が握られ続ける時、予約と本人の取消には、行のロックの時間切れの 503 が届き、放した後も DB は変わらない。
func TestLockWaitIntegration(t *testing.T) {
	e := newAPIEnv(t)
	logs := &lockedBuffer{}
	base := startRun(t, e, logs)
	slot := e.publishedSlot(t)
	reserveURL := base + "/slots/" + slot.PublicID + "/reservations"
	canceller := e.token(t, "it-canceller")
	made := apiPost(reserveURL, canceller)
	if made.err != nil || made.status != http.StatusCreated {
		t.Fatalf("取り消す予約を作れない: %+v", made)
	}
	before := e.rows(t, slot.ID)
	id, _ := made.body["id"].(string)

	release := e.holdSlot(t, slot.ID)
	reserved, cancelled := make(chan apiResponse, 1), make(chan apiResponse, 1)
	reserver := e.token(t, "it-reserver")
	go func() { reserved <- apiPost(reserveURL, reserver) }()
	go func() { cancelled <- apiPost(base+"/reservations/"+id+"/cancel", canceller) }()
	waitFor(t, "予約と取消が枠の行を待つ事", 10*time.Second, func() bool { return e.lockWaiters(t) == 2 })

	// 応答が来るまで握る。来なければ 25 秒で放し、応答を書く期限(30 秒)の前に結果を受け取る。
	giveUp := time.AfterFunc(25*time.Second, release)
	defer giveUp.Stop()
	wantUnavailable(t, "予約", <-reserved)
	wantUnavailable(t, "取消", <-cancelled)
	release()

	waitFor(t, "ロックの待ちが無くなる事", 30*time.Second, func() bool { return e.lockWaiters(t) == 0 })
	if after := e.rows(t, slot.ID); after != before {
		t.Errorf("DB が変わった(予約・有効・履歴・通知待ち): 前 %v 後 %v", before, after)
	}
	// 503 の元が、要求の期限でなく行のロックの時間切れ(接続の設定)である事。
	if n := strings.Count(logs.String(), "ロックの待ちの時間切れかデッドロック"); n != 2 {
		t.Errorf("ロックの待ちの時間切れのログが %d 行(want 2): %s", n, logs.String())
	}
}
