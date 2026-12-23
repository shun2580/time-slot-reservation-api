package handler_test

// 予約の読み 3 本の通し試験: Router + 偽の認証 + ReservationQueryHandler + ReservationQueryService + 実の repository + 実 MySQL(testcontainers)。
// 利用者・枠・予約は SQL と枠の repository で直接入れる。コンテナは 1 つだけ立てる。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/handler"
	"github.com/shun2580/time-slot-reservation-api/internal/middleware"
	"github.com/shun2580/time-slot-reservation-api/internal/repository"
	"github.com/shun2580/time-slot-reservation-api/internal/repository/repotest"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

func TestReservationReadsIntegration(t *testing.T) {
	db := repotest.StartMySQL(t) // Docker が使えぬときは t.Fatal(Skip しない)
	users := map[string]int64{}
	for _, sub := range []string{"alice", "bob", "root"} {
		res, err := db.Exec(`INSERT INTO users (keycloak_sub, created_at, updated_at) VALUES (?, NOW(), NOW())`, sub)
		if err != nil {
			t.Fatal(err)
		}
		users[sub], _ = res.LastInsertId()
	}
	made := time.Date(2026, 11, 1, 9, 0, 0, 0, entity.JST)
	slots := repository.NewSlotRepository(db)
	slot := func(title string, start time.Time) entity.Slot {
		s, err := slots.Insert(context.Background(), entity.Slot{PublicID: entity.NewPublicID(), Title: title, Capacity: 5,
			StartAt: start, EndAt: start.Add(time.Hour), ReservationDeadlineAt: start.Add(-16 * time.Hour), Status: entity.SlotPublished, CreatedAt: made, UpdatedAt: made})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	reserve := func(s entity.Slot, sub string, status entity.ReservationStatus, createdAt time.Time) string {
		id := entity.NewPublicID()
		if _, err := db.Exec(`INSERT INTO reservations (public_id, slot_id, user_id, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
			id, s.ID, users[sub], string(status), createdAt, createdAt); err != nil {
			t.Fatal(err)
		}
		return id
	}
	early := slot("朝の枠", time.Date(2026, 11, 10, 10, 0, 0, 0, entity.JST))
	late := slot("夜の枠", time.Date(2026, 11, 20, 18, 0, 0, 0, entity.JST))
	bobsOnEarly := reserve(early, "bob", entity.ReservationActive, made.Add(time.Hour))
	aliceOnEarly := reserve(early, "alice", entity.ReservationCancelledByUser, made.Add(2*time.Hour))
	aliceOnLate := reserve(late, "alice", entity.ReservationCancelledByAdmin, made)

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
	handler.RegisterReservationQueryRoutes(r, handler.NewReservationQueryHandler(usecase.NewReservationQueryService(repository.NewReservationReader(db))))
	h, err := r.Handler()
	if err != nil {
		t.Fatal(err)
	}
	get := func(t *testing.T, path, sub string, want int) map[string]any {
		t.Helper()
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Test-Sub", sub)
		h.ServeHTTP(rr, req)
		var body map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || rr.Code != want {
			t.Fatalf("%s GET %s: status=%d body=%s, want %d", sub, path, rr.Code, rr.Body.String(), want)
		}
		return body
	}
	keys := func(m map[string]any) []string {
		out := []string{}
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	items := func(t *testing.T, body map[string]any, limit, offset int) []map[string]any {
		t.Helper()
		if !slices.Equal(keys(body), []string{"items", "limit", "offset"}) || body["limit"] != float64(limit) || body["offset"] != float64(offset) {
			t.Fatalf("一覧の外側が違う: %v, want items・limit=%d・offset=%d だけ", body, limit, offset)
		}
		out := []map[string]any{}
		for _, v := range body["items"].([]any) {
			out = append(out, v.(map[string]any))
		}
		return out
	}
	ids := func(list []map[string]any) []string {
		out := []string{}
		for _, m := range list {
			out = append(out, m["id"].(string))
		}
		return out
	}
	missing := "00000000-0000-4000-8000-000000000000"

	t.Run("自分の予約一覧は自分の全状態だけを、枠の開始日時の降順で返す", func(t *testing.T) {
		got := items(t, get(t, "/reservations", "alice", 200), 20, 0)
		if !slices.Equal(ids(got), []string{aliceOnLate, aliceOnEarly}) {
			t.Fatalf("ids = %v, want %v", ids(got), []string{aliceOnLate, aliceOnEarly})
		}
		first := got[0]
		sl := first["slot"].(map[string]any)
		if !slices.Equal(keys(first), []string{"createdAt", "id", "slot", "status"}) || !slices.Equal(keys(sl), []string{"endAt", "id", "startAt", "title"}) {
			t.Fatalf("項目が OpenAPI の Reservation と違う: %v", first)
		}
		if first["status"] != "cancelled_by_admin" || first["createdAt"] != "2026-11-01T09:00:00+09:00" ||
			sl["id"] != late.PublicID || sl["title"] != "夜の枠" || sl["startAt"] != "2026-11-20T18:00:00+09:00" || sl["endAt"] != "2026-11-20T19:00:00+09:00" {
			t.Fatalf("値が違う: %v", first)
		}
		if page := items(t, get(t, "/reservations?limit=1&offset=1", "alice", 200), 1, 1); !slices.Equal(ids(page), []string{aliceOnEarly}) {
			t.Fatalf("limit=1 offset=1: %v", ids(page))
		}
		if page := items(t, get(t, "/reservations?limit=100&offset=5", "alice", 200), 100, 5); len(page) != 0 {
			t.Fatalf("末尾より後ろ: %v", ids(page))
		}
		for _, q := range []string{"limit=0", "limit=101", "offset=-1", "limit=x"} {
			if body := get(t, "/reservations?"+q, "alice", 400); body["type"] != "/problems/validation-error" {
				t.Fatalf("%s: type = %v", q, body["type"])
			}
		}
		get(t, "/reservations", "root", 403)
	})

	t.Run("予約の詳細は本人と管理者が見られ、他人の予約と無い予約は 404", func(t *testing.T) {
		for _, sub := range []string{"alice", "root"} {
			got := get(t, "/reservations/"+aliceOnEarly, sub, 200)
			if got["id"] != aliceOnEarly || got["status"] != "cancelled_by_user" || got["slot"].(map[string]any)["id"] != early.PublicID ||
				!slices.Equal(keys(got), []string{"createdAt", "id", "slot", "status"}) {
				t.Fatalf("%s: %v", sub, got)
			}
		}
		other := get(t, "/reservations/"+bobsOnEarly, "alice", 404)
		unknown := get(t, "/reservations/"+missing, "alice", 404)
		delete(other, "instance")
		delete(unknown, "instance")
		if len(other) != len(unknown) || other["type"] != unknown["type"] || other["title"] != unknown["title"] || other["detail"] != unknown["detail"] {
			t.Fatalf("他人の予約と無い予約の応答が違う: %v / %v", other, unknown)
		}
		get(t, "/reservations/"+missing, "root", 404)
		get(t, "/reservations/abc", "alice", 404)
	})

	t.Run("枠の予約一覧は管理者だけが、その枠の全状態を作成日時の昇順で見られる", func(t *testing.T) {
		path := "/slots/" + early.PublicID + "/reservations"
		got := items(t, get(t, path, "root", 200), 20, 0)
		if !slices.Equal(ids(got), []string{bobsOnEarly, aliceOnEarly}) {
			t.Fatalf("ids = %v, want %v", ids(got), []string{bobsOnEarly, aliceOnEarly})
		}
		if !slices.Equal(keys(got[0]), []string{"createdAt", "id", "status", "userId"}) {
			t.Fatalf("項目が OpenAPI の AdminReservation と違う: %v", got[0])
		}
		if got[0]["userId"] != "bob" || got[0]["status"] != "active" || got[0]["createdAt"] != "2026-11-01T10:00:00+09:00" ||
			got[1]["userId"] != "alice" || got[1]["status"] != "cancelled_by_user" {
			t.Fatalf("値が違う: %v", got)
		}
		if page := items(t, get(t, path+"?limit=1&offset=1", "root", 200), 1, 1); !slices.Equal(ids(page), []string{aliceOnEarly}) {
			t.Fatalf("limit=1 offset=1: %v", ids(page))
		}
		empty := slot("予約の無い枠", time.Date(2026, 11, 30, 10, 0, 0, 0, entity.JST))
		if page := items(t, get(t, "/slots/"+empty.PublicID+"/reservations", "root", 200), 20, 0); len(page) != 0 {
			t.Fatalf("予約の無い枠: %v", ids(page))
		}
		get(t, path, "alice", 403)
		get(t, "/slots/"+missing+"/reservations", "alice", 403)
		get(t, "/slots/"+missing+"/reservations", "root", 404)
		get(t, path+"?limit=101", "root", 400)
	})
}
