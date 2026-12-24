package main

// 枠の作成の INSERT がロックで失敗した時と、待つ間に要求の期限が切れた時の応答と DB を、製品と同じ組み立て
// (buildRoutes・buildHandler・本物の Auth と repository)で、本物の MySQL を相手に確かめる。
// DB・JWKS・鍵は、同じ package の newAPIEnv を使う。

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/shun2580/time-slot-reservation-api/internal/config"
	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/handler"
	"github.com/shun2580/time-slot-reservation-api/internal/middleware"
	"github.com/shun2580/time-slot-reservation-api/internal/repository"
	"github.com/shun2580/time-slot-reservation-api/internal/repository/repotest"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// adminToken は、管理者のロールを持つ利用者の token を、e の鍵で作る。
func (e *apiEnv) adminToken(t *testing.T) string {
	t.Helper()
	tk := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": itIssuer, "aud": itAudience, "sub": "it-slot-admin", "exp": time.Now().Add(10 * time.Minute).Unix(),
		"realm_access": map[string]any{"roles": []string{"admin"}},
	})
	tk.Header["kid"] = itKID
	s, err := tk.SignedString(e.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// poolWithLockWait は、行のロックの待ちの上限だけを seconds 秒にした接続の池を開く。
func poolWithLockWait(t *testing.T, dsn, seconds string) *sql.DB {
	t.Helper()
	const product = "innodb_lock_wait_timeout=15"
	if !strings.Contains(dsn, product) {
		t.Fatalf("DSN に %s が無い", product)
	}
	db, err := sql.Open("mysql", strings.Replace(dsn, product, "innodb_lock_wait_timeout="+seconds, 1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var got string
	if err := db.QueryRow(`SELECT @@SESSION.innodb_lock_wait_timeout`).Scan(&got); err != nil || got != seconds {
		t.Fatalf("待ちの上限 = %q, err = %v, want %s", got, err, seconds)
	}
	return db
}

// holdSlotsIndex は、別の接続の取引(REPEATABLE READ)で query を FOR UPDATE で打ち、握ったままの取引を返す。
func (e *apiEnv) holdSlotsIndex(t *testing.T, tx *sql.Tx, query string, args ...any) {
	t.Helper()
	rows, err := tx.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// slotInserts は、この database で slots への INSERT を打ったまま返っていない接続の数を返す。
func (e *apiEnv) slotInserts(t *testing.T) (n int) {
	t.Helper()
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM information_schema.processlist
WHERE ID <> CONNECTION_ID() AND DB = DATABASE() AND INFO LIKE 'INSERT INTO slots%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSlotCreateLockFailure(t *testing.T) {
	e := newAPIEnv(t) // Docker が使えぬときは t.Fatal(Skip しない)
	cfg, err := config.Load(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	admin := e.adminToken(t)

	const title = "it-new-slot"
	const body = `{"title":"it-new-slot","capacity":1,"startAt":"2030-01-02T10:00:00+09:00","endAt":"2030-01-02T11:00:00+09:00","reservationDeadlineAt":"2030-01-02T09:00:00+09:00"}`

	type result struct {
		rr   *httptest.ResponseRecorder
		logs string
		took time.Duration // 要求を送ってから応答が返るまで
	}
	// create は、pool を使う組み立てに POST /slots を 1 回送る。
	create := func(t *testing.T, ctx context.Context, pool *sql.DB, newID func() string) result {
		t.Helper()
		logger, buf := testLogger()
		auth := middleware.NewAuth(middleware.AuthConfig{Issuer: cfg.KeycloakIssuer, JWKSURL: cfg.KeycloakJWKSURL, Audience: cfg.JWTAudience},
			loggingProvisioner{next: usecase.NewUserService(repository.NewUserRepository(pool, nil))}, handler.WriteStatusProblem, logger)
		slotSvc := usecase.NewSlotService(repository.NewSlotRepository(pool), repository.NewTxManager(pool), usecase.SystemClock{}, newID)
		routes, err := buildRoutes(routeDeps{slots: slotSvc, auth: auth.Middleware})
		if err != nil {
			t.Error(err)
			return result{rr: httptest.NewRecorder()}
		}
		req := httptest.NewRequest(http.MethodPost, "/slots", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+admin)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		h := buildHandler(routes, logger)
		start := time.Now()
		h.ServeHTTP(rr, req)
		return result{rr: rr, logs: buf.String(), took: time.Since(start)}
	}
	check := func(t *testing.T, r result, status int, logged string) {
		t.Helper()
		t.Logf("作成の応答: status=%d, 送ってから %v", r.rr.Code, r.took)
		var p map[string]any
		if err := json.Unmarshal(r.rr.Body.Bytes(), &p); err != nil || r.rr.Code != status || p["status"] != float64(status) ||
			r.rr.Header().Get("Content-Type") != "application/problem+json" {
			t.Errorf("status = %d, body = %s, want %d の Problem Details", r.rr.Code, r.rr.Body.String(), status)
		}
		if !strings.Contains(r.logs, logged) {
			t.Errorf("ログに %q が無い: %s", logged, r.logs)
		}
	}
	wantNoSlot := func(t *testing.T) {
		t.Helper()
		var n int
		if err := e.db.QueryRow(`SELECT COUNT(*) FROM slots WHERE title = ?`, title).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("失敗を返した作成の枠の行が %d 件残っている", n)
		}
	}
	// holder は、空の slots の状態の索引を握るための取引を開く。
	holder := func(t *testing.T) *sql.Tx {
		t.Helper()
		repotest.Reset(t, e.db)
		tx, err := e.db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		return tx
	}
	const lockDrafts = `SELECT id FROM slots FORCE INDEX (idx_slots_status_start_at) WHERE status = 'draft' FOR UPDATE`
	const lockedLog = "ロックの待ちの時間切れかデッドロック"

	t.Run("ロックの待ちが時間切れなら 503 で行は残らない", func(t *testing.T) {
		tx := holder(t)
		e.holdSlotsIndex(t, tx, lockDrafts)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		check(t, create(t, ctx, poolWithLockWait(t, cfg.DBDSN, "1"), entity.NewPublicID), http.StatusServiceUnavailable, lockedLog)
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		wantNoSlot(t)
	})

	t.Run("デッドロックで作成の側が失敗させられたら 503 で行は残らない", func(t *testing.T) {
		tx := holder(t)
		// 握る側の取引を、書いた行を多くして重くする(データベースは軽い方の作成の側を失敗させる)。
		var last int64
		at := time.Date(2030, 1, 1, 10, 0, 0, 0, entity.JST)
		for range 50 {
			res, err := tx.Exec(`INSERT INTO slots (public_id, title, capacity, start_at, end_at, reservation_deadline_at, status, created_at, updated_at)
VALUES (?, 'it-holder', 1, ?, ?, ?, 'published', ?, ?)`, entity.NewPublicID(), at, at.Add(time.Hour), at, at, at)
			if err != nil {
				t.Fatal(err)
			}
			if last, err = res.LastInsertId(); err != nil {
				t.Fatal(err)
			}
		}
		e.holdSlotsIndex(t, tx, lockDrafts)

		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		pool := poolWithLockWait(t, cfg.DBDSN, "15")
		done := make(chan result, 1)
		go func() { done <- create(t, ctx, pool, entity.NewPublicID) }()
		waitFor(t, "作成が索引の隙間を待つ事", 10*time.Second, func() bool { return e.slotInserts(t) == 1 })
		// 作成の側が入れた主キーの行を取りに行くと、互いに待つ形になる。
		e.holdSlotsIndex(t, tx, `SELECT id FROM slots FORCE INDEX (PRIMARY) WHERE id > ? FOR UPDATE`, last)
		check(t, <-done, http.StatusServiceUnavailable, lockedLog)
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		wantNoSlot(t)
	})

	t.Run("待つ間に要求の期限が切れたら 503 で、放した後も行は残らない", func(t *testing.T) {
		tx := holder(t)
		e.holdSlotsIndex(t, tx, lockDrafts)
		pool := poolWithLockWait(t, cfg.DBDSN, "15")
		// 要求の期限を短くする。行のロックの待ちの上限(15 秒)より先に切れる。期限は応答の前の処理(利用者の用意
		// など)も含むので、遅い機械で作成の文に着く前に切れないように余りを持たせる。
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done := make(chan result, 1)
		go func() { done <- create(t, ctx, pool, entity.NewPublicID) }()
		// 待ちが現れる前に要求が終わった時は、その応答を出して止める。
		var early *result
		waitFor(t, "作成が索引の隙間を待つ事", 10*time.Second, func() bool {
			if e.slotInserts(t) == 1 {
				return true
			}
			select {
			case r := <-done:
				early = &r
				return true
			default:
				return false
			}
		})
		if early != nil {
			t.Fatalf("作成の文が待つ前に要求が終わった: status=%d body=%s 送ってから %v ログ: %s",
				early.rr.Code, early.rr.Body.String(), early.took, early.logs)
		}
		check(t, <-done, http.StatusServiceUnavailable, "要求の期限切れ")
		// 応答の後も、データベースの側の INSERT は待ち続けている。放して終わらせてから、行を数える。
		if n := e.slotInserts(t); n != 1 {
			t.Fatalf("放す前の待っている作成 = %d, want 1", n)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "作成の文が終わる事", 10*time.Second, func() bool { return e.slotInserts(t) == 0 })
		wantNoSlot(t)
	})

	t.Run("ロックでない失敗は 500 のまま", func(t *testing.T) {
		repotest.Reset(t, e.db)
		pool := poolWithLockWait(t, cfg.DBDSN, "15")
		fixed := func() string { return "00000000-0000-4000-8000-000000000001" } // 2 回目は公開の ID が重なる
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if r := create(t, ctx, pool, fixed); r.rr.Code != http.StatusCreated {
			t.Fatalf("1 回目の作成 = %d %s", r.rr.Code, r.rr.Body.String())
		}
		check(t, create(t, ctx, pool, fixed), http.StatusInternalServerError, "Error 1062")
		var n int
		if err := e.db.QueryRow(`SELECT COUNT(*) FROM slots`).Scan(&n); err != nil || n != 1 {
			t.Errorf("枠の行 = %d 件, err = %v, want 1", n, err)
		}
	})
}
