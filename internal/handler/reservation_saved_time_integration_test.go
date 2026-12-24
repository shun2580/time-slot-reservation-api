package handler_test

// 予約の時刻の通し試験: DATETIME は秒までで、秒未満を付けて書くと丸まる。時計を固定して、予約・再予約の応答の作成日時が
// 後の読みと字まで同じこと、締切や取消の期限の直前の呼びの行が境より前の時刻で残ること、判定の境が動かないことを、
// Router + 偽の認証 + 予約のハンドラー + 実の repository + 実 MySQL(testcontainers)で見る。

import (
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

func TestReservationSavedTimeIntegration(t *testing.T) {
	db := repotest.StartMySQL(t) // Docker が使えぬときは t.Fatal(Skip しない)
	clock := &rsvIntegClock{}
	users := map[string]int64{}

	r := handler.NewRouter()
	r.SetAuth(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			sub := req.Header.Get("X-Test-Sub")
			id, known := users[sub]
			if !known {
				handler.WriteStatusProblem(w, req, http.StatusUnauthorized, "")
				return
			}
			p := middleware.Principal{Sub: sub, UserID: id, IsAdmin: sub == "root"}
			next.ServeHTTP(w, req.WithContext(middleware.ContextWithPrincipal(req.Context(), p)))
		})
	})
	handler.RegisterReservationRoutes(r, handler.NewReservationHandler(
		usecase.NewReservationService(repository.NewTxManager(db), clock, entity.NewPublicID)))
	handler.RegisterReservationQueryRoutes(r, handler.NewReservationQueryHandler(
		usecase.NewReservationQueryService(repository.NewReservationReader(db))))
	h, err := r.Handler()
	if err != nil {
		t.Fatal(err)
	}

	start := time.Date(2026, 11, 10, 10, 0, 0, 0, entity.JST)
	deadline := time.Date(2026, 11, 9, 18, 0, 0, 0, entity.JST)
	cancelLimit := start.Add(-24 * time.Hour) // 本人取消は、この時刻より前だけ
	early := time.Date(2026, 11, 1, 9, 0, 0, 0, entity.JST)

	scene := func(t *testing.T) entity.Slot {
		t.Helper()
		repotest.Reset(t, db)
		users = map[string]int64{}
		for _, sub := range []string{"alice", "bob", "carol", "root"} {
			res, err := db.Exec(`INSERT INTO users (keycloak_sub, created_at, updated_at) VALUES (?, ?, ?)`, sub, early, early)
			if err != nil {
				t.Fatal(err)
			}
			users[sub], _ = res.LastInsertId()
		}
		s, err := repository.NewSlotRepository(db).Insert(t.Context(), entity.Slot{PublicID: entity.NewPublicID(), Title: "朝の枠", Capacity: 5,
			StartAt: start, EndAt: start.Add(time.Hour), ReservationDeadlineAt: deadline, Status: entity.SlotPublished, CreatedAt: early, UpdatedAt: early})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	call := func(t *testing.T, method, path, sub string, want int) map[string]any {
		t.Helper()
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-Test-Sub", sub)
		h.ServeHTTP(rr, req)
		if rr.Code != want {
			t.Fatalf("%s %s %s: status=%d body=%s, want %d", sub, method, path, rr.Code, rr.Body.String(), want)
		}
		var body map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &body)
		return body
	}
	reserve := func(t *testing.T, s entity.Slot, sub string, want int) map[string]any {
		t.Helper()
		return call(t, http.MethodPost, "/slots/"+s.PublicID+"/reservations", sub, want)
	}
	cancel := func(t *testing.T, id, sub string, want int) {
		t.Helper()
		call(t, http.MethodPost, "/reservations/"+id+"/cancel", sub, want)
	}
	// sameAsReads は、応答の作成日時が 1 件の読み・自分の一覧・管理者の一覧の作成日時と字まで同じことを見る。
	sameAsReads := func(t *testing.T, s entity.Slot, sub string, made map[string]any) {
		t.Helper()
		id := made["id"].(string)
		one := call(t, http.MethodGet, "/reservations/"+id, sub, http.StatusOK)
		mine := call(t, http.MethodGet, "/reservations", sub, http.StatusOK)["items"].([]any)[0].(map[string]any)
		admin := call(t, http.MethodGet, "/slots/"+s.PublicID+"/reservations", "root", http.StatusOK)["items"].([]any)[0].(map[string]any)
		for name, got := range map[string]any{"GET /reservations/{id}": one["createdAt"], "GET /reservations": mine["createdAt"], "GET /slots/{id}/reservations": admin["createdAt"]} {
			if got != made["createdAt"] {
				t.Errorf("createdAt: 予約の応答 %v・%s %v", made["createdAt"], name, got)
			}
		}
	}
	// stored は、時刻の 1 列を DB から読み、want と同じ時刻かを見る。
	stored := func(t *testing.T, name, query, id string, want time.Time) {
		t.Helper()
		var got time.Time
		if err := db.QueryRow(query, id).Scan(&got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !got.Equal(want) {
			t.Errorf("%s = %s, want %s", name, got.In(entity.JST).Format(time.RFC3339), want.Format(time.RFC3339))
		}
	}
	const (
		createdAt  = `SELECT created_at FROM reservations WHERE public_id = ?`
		updatedAt  = `SELECT updated_at FROM reservations WHERE public_id = ?`
		occurredAt = `SELECT h.occurred_at FROM reservation_histories h JOIN reservations r ON r.id = h.reservation_id WHERE r.public_id = ? ORDER BY h.id DESC LIMIT 1`
		nextAt     = `SELECT n.next_attempt_at FROM notification_outbox n JOIN reservations r ON r.id = n.reservation_id WHERE r.public_id = ?`
		queuedAt   = `SELECT n.created_at FROM notification_outbox n JOIN reservations r ON r.id = n.reservation_id WHERE r.public_id = ?`
		queueSetAt = `SELECT n.updated_at FROM notification_outbox n JOIN reservations r ON r.id = n.reservation_id WHERE r.public_id = ?`
	)

	// 秒未満が 0・0.5 秒の手前・0.5 秒ちょうど・次の秒の直前の時刻。
	fractions := []time.Duration{0, 499*time.Millisecond + 999*time.Microsecond, 500 * time.Millisecond, time.Second - time.Nanosecond}

	t.Run("予約の応答の作成日時は、後の読みと字まで同じ", func(t *testing.T) {
		for _, f := range fractions {
			s := scene(t)
			clock.t = early.Add(f)
			made := reserve(t, s, "alice", http.StatusCreated)
			if made["createdAt"] != "2026-11-01T09:00:00+09:00" {
				t.Errorf("時計の秒未満 %v: createdAt = %v, want 2026-11-01T09:00:00+09:00", f, made["createdAt"])
			}
			sameAsReads(t, s, "alice", made)
		}
	})

	t.Run("再予約の応答の作成日時は、後の読みと字まで同じ", func(t *testing.T) {
		for _, f := range fractions {
			s := scene(t)
			clock.t = early
			id := reserve(t, s, "alice", http.StatusCreated)["id"].(string)
			cancel(t, id, "alice", http.StatusNoContent)
			clock.t = early.Add(time.Minute + f)
			made := reserve(t, s, "alice", http.StatusCreated)
			if made["id"] != id || made["createdAt"] != "2026-11-01T09:01:00+09:00" {
				t.Errorf("時計の秒未満 %v: id=%v createdAt=%v, want 同じ行と 2026-11-01T09:01:00+09:00", f, made["id"], made["createdAt"])
			}
			sameAsReads(t, s, "alice", made)
		}
	})

	t.Run("締切の直前の予約と再予約の行は、締切より前の時刻で残る。締切ちょうどからは 422", func(t *testing.T) {
		for _, before := range []time.Duration{300 * time.Millisecond, time.Nanosecond} {
			s := scene(t)
			clock.t = early
			again := reserve(t, s, "bob", http.StatusCreated)["id"].(string)
			cancel(t, again, "bob", http.StatusNoContent)

			clock.t = deadline.Add(-before)
			fresh := reserve(t, s, "alice", http.StatusCreated)["id"].(string)
			reserve(t, s, "bob", http.StatusCreated)
			for name, id := range map[string]string{"予約": fresh, "再予約": again} {
				stored(t, name+"の created_at", createdAt, id, deadline.Add(-time.Second))
				stored(t, name+"の updated_at", updatedAt, id, deadline.Add(-time.Second))
				stored(t, name+"の履歴の occurred_at", occurredAt, id, deadline.Add(-time.Second))
			}
		}
		for _, after := range []time.Duration{0, time.Nanosecond} {
			s := scene(t)
			clock.t = deadline.Add(after)
			if body := reserve(t, s, "carol", http.StatusUnprocessableEntity); body["type"] != "/problems/reservation-deadline-passed" {
				t.Errorf("締切の %v 後: type = %v", after, body["type"])
			}
		}
	})

	t.Run("本人取消の期限の直前の取消は、期限より前の時刻で残る。期限ちょうどからは 422", func(t *testing.T) {
		for _, before := range []time.Duration{300 * time.Millisecond, time.Nanosecond} {
			s := scene(t)
			clock.t = early
			id := reserve(t, s, "alice", http.StatusCreated)["id"].(string)
			clock.t = cancelLimit.Add(-before)
			cancel(t, id, "alice", http.StatusNoContent)
			stored(t, "updated_at", updatedAt, id, cancelLimit.Add(-time.Second))
			stored(t, "履歴の occurred_at", occurredAt, id, cancelLimit.Add(-time.Second))
		}
		for _, after := range []time.Duration{0, time.Nanosecond} {
			s := scene(t)
			clock.t = early
			id := reserve(t, s, "alice", http.StatusCreated)["id"].(string)
			clock.t = cancelLimit.Add(after)
			cancel(t, id, "alice", http.StatusUnprocessableEntity)
			stored(t, "断った取消の後の updated_at", updatedAt, id, early)
		}
	})

	t.Run("代理取消の行・履歴・通知待ちの時刻は、取消の時刻より後にならない", func(t *testing.T) {
		s := scene(t)
		clock.t = early
		id := reserve(t, s, "alice", http.StatusCreated)["id"].(string)
		clock.t = early.Add(time.Minute + 700*time.Millisecond)
		cancel(t, id, "root", http.StatusNoContent)
		want := early.Add(time.Minute)
		stored(t, "updated_at", updatedAt, id, want)
		stored(t, "履歴の occurred_at", occurredAt, id, want)
		stored(t, "通知待ちの next_attempt_at", nextAt, id, want)
		stored(t, "通知待ちの created_at", queuedAt, id, want)
		stored(t, "通知待ちの updated_at", queueSetAt, id, want)
	})
}
