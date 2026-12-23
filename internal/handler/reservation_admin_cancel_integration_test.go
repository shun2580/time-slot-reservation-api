package handler_test

// 代理取消の通し試験: Router + 偽の認証 + ReservationHandler + ReservationService + 実の repository + 実 MySQL(testcontainers)。
// コンテナは 1 つだけ立て、場面ごとに repotest.Reset で表を空にする。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/handler"
	"github.com/shun2580/time-slot-reservation-api/internal/middleware"
	"github.com/shun2580/time-slot-reservation-api/internal/repository"
	"github.com/shun2580/time-slot-reservation-api/internal/repository/repotest"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// notificationFails は、通知待ちの行を本物で書いた後に失敗を返す TxRunner。書いた行も残らないことを見る。
type notificationFails struct{ inner usecase.TxRunner }

func (n notificationFails) WithinTx(ctx context.Context, fn func(context.Context, usecase.Tx) error) error {
	return n.inner.WithinTx(ctx, func(ctx context.Context, tx usecase.Tx) error { return fn(ctx, notifyFailingTx{tx}) })
}

type notifyFailingTx struct{ usecase.Tx }

func (f notifyFailingTx) Reservations() usecase.ReservationTx {
	return notifyFailingReservations{f.Tx.Reservations()}
}

type notifyFailingReservations struct{ usecase.ReservationTx }

var errNotify = errors.New("通知待ちの書き込みの失敗")

func (f notifyFailingReservations) AddCancelNotification(ctx context.Context, s usecase.LockedSlot, reservationID int64, at time.Time) error {
	if err := f.ReservationTx.AddCancelNotification(ctx, s, reservationID, at); err != nil {
		return err
	}
	return errNotify
}

func TestReservationAdminCancelIntegration(t *testing.T) {
	db := repotest.StartMySQL(t) // Docker が使えぬときは t.Fatal(Skip しない)
	now := time.Date(2026, 11, 1, 9, 0, 0, 0, entity.JST)
	clock := &rsvIntegClock{t: now}
	users := map[string]int64{}

	svc := usecase.NewReservationService(repository.NewTxManager(db), clock, entity.NewPublicID)
	r := handler.NewRouter()
	r.SetAuth(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			sub, role := req.Header.Get("X-Test-Sub"), req.Header.Get("X-Test-Role")
			id, known := users[sub]
			if !known || (role != "admin" && role != "user") {
				handler.WriteStatusProblem(w, req, http.StatusUnauthorized, "")
				return
			}
			p := middleware.Principal{Sub: sub, UserID: id, IsAdmin: role == "admin"}
			next.ServeHTTP(w, req.WithContext(middleware.ContextWithPrincipal(req.Context(), p)))
		})
	})
	handler.RegisterReservationRoutes(r, handler.NewReservationHandler(svc))
	h, err := r.Handler()
	if err != nil {
		t.Fatal(err)
	}

	slots := repository.NewSlotRepository(db)
	start := time.Date(2026, 11, 10, 10, 0, 0, 0, entity.JST)
	// scene は表を空にし、利用者を作り直して、定員 2 の公開の枠に alice の予約を 1 件入れ、枠と予約の id を返す。
	scene := func(t *testing.T) (entity.Slot, string) {
		t.Helper()
		repotest.Reset(t, db)
		clock.t = now
		users = map[string]int64{}
		for _, sub := range []string{"alice", "bob", "root"} {
			res, err := db.Exec(`INSERT INTO users (keycloak_sub, created_at, updated_at) VALUES (?, NOW(), NOW())`, sub)
			if err != nil {
				t.Fatal(err)
			}
			users[sub], _ = res.LastInsertId()
		}
		s, err := slots.Insert(context.Background(), entity.Slot{PublicID: entity.NewPublicID(), Title: "朝の枠", Capacity: 2,
			StartAt: start, EndAt: start.Add(time.Hour), ReservationDeadlineAt: start.Add(-16 * time.Hour), Status: entity.SlotPublished, CreatedAt: now, UpdatedAt: now})
		if err != nil {
			t.Fatal(err)
		}
		v, err := svc.Reserve(context.Background(), usecase.Actor{UserID: users["alice"], Sub: "alice"}, s.PublicID)
		if err != nil {
			t.Fatal(err)
		}
		return s, v.Reservation.PublicID
	}
	post := func(path, sub, role string) (*httptest.ResponseRecorder, map[string]any) {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("X-Test-Sub", sub)
		req.Header.Set("X-Test-Role", role)
		h.ServeHTTP(rr, req)
		var body map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &body)
		return rr, body
	}
	cancel := func(reservationID, sub, role string) (*httptest.ResponseRecorder, map[string]any) {
		return post("/reservations/"+reservationID+"/cancel", sub, role)
	}
	wantProblem := func(t *testing.T, rr *httptest.ResponseRecorder, body map[string]any, status int, typ string) {
		t.Helper()
		if rr.Code != status || body["type"] != typ || rr.Header().Get("Content-Type") != "application/problem+json" {
			t.Fatalf("status=%d type=%v body=%s, want %d %s", rr.Code, body["type"], rr.Body.String(), status, typ)
		}
	}
	// unchanged は、予約の状態・枠の履歴の行の数・残席・通知待ちの行の数を DB から読んで照らす。
	unchanged := func(t *testing.T, s entity.Slot, id, wantStatus string, wantHistories, wantRemaining, wantNotifications int) {
		t.Helper()
		var status string
		if err := db.QueryRow(`SELECT status FROM reservations WHERE public_id = ?`, id).Scan(&status); err != nil {
			t.Fatal(err)
		}
		var histories, notifications int
		if err := db.QueryRow(`SELECT COUNT(*) FROM reservation_histories h JOIN reservations r ON r.id = h.reservation_id WHERE r.slot_id = ?`, s.ID).Scan(&histories); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM notification_outbox`).Scan(&notifications); err != nil {
			t.Fatal(err)
		}
		got, err := slots.GetWithRemaining(context.Background(), s.PublicID)
		if err != nil {
			t.Fatal(err)
		}
		if status != wantStatus || histories != wantHistories || got.Remaining != wantRemaining || notifications != wantNotifications {
			t.Fatalf("状態 %s・履歴 %d・残席 %d・通知待ち %d, want %s・%d・%d・%d", status, histories, got.Remaining, notifications, wantStatus, wantHistories, wantRemaining, wantNotifications)
		}
	}

	t.Run("管理者の取消は 204。代理取消になり、残席が戻り、履歴と通知待ちが 1 行ずつ増え、送信の確保がその行を取る", func(t *testing.T) {
		s, id := scene(t)
		unchanged(t, s, id, "active", 1, 1, 0)
		cancelledAt := now.Add(2 * time.Hour)
		clock.t = cancelledAt
		rr, _ := cancel(id, "root", "admin")
		if rr.Code != http.StatusNoContent || rr.Body.Len() != 0 {
			t.Fatalf("status=%d body=%q, want 204", rr.Code, rr.Body.String())
		}
		unchanged(t, s, id, "cancelled_by_admin", 2, 2, 1)

		var reservationID, userID int64
		var createdAt, updatedAt time.Time
		if err := db.QueryRow(`SELECT id, user_id, created_at, updated_at FROM reservations WHERE public_id = ?`, id).Scan(&reservationID, &userID, &createdAt, &updatedAt); err != nil {
			t.Fatal(err)
		}
		if userID != users["alice"] || !createdAt.Equal(now) || !updatedAt.Equal(cancelledAt) {
			t.Fatalf("予約の行: user_id=%d created_at=%s updated_at=%s", userID, createdAt, updatedAt)
		}
		var from, to string
		var actor int64
		var occurred time.Time
		if err := db.QueryRow(`SELECT from_status, to_status, actor_user_id, occurred_at FROM reservation_histories ORDER BY id DESC LIMIT 1`).Scan(&from, &to, &actor, &occurred); err != nil {
			t.Fatal(err)
		}
		if from != "active" || to != "cancelled_by_admin" || actor != users["root"] || !occurred.Equal(cancelledAt) {
			t.Fatalf("履歴 %s→%s actor=%d at=%s, want active→cancelled_by_admin actor=%d", from, to, actor, occurred, users["root"])
		}
		var kind, status string
		var recipient, target int64
		var attempts int
		var next, created, updated time.Time
		var locked sql.NullTime
		var lastError sql.NullString
		if err := db.QueryRow(`SELECT kind, recipient_user_id, reservation_id, status, attempt_count, next_attempt_at, locked_at, last_error_kind, created_at, updated_at FROM notification_outbox`).
			Scan(&kind, &recipient, &target, &status, &attempts, &next, &locked, &lastError, &created, &updated); err != nil {
			t.Fatal(err)
		}
		if kind != "cancelled_by_admin" || recipient != users["alice"] || target != reservationID || status != "pending" || attempts != 0 ||
			!next.Equal(cancelledAt) || locked.Valid || lastError.Valid || !created.Equal(cancelledAt) || !updated.Equal(cancelledAt) {
			t.Fatalf("通知待ち: kind=%s 宛先=%d 予約=%d status=%s 試行=%d next=%s locked=%v error=%v created=%s updated=%s",
				kind, recipient, target, status, attempts, next, locked, lastError, created, updated)
		}

		claim, ok, err := repository.NewNotificationRepository(db).Claim(context.Background(), cancelledAt, usecase.NotificationCursor{})
		if err != nil || !ok {
			t.Fatalf("送信の確保が取れない: ok=%v err=%v", ok, err)
		}
		if claim.Notification.Kind != entity.NotificationCancelledByAdmin || claim.Notification.ReservationID != reservationID ||
			claim.Source.RecipientSub != "alice" || claim.Source.SlotTitle != "朝の枠" || !claim.Source.StartAt.Equal(start) || !claim.Source.EndAt.Equal(start.Add(time.Hour)) {
			t.Fatalf("確保した内容 = %+v", claim)
		}
	})

	t.Run("代理取消された利用者の再予約は 422、取り消し済みの予約への代理取消も 422。どれも何も書かない", func(t *testing.T) {
		s, id := scene(t)
		if rr, _ := cancel(id, "root", "admin"); rr.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rr.Code)
		}
		rr, body := post("/slots/"+s.PublicID+"/reservations", "alice", "user")
		wantProblem(t, rr, body, http.StatusUnprocessableEntity, "/problems/rebooking-not-allowed")
		rr, body = cancel(id, "root", "admin")
		wantProblem(t, rr, body, http.StatusUnprocessableEntity, "/problems/invalid-state-transition")
		rr, body = cancel(id, "alice", "user")
		wantProblem(t, rr, body, http.StatusUnprocessableEntity, "/problems/invalid-state-transition")
		unchanged(t, s, id, "cancelled_by_admin", 2, 2, 1)

		s, id = scene(t)
		if rr, _ := cancel(id, "alice", "user"); rr.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rr.Code)
		}
		rr, body = cancel(id, "root", "admin")
		wantProblem(t, rr, body, http.StatusUnprocessableEntity, "/problems/invalid-state-transition")
		unchanged(t, s, id, "cancelled_by_user", 2, 2, 0)
	})

	t.Run("本人取消の期限を過ぎた後と開始の後でも、代理取消は 204", func(t *testing.T) {
		for _, at := range []time.Time{start.Add(-24 * time.Hour), start.Add(-time.Minute), start.Add(2 * time.Hour)} {
			s, id := scene(t)
			clock.t = at
			rr, body := cancel(id, "alice", "user")
			wantProblem(t, rr, body, http.StatusUnprocessableEntity, "/problems/cancellation-deadline-passed")
			if rr, _ := cancel(id, "root", "admin"); rr.Code != http.StatusNoContent {
				t.Fatalf("%s: status = %d, want 204", at, rr.Code)
			}
			unchanged(t, s, id, "cancelled_by_admin", 2, 2, 1)
		}
	})

	t.Run("分けるのはロールだけ: 利用者は他人の予約が 404、管理者は無い予約が 404 で自分の予約は代理取消", func(t *testing.T) {
		s, id := scene(t)
		rr, body := cancel(id, "bob", "user")
		wantProblem(t, rr, body, http.StatusNotFound, "about:blank")
		for _, missing := range []string{"00000000-0000-4000-8000-000000000000", "not-a-uuid"} {
			rr, body = cancel(missing, "root", "admin")
			wantProblem(t, rr, body, http.StatusNotFound, "about:blank")
		}
		unchanged(t, s, id, "active", 1, 1, 0)
		// 予約した後で管理者のロールを得た人が、自分の予約の id を呼んだ場面。
		if rr, _ := cancel(id, "alice", "admin"); rr.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rr.Code)
		}
		unchanged(t, s, id, "cancelled_by_admin", 2, 2, 1)
	})

	t.Run("通知待ちの書き込みが失敗すると、代理取消も履歴も通知待ちも残らない", func(t *testing.T) {
		s, id := scene(t)
		failing := usecase.NewReservationService(notificationFails{repository.NewTxManager(db)}, clock, entity.NewPublicID)
		err := failing.Cancel(context.Background(), usecase.Actor{UserID: users["root"], Sub: "root", IsAdmin: true}, id)
		if !errors.Is(err, errNotify) {
			t.Fatalf("err = %v, want 通知待ちの書き込みの失敗", err)
		}
		unchanged(t, s, id, "active", 1, 1, 0)
	})
}
