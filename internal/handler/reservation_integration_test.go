package handler_test

// 予約の入口の通し試験: Router + 偽の認証 + ReservationHandler + ReservationService + 実の repository + 実 MySQL(testcontainers)。
// 応答の形(201 と Location・409・422・403・404 の Problem Details)を、本物の判定と本物の SQL で出す。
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

type rsvIntegClock struct{ t time.Time }

func (c *rsvIntegClock) Now() time.Time { return c.t }

func TestReservationIntegration(t *testing.T) {
	db := repotest.StartMySQL(t) // Docker が使えぬときは t.Fatal(Skip しない)
	clock := &rsvIntegClock{t: time.Date(2026, 11, 1, 9, 0, 0, 0, entity.JST)}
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
	newSlot := func(t *testing.T, capacity int, status entity.SlotStatus, deadline time.Time) entity.Slot {
		t.Helper()
		start := time.Date(2026, 11, 10, 10, 0, 0, 0, entity.JST)
		s, err := slots.Insert(context.Background(), entity.Slot{PublicID: entity.NewPublicID(), Title: "朝の枠", Capacity: capacity,
			StartAt: start, EndAt: start.Add(time.Hour), ReservationDeadlineAt: deadline, Status: status, CreatedAt: clock.t, UpdatedAt: clock.t})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	open := time.Date(2026, 11, 9, 18, 0, 0, 0, entity.JST)
	scene := func(t *testing.T) {
		t.Helper()
		repotest.Reset(t, db)
		users = map[string]int64{}
		for _, sub := range []string{"alice", "bob", "root"} {
			res, err := db.Exec(`INSERT INTO users (keycloak_sub, created_at, updated_at) VALUES (?, NOW(), NOW())`, sub)
			if err != nil {
				t.Fatal(err)
			}
			users[sub], _ = res.LastInsertId()
		}
	}
	post := func(slotID, sub, role string) (*httptest.ResponseRecorder, map[string]any) {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/slots/"+slotID+"/reservations", nil)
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
	rows := func(t *testing.T, slotID int64) (n, active, histories int) {
		t.Helper()
		for query, dest := range map[string]*int{
			`SELECT COUNT(*) FROM reservations WHERE slot_id = ?`:                                                             &n,
			`SELECT COUNT(*) FROM reservations WHERE slot_id = ? AND status='active'`:                                         &active,
			`SELECT COUNT(*) FROM reservation_histories h JOIN reservations r ON r.id = h.reservation_id WHERE r.slot_id = ?`: &histories,
		} {
			if err := db.QueryRow(query, slotID).Scan(dest); err != nil {
				t.Fatal(err)
			}
		}
		return
	}

	t.Run("予約は 201 と Location。同じ人の 2 度目は 409 already-reserved", func(t *testing.T) {
		scene(t)
		s := newSlot(t, 2, entity.SlotPublished, open)
		rr, body := post(s.PublicID, "alice", "user")
		if rr.Code != http.StatusCreated || rr.Header().Get("Location") != "/reservations/"+body["id"].(string) || body["status"] != "active" {
			t.Fatalf("status=%d Location=%q body=%s", rr.Code, rr.Header().Get("Location"), rr.Body.String())
		}
		if n, a, hh := rows(t, s.ID); n != 1 || a != 1 || hh != 1 {
			t.Fatalf("行 %d・有効 %d・履歴 %d", n, a, hh)
		}
		// 新規の予約の履歴の行を DB から読む: from は無し(NULL)、to は active、actor は呼んだ人。
		var from sql.NullString
		var to string
		var actor int64
		if err := db.QueryRow(`SELECT h.from_status, h.to_status, h.actor_user_id FROM reservation_histories h JOIN reservations r ON r.id = h.reservation_id WHERE r.slot_id = ?`, s.ID).Scan(&from, &to, &actor); err != nil {
			t.Fatal(err)
		}
		if from.Valid || to != "active" || actor != users["alice"] {
			t.Fatalf("履歴 from=%+v to=%s actor=%d, want from=NULL to=active actor=%d", from, to, actor, users["alice"])
		}
		rr, body = post(s.PublicID, "alice", "user")
		wantProblem(t, rr, body, http.StatusConflict, "/problems/already-reserved")
		if n, a, hh := rows(t, s.ID); n != 1 || a != 1 || hh != 1 {
			t.Fatalf("断った呼びの後: 行 %d・有効 %d・履歴 %d", n, a, hh)
		}
	})

	t.Run("本人取消済みの予約は、同じ行が有効に戻り 201。作成日時は再予約の時刻", func(t *testing.T) {
		scene(t)
		s := newSlot(t, 2, entity.SlotPublished, open)
		if _, err := db.Exec(`INSERT INTO reservations (public_id, slot_id, user_id, status, created_at, updated_at) VALUES (?, ?, ?, 'cancelled_by_user', '2026-10-01 10:00:00', '2026-10-02 10:00:00')`,
			entity.NewPublicID(), s.ID, users["alice"]); err != nil {
			t.Fatal(err)
		}
		var before int64
		_ = db.QueryRow(`SELECT id FROM reservations WHERE slot_id = ?`, s.ID).Scan(&before)
		rr, body := post(s.PublicID, "alice", "user")
		if rr.Code != http.StatusCreated || body["createdAt"] != "2026-11-01T09:00:00+09:00" {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		var after int64
		var from, to string
		var created time.Time
		if err := db.QueryRow(`SELECT r.id, r.created_at, h.from_status, h.to_status FROM reservations r JOIN reservation_histories h ON h.reservation_id = r.id WHERE r.slot_id = ?`, s.ID).Scan(&after, &created, &from, &to); err != nil {
			t.Fatal(err)
		}
		if after != before || from != "cancelled_by_user" || to != "active" || created.Format("2006-01-02 15:04:05") != "2026-11-01 09:00:00" {
			t.Fatalf("行 %d→%d・履歴 %s→%s・created_at %v", before, after, from, to, created)
		}
	})

	t.Run("満席は 409・閉じた枠と締切後と代理取消の行は 422・断った呼びは何も書かない", func(t *testing.T) {
		scene(t)
		full := newSlot(t, 1, entity.SlotPublished, open)
		if rr, _ := post(full.PublicID, "alice", "user"); rr.Code != http.StatusCreated {
			t.Fatalf("1 人目 = %d", rr.Code)
		}
		rr, body := post(full.PublicID, "bob", "user")
		wantProblem(t, rr, body, http.StatusConflict, "/problems/capacity-exceeded")

		closed := newSlot(t, 5, entity.SlotClosed, open)
		rr, body = post(closed.PublicID, "bob", "user")
		wantProblem(t, rr, body, http.StatusUnprocessableEntity, "/problems/slot-not-reservable")

		late := newSlot(t, 5, entity.SlotPublished, clock.t) // 締切ちょうど = 締切後
		rr, body = post(late.PublicID, "bob", "user")
		wantProblem(t, rr, body, http.StatusUnprocessableEntity, "/problems/reservation-deadline-passed")

		banned := newSlot(t, 5, entity.SlotPublished, open)
		if _, err := db.Exec(`INSERT INTO reservations (public_id, slot_id, user_id, status, created_at, updated_at) VALUES (?, ?, ?, 'cancelled_by_admin', NOW(), NOW())`,
			entity.NewPublicID(), banned.ID, users["bob"]); err != nil {
			t.Fatal(err)
		}
		rr, body = post(banned.PublicID, "bob", "user")
		wantProblem(t, rr, body, http.StatusUnprocessableEntity, "/problems/rebooking-not-allowed")

		for _, c := range []struct {
			s          entity.Slot
			rows, hist int
		}{{full, 1, 1}, {closed, 0, 0}, {late, 0, 0}, {banned, 1, 0}} {
			if n, _, hh := rows(t, c.s.ID); n != c.rows || hh != c.hist {
				t.Errorf("枠 %s: 行 %d・履歴 %d, want %d・%d", c.s.PublicID, n, hh, c.rows, c.hist)
			}
		}
	})

	t.Run("履歴の書き込みが失敗すると、予約の行も残らない", func(t *testing.T) {
		scene(t)
		s := newSlot(t, 5, entity.SlotPublished, open)
		failing := usecase.NewReservationService(historyFails{repository.NewTxManager(db)}, clock, entity.NewPublicID)
		if _, err := failing.Reserve(context.Background(), usecase.Actor{UserID: users["alice"], Sub: "alice"}, s.PublicID); err == nil {
			t.Fatal("履歴の失敗なのに成功した")
		}
		if n, _, hh := rows(t, s.ID); n != 0 || hh != 0 {
			t.Fatalf("行 %d・履歴 %d, want 0・0(同じトランザクションで全部戻る)", n, hh)
		}
	})

	t.Run("管理者は 403・下書きと無い枠は 404", func(t *testing.T) {
		scene(t)
		draft := newSlot(t, 5, entity.SlotDraft, open)
		rr, body := post(draft.PublicID, "root", "admin")
		wantProblem(t, rr, body, http.StatusForbidden, "about:blank")
		rr, body = post(draft.PublicID, "alice", "user")
		wantProblem(t, rr, body, http.StatusNotFound, "about:blank")
		rr, body = post("00000000-0000-4000-8000-000000000000", "alice", "user")
		wantProblem(t, rr, body, http.StatusNotFound, "about:blank")
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM reservations`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("行 %d (%v), want 0", n, err)
		}
	})
}

// historyFails は、履歴の書き込みだけを失敗させる TxRunner(本物の repository を包む)。
type historyFails struct{ inner usecase.TxRunner }

func (h historyFails) WithinTx(ctx context.Context, fn func(context.Context, usecase.Tx) error) error {
	return h.inner.WithinTx(ctx, func(ctx context.Context, tx usecase.Tx) error { return fn(ctx, failingTx{tx}) })
}

type failingTx struct{ usecase.Tx }

func (f failingTx) Reservations() usecase.ReservationTx {
	return failingReservations{f.Tx.Reservations()}
}

type failingReservations struct{ usecase.ReservationTx }

func (failingReservations) AddHistory(context.Context, usecase.LockedSlot, usecase.ReservationHistory) error {
	return errors.New("履歴の書き込みを失敗させた")
}
