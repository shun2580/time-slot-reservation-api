package handler_test

// 取消の入口の通し試験: Router + 偽の認証 + ReservationHandler + ReservationService + 実の repository + 実 MySQL(testcontainers)。
// コンテナは 1 つだけ立て、場面ごとに repotest.Reset で表を空にする。

import (
	"context"
	"database/sql"
	"encoding/json"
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

func TestReservationCancelIntegration(t *testing.T) {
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
	scene := func(t *testing.T) {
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
	}
	start := time.Date(2026, 11, 10, 10, 0, 0, 0, entity.JST)
	// reserved は、定員 2 の公開の枠を作り、alice の予約を usecase で 1 件入れて、枠と予約の id を返す。
	reserved := func(t *testing.T) (entity.Slot, string) {
		t.Helper()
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
	cancel := func(reservationID, sub, role string) (*httptest.ResponseRecorder, map[string]any) {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/reservations/"+reservationID+"/cancel", nil)
		req.Header.Set("X-Test-Sub", sub)
		req.Header.Set("X-Test-Role", role)
		h.ServeHTTP(rr, req)
		var body map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &body)
		return rr, body
	}
	wantProblem := func(t *testing.T, rr *httptest.ResponseRecorder, body map[string]any, status int, typ string) {
		t.Helper()
		if rr.Code != status || body["type"] != typ || rr.Header().Get("Content-Type") != "application/problem+json" {
			t.Fatalf("status=%d type=%v body=%s, want %d %s", rr.Code, body["type"], rr.Body.String(), status, typ)
		}
	}
	// state は、予約の行の状態と slot_id と、枠の履歴の行の数と、残席(DB を数える repository の値)を読む。
	state := func(t *testing.T, s entity.Slot, reservationID string) (status string, slotID int64, histories, remaining int) {
		t.Helper()
		if err := db.QueryRow(`SELECT status, slot_id FROM reservations WHERE public_id = ?`, reservationID).Scan(&status, &slotID); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM reservation_histories h JOIN reservations r ON r.id = h.reservation_id WHERE r.slot_id = ?`, s.ID).Scan(&histories); err != nil {
			t.Fatal(err)
		}
		got, err := slots.GetWithRemaining(context.Background(), s.PublicID)
		if err != nil {
			t.Fatal(err)
		}
		return status, slotID, histories, got.Remaining
	}
	// stamps は、予約の行の created_at・updated_at・user_id を DB から読む。
	stamps := func(t *testing.T, reservationID string) (createdAt, updatedAt time.Time, userID int64) {
		t.Helper()
		if err := db.QueryRow(`SELECT created_at, updated_at, user_id FROM reservations WHERE public_id = ?`, reservationID).Scan(&createdAt, &updatedAt, &userID); err != nil {
			t.Fatal(err)
		}
		return createdAt, updatedAt, userID
	}
	unchanged := func(t *testing.T, s entity.Slot, id, wantStatus string, wantHistories, wantRemaining int) {
		t.Helper()
		status, slotID, histories, remaining := state(t, s, id)
		if status != wantStatus || slotID != s.ID || histories != wantHistories || remaining != wantRemaining {
			t.Fatalf("状態 %s・slot_id %d・履歴 %d・残席 %d, want %s・%d・%d・%d", status, slotID, histories, remaining, wantStatus, s.ID, wantHistories, wantRemaining)
		}
	}

	t.Run("本人の取消は 204。状態が本人取消になり、残席が 1 つ戻り、履歴が 1 行増える。2 度目は 422", func(t *testing.T) {
		scene(t)
		s, id := reserved(t)
		unchanged(t, s, id, "active", 1, 1)
		createdBefore, updatedBefore, userBefore := stamps(t, id)
		if !createdBefore.Equal(now) || !updatedBefore.Equal(now) || userBefore != users["alice"] {
			t.Fatalf("取消の前: created_at=%s updated_at=%s user_id=%d, want %s・%s・%d", createdBefore, updatedBefore, userBefore, now, now, users["alice"])
		}
		cancelledAt := now.Add(2 * time.Hour) // 予約の時刻と違う時刻に取り消し、created_at と updated_at の書きを見分ける
		clock.t = cancelledAt
		rr, _ := cancel(id, "alice", "user")
		if rr.Code != http.StatusNoContent || rr.Body.Len() != 0 {
			t.Fatalf("status=%d body=%q, want 204", rr.Code, rr.Body.String())
		}
		unchanged(t, s, id, "cancelled_by_user", 2, 2)
		createdAfter, updatedAfter, userAfter := stamps(t, id)
		if !createdAfter.Equal(createdBefore) || !updatedAfter.Equal(cancelledAt) || userAfter != userBefore {
			t.Fatalf("取消の後: created_at=%s updated_at=%s user_id=%d, want %s・%s・%d", createdAfter, updatedAfter, userAfter, createdBefore, cancelledAt, userBefore)
		}
		var from, to string
		var actor int64
		if err := db.QueryRow(`SELECT h.from_status, h.to_status, h.actor_user_id FROM reservation_histories h JOIN reservations r ON r.id = h.reservation_id WHERE r.public_id = ? ORDER BY h.id DESC LIMIT 1`, id).Scan(&from, &to, &actor); err != nil {
			t.Fatal(err)
		}
		if from != "active" || to != "cancelled_by_user" || actor != users["alice"] {
			t.Fatalf("履歴 %s→%s actor=%d, want active→cancelled_by_user actor=%d", from, to, actor, users["alice"])
		}
		rr, body := cancel(id, "alice", "user")
		wantProblem(t, rr, body, http.StatusUnprocessableEntity, "/problems/invalid-state-transition")
		unchanged(t, s, id, "cancelled_by_user", 2, 2)

		// 取り消した後の再予約は、同じ行(同じ slot_id)が有効に戻る。
		v, err := svc.Reserve(context.Background(), usecase.Actor{UserID: users["alice"], Sub: "alice"}, s.PublicID)
		if err != nil || v.Reservation.PublicID != id {
			t.Fatalf("再予約 = %+v, %v, want 同じ予約 %s", v.Reservation, err, id)
		}
		unchanged(t, s, id, "active", 3, 1)
	})

	t.Run("他人の予約と無い予約は 404・管理者は 403・代理取消された予約は 422。どれも何も書かない", func(t *testing.T) {
		scene(t)
		s, id := reserved(t)
		rr, body := cancel(id, "bob", "user")
		wantProblem(t, rr, body, http.StatusNotFound, "about:blank")
		rr, body = cancel("00000000-0000-4000-8000-000000000000", "alice", "user")
		wantProblem(t, rr, body, http.StatusNotFound, "about:blank")
		rr, body = cancel(id, "root", "admin")
		wantProblem(t, rr, body, http.StatusForbidden, "about:blank")
		unchanged(t, s, id, "active", 1, 1)

		if _, err := db.Exec(`UPDATE reservations SET status = 'cancelled_by_admin' WHERE public_id = ?`, id); err != nil {
			t.Fatal(err)
		}
		rr, body = cancel(id, "alice", "user")
		wantProblem(t, rr, body, http.StatusUnprocessableEntity, "/problems/invalid-state-transition")
		unchanged(t, s, id, "cancelled_by_admin", 1, 2)
	})

	t.Run("期限は開始の 24 時間前より前。ちょうど 24 時間前と開始の後は 422", func(t *testing.T) {
		scene(t)
		s, id := reserved(t)
		for _, at := range []time.Time{start.Add(-24 * time.Hour), start.Add(-23*time.Hour - 59*time.Minute), start.Add(time.Minute)} {
			clock.t = at
			rr, body := cancel(id, "alice", "user")
			wantProblem(t, rr, body, http.StatusUnprocessableEntity, "/problems/cancellation-deadline-passed")
			unchanged(t, s, id, "active", 1, 1)
		}
		clock.t = start.Add(-24*time.Hour - time.Second)
		if rr, _ := cancel(id, "alice", "user"); rr.Code != http.StatusNoContent {
			t.Fatalf("24 時間と 1 秒前: status = %d, want 204", rr.Code)
		}
		unchanged(t, s, id, "cancelled_by_user", 2, 2)
	})

	t.Run("履歴の書き込みが失敗すると、取消も残らない", func(t *testing.T) {
		scene(t)
		s, id := reserved(t)
		failing := usecase.NewReservationService(historyFails{repository.NewTxManager(db)}, clock, entity.NewPublicID)
		if err := failing.Cancel(context.Background(), usecase.Actor{UserID: users["alice"], Sub: "alice"}, id); err == nil {
			t.Fatal("履歴の失敗なのに成功した")
		}
		unchanged(t, s, id, "active", 1, 1)
		var cancelled sql.NullInt64
		if err := db.QueryRow(`SELECT COUNT(*) FROM reservation_histories WHERE to_status = 'cancelled_by_user'`).Scan(&cancelled); err != nil || cancelled.Int64 != 0 {
			t.Fatalf("取消の履歴 %d (%v), want 0", cancelled.Int64, err)
		}
	})
}
