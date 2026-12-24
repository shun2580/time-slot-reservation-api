package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/config"
	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/handler"
	"github.com/shun2580/time-slot-reservation-api/internal/middleware"
	"github.com/shun2580/time-slot-reservation-api/internal/repository"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// shortDeadline は、この試験の要求の期限。期限は応答の前の処理(利用者の用意など)も含むので、遅い機械で目当ての
// 待ちに着く前に切れないように余りを持たせる。行のロックの待ちの上限(15 秒)よりは十分に短くする。
const shortDeadline = 5 * time.Second

// timedResponse は、応答と、要求を送ってから応答を受けるまでの時間。
type timedResponse struct {
	apiResponse
	took time.Duration
}

func (r timedResponse) String() string {
	return fmt.Sprintf("status=%d body=%v err=%v 送ってから %v", r.status, r.body, r.err, r.took)
}

func timedPost(url, token string) timedResponse {
	start := time.Now()
	r := apiPost(url, token)
	return timedResponse{apiResponse: r, took: time.Since(start)}
}

// startShortDeadline は、製品と同じ部品で組み立てた API を、要求の期限だけ shortDeadline に縮めて立てる。
// wrap が nil でなければ、予約の取引の実行をそれで包む。返る *sql.DB は、その API が使う接続の池。
func startShortDeadline(t *testing.T, e *apiEnv, logs *lockedBuffer, wrap func(usecase.TxRunner) usecase.TxRunner) (string, *sql.DB) {
	t.Helper()
	cfg, err := config.Load(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("mysql", cfg.DBDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	auth := middleware.NewAuth(middleware.AuthConfig{Issuer: cfg.KeycloakIssuer, JWKSURL: cfg.KeycloakJWKSURL, Audience: cfg.JWTAudience},
		loggingProvisioner{next: usecase.NewUserService(repository.NewUserRepository(db, nil))}, handler.WriteStatusProblem, logger)
	var tx usecase.TxRunner = repository.NewTxManager(db)
	if wrap != nil {
		tx = wrap(tx)
	}
	routes, err := buildRoutes(routeDeps{
		slots:              usecase.NewSlotService(repository.NewSlotRepository(db), repository.NewTxManager(db), usecase.SystemClock{}, entity.NewPublicID),
		reservations:       usecase.NewReservationService(tx, usecase.SystemClock{}, entity.NewPublicID),
		reservationQueries: usecase.NewReservationQueryService(repository.NewReservationReader(db)),
		auth:               auth.Middleware,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(buildHandler(middleware.Deadline(shortDeadline)(routes), logger))
	t.Cleanup(srv.Close)
	return srv.URL, db
}

// lateCommit は、取引の中の処理が全て済んだ後、rolledBack が返るまで待ってから確定へ進ませる。
type lateCommit struct {
	inner      usecase.TxRunner
	rolledBack func(ctx context.Context)
}

func (l lateCommit) WithinTx(ctx context.Context, fn func(context.Context, usecase.Tx) error) error {
	return l.inner.WithinTx(ctx, func(ctx context.Context, tx usecase.Tx) error {
		if err := fn(ctx, tx); err != nil {
			return err
		}
		l.rolledBack(ctx)
		return nil
	})
}

// 要求の期限が、接続の空きの待ちと行のロックの待ちを打ち切り、確定の直前に切れた時も、503 を返して行を残さない。
func TestRequestDeadlineIntegration(t *testing.T) {
	e := newAPIEnv(t)
	token := e.token(t, "it-deadline")

	t.Run("接続の空きを待つ間に期限が切れる", func(t *testing.T) {
		logs := &lockedBuffer{}
		base, db := startShortDeadline(t, e, logs, nil)
		slot := e.publishedSlot(t)
		db.SetMaxOpenConns(1)
		only, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer only.Close()

		got := timedPost(base+"/slots/"+slot.PublicID+"/reservations", token)
		t.Logf("予約の応答: %v", got)
		wantUnavailable(t, "予約", got.apiResponse)
		if n := db.Stats().WaitCount; n == 0 {
			t.Error("接続の空きを待っていない")
		}
		if err := only.Close(); err != nil {
			t.Fatal(err)
		}
		if after := e.rows(t, slot.ID); after != [4]int{} {
			t.Errorf("行が残った(予約・有効・履歴・通知待ち): %v", after)
		}
	})

	t.Run("行のロックを待つ間に期限が切れる", func(t *testing.T) {
		logs := &lockedBuffer{}
		base, _ := startShortDeadline(t, e, logs, nil)
		slot := e.publishedSlot(t)
		release := e.holdSlot(t, slot.ID)

		done := make(chan timedResponse, 1)
		go func() { done <- timedPost(base+"/slots/"+slot.PublicID+"/reservations", token) }()
		// 待ちが現れる前に要求が終わった時は、その応答を出して止める。
		var early *timedResponse
		waitFor(t, "予約が枠の行を待つ事", 10*time.Second, func() bool {
			if e.lockWaiters(t) == 1 {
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
			t.Fatalf("予約が枠の行を待つ前に要求が終わった: %v", *early)
		}
		got := <-done
		t.Logf("予約の応答: %v", got)
		wantUnavailable(t, "予約", got.apiResponse)
		release()

		waitFor(t, "ロックの待ちが無くなる事", 30*time.Second, func() bool { return e.lockWaiters(t) == 0 })
		if after := e.rows(t, slot.ID); after != [4]int{} {
			t.Errorf("行が残った(予約・有効・履歴・通知待ち): %v", after)
		}
		if !strings.Contains(logs.String(), "要求の期限切れ") {
			t.Errorf("要求の期限切れのログが無い: %s", logs.String())
		}
	})

	t.Run("確定の直前に期限が切れる", func(t *testing.T) {
		logs := &lockedBuffer{}
		slot := e.publishedSlot(t)
		var rolledBack atomic.Bool
		base, _ := startShortDeadline(t, e, logs, func(inner usecase.TxRunner) usecase.TxRunner {
			return lateCommit{inner: inner, rolledBack: func(ctx context.Context) {
				<-ctx.Done()
				// 期限が切れると database/sql が取引を戻す。戻し終えれば、枠の行のロックが取れる。
				// ここは server の goroutine なので、t.Fatal は呼ばない(戻せたかは応答の後に確かめる)。
				for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
					var id int64
					if e.db.QueryRow(`SELECT id FROM slots WHERE id = ? FOR UPDATE NOWAIT`, slot.ID).Scan(&id) == nil {
						rolledBack.Store(true)
						return
					}
				}
			}}
		})

		got := timedPost(base+"/slots/"+slot.PublicID+"/reservations", token)
		t.Logf("予約の応答: %v", got)
		wantUnavailable(t, "予約", got.apiResponse)
		if !rolledBack.Load() {
			t.Error("確定の前に取引が戻されていない")
		}
		if after := e.rows(t, slot.ID); after != [4]int{} {
			t.Errorf("行が残った(予約・有効・履歴・通知待ち): %v", after)
		}
	})
}
