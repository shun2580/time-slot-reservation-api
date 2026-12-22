package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/handler"
	"github.com/shun2580/time-slot-reservation-api/internal/middleware"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// 予約の入口 POST /slots/{id}/reservations の handler の試験。偽の usecase を差し、入出力の変換だけを見る。

const rsvTestSlotID = "55555555-5555-4555-8555-555555555555"

type rsvStub struct {
	err   error
	calls int
	view  usecase.ReservationView
}

func (s *rsvStub) Reserve(_ context.Context, _ usecase.Actor, _ string) (usecase.ReservationView, error) {
	s.calls++
	return s.view, s.err
}

func rsvRouter(t *testing.T, uc handler.ReservationUsecase) http.Handler {
	t.Helper()
	r := handler.NewRouter()
	r.SetAuth(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.Header.Get("X-Test-Role") {
			case "user", "admin":
				p := middleware.Principal{Sub: "s", UserID: 5, IsAdmin: req.Header.Get("X-Test-Role") == "admin"}
				next.ServeHTTP(w, req.WithContext(middleware.ContextWithPrincipal(req.Context(), p)))
			default:
				handler.WriteStatusProblem(w, req, http.StatusUnauthorized, "")
			}
		})
	})
	handler.RegisterReservationRoutes(r, handler.NewReservationHandler(uc))
	h, err := r.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func rsvPost(h http.Handler, path, role string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, nil)
	if role != "" {
		req.Header.Set("X-Test-Role", role)
	}
	h.ServeHTTP(rr, req)
	return rr
}

func TestReservationCreate_201HasLocationAndTheDocumentedBody(t *testing.T) {
	stub := &rsvStub{view: usecase.ReservationView{
		Reservation: entity.Reservation{PublicID: "66666666-6666-4666-8666-666666666666", Status: entity.ReservationActive, CreatedAt: time.Date(2026, 10, 31, 15, 0, 0, 0, time.UTC)},
		Slot:        entity.Slot{PublicID: rsvTestSlotID, Title: "朝の枠", StartAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), EndAt: time.Date(2026, 11, 1, 1, 0, 0, 0, time.UTC)},
	}}
	rr := rsvPost(rsvRouter(t, stub), "/slots/"+rsvTestSlotID+"/reservations", "user")
	if rr.Code != http.StatusCreated || rr.Header().Get("Location") != "/reservations/66666666-6666-4666-8666-666666666666" {
		t.Fatalf("status=%d Location=%q", rr.Code, rr.Header().Get("Location"))
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	slot, _ := body["slot"].(map[string]any)
	if len(body) != 4 || body["status"] != "active" || body["createdAt"] != "2026-11-01T00:00:00+09:00" ||
		len(slot) != 4 || slot["id"] != rsvTestSlotID || slot["startAt"] != "2026-11-01T09:00:00+09:00" {
		t.Fatalf("本文が OpenAPI の Reservation と違う: %s", rr.Body.String())
	}
}

func TestReservationCreate_ProblemsAreMappedFromTheUsecaseError(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		typ    string
	}{
		{"capacity-exceeded", usecase.Business(usecase.CodeCapacityExceeded, "x"), 409, "/problems/capacity-exceeded"},
		{"already-reserved", usecase.Business(usecase.CodeAlreadyReserved, "x"), 409, "/problems/already-reserved"},
		{"reservation-deadline-passed", usecase.Business(usecase.CodeReservationDeadlinePassed, "x"), 422, "/problems/reservation-deadline-passed"},
		{"rebooking-not-allowed", usecase.Business(usecase.CodeRebookingNotAllowed, "x"), 422, "/problems/rebooking-not-allowed"},
		{"slot-not-reservable", usecase.Business(usecase.CodeSlotNotReservable, "x"), 422, "/problems/slot-not-reservable"},
		{"not found", usecase.ErrNotFound, 404, "about:blank"},
		{"lock wait or deadlock", errors.Join(usecase.ErrUnavailable), 503, "about:blank"},
		{"unexpected", errors.New("boom"), 500, "about:blank"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rr := rsvPost(rsvRouter(t, &rsvStub{err: c.err}), "/slots/"+rsvTestSlotID+"/reservations", "user")
			var p map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &p); err != nil {
				t.Fatal(err)
			}
			if rr.Code != c.status || p["type"] != c.typ || rr.Header().Get("Content-Type") != "application/problem+json" {
				t.Fatalf("status=%d type=%v ct=%q, want %d %s", rr.Code, p["type"], rr.Header().Get("Content-Type"), c.status, c.typ)
			}
		})
	}
}

func TestReservationCreate_AdminIs403AndBadIDIs404BeforeTheUsecase(t *testing.T) {
	stub := &rsvStub{}
	h := rsvRouter(t, stub)
	if rr := rsvPost(h, "/slots/"+rsvTestSlotID+"/reservations", "admin"); rr.Code != http.StatusForbidden {
		t.Errorf("管理者: status = %d, want 403", rr.Code)
	}
	if rr := rsvPost(h, "/slots/not-a-uuid/reservations", "user"); rr.Code != http.StatusNotFound {
		t.Errorf("UUID でない id: status = %d, want 404", rr.Code)
	}
	if rr := rsvPost(h, "/slots/"+rsvTestSlotID+"/reservations", ""); rr.Code != http.StatusUnauthorized {
		t.Errorf("未認証: status = %d, want 401", rr.Code)
	}
	if stub.calls != 0 {
		t.Errorf("usecase が呼ばれた: %d 回", stub.calls)
	}
}
