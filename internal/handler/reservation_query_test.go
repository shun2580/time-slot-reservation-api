package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/shun2580/time-slot-reservation-api/internal/handler"
	"github.com/shun2580/time-slot-reservation-api/internal/middleware"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// 予約の読み 3 本の handler の試験。偽の usecase を差し、入出力の変換と認可の入口だけを見る。

type rsvQueryStub struct {
	calls []string
	in    usecase.PageInput
	err   error
}

func (s *rsvQueryStub) ListMine(_ context.Context, _ usecase.Actor, in usecase.PageInput) (usecase.ReservationPage, error) {
	s.calls, s.in = append(s.calls, "ListMine"), in
	return usecase.ReservationPage{Limit: 20}, s.err
}

func (s *rsvQueryStub) Get(context.Context, usecase.Actor, string) (usecase.ReservationView, error) {
	s.calls = append(s.calls, "Get")
	return usecase.ReservationView{}, s.err
}

func (s *rsvQueryStub) ListForSlot(_ context.Context, _ usecase.Actor, _ string, in usecase.PageInput) (usecase.SlotReservationPage, error) {
	s.calls, s.in = append(s.calls, "ListForSlot"), in
	return usecase.SlotReservationPage{Limit: 20}, s.err
}

func rsvQueryRouter(t *testing.T, uc handler.ReservationQueryUsecase) http.Handler {
	t.Helper()
	r := handler.NewRouter()
	r.SetAuth(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			role := req.Header.Get("X-Test-Role")
			if role != "user" && role != "admin" {
				w.Header().Set("X-Test-Auth", "rejected")
				handler.WriteStatusProblem(w, req, http.StatusUnauthorized, "")
				return
			}
			p := middleware.Principal{Sub: "s", UserID: 5, IsAdmin: role == "admin"}
			next.ServeHTTP(w, req.WithContext(middleware.ContextWithPrincipal(req.Context(), p)))
		})
	})
	handler.RegisterReservationQueryRoutes(r, handler.NewReservationQueryHandler(uc))
	h, err := r.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func rsvCall(h http.Handler, method, path, role string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, nil)
	if role != "" {
		req.Header.Set("X-Test-Role", role)
	}
	h.ServeHTTP(rr, req)
	return rr
}

const rsvQuerySlot = "/slots/55555555-5555-4555-8555-555555555555/reservations"

func TestReservationQuery_401WithoutAToken(t *testing.T) {
	s := &rsvQueryStub{}
	h := rsvQueryRouter(t, s)
	for _, path := range []string{"/reservations", "/reservations/55555555-5555-4555-8555-555555555555", rsvQuerySlot} {
		rr := rsvCall(h, http.MethodGet, path, "")
		if rr.Code != http.StatusUnauthorized || rr.Header().Get("X-Test-Auth") != "rejected" {
			t.Errorf("GET %s: status = %d X-Test-Auth = %q, want 401 from the auth middleware", path, rr.Code, rr.Header().Get("X-Test-Auth"))
		}
	}
	if len(s.calls) != 0 {
		t.Errorf("usecase に届いた: %v", s.calls)
	}
}

func TestReservationQuery_ForbiddenBeforeTheInputIsRead(t *testing.T) {
	s := &rsvQueryStub{}
	h := rsvQueryRouter(t, s)
	for _, c := range []struct{ path, role string }{
		{"/reservations?limit=x", "admin"},
		{"/reservations", "admin"},
		{"/slots/abc/reservations?limit=x", "user"},
		{rsvQuerySlot, "user"},
	} {
		if rr := rsvCall(h, http.MethodGet, c.path, c.role); rr.Code != http.StatusForbidden {
			t.Errorf("%s GET %s: status = %d, want 403", c.role, c.path, rr.Code)
		}
	}
	if len(s.calls) != 0 {
		t.Errorf("usecase に届いた: %v", s.calls)
	}
}

func TestReservationQuery_BadIDIs404AndBadNumberIs400BeforeTheUsecase(t *testing.T) {
	s := &rsvQueryStub{}
	h := rsvQueryRouter(t, s)
	for _, c := range []struct {
		path, role string
		want       int
	}{
		{"/reservations/abc", "user", http.StatusNotFound},
		{"/reservations/abc", "admin", http.StatusNotFound},
		{"/slots/abc/reservations", "admin", http.StatusNotFound},
		{"/reservations?limit=x", "user", http.StatusBadRequest},
		{"/reservations?offset=1.5", "user", http.StatusBadRequest},
		{rsvQuerySlot + "?limit=x", "admin", http.StatusBadRequest},
		{"/slots/abc/reservations?limit=x", "admin", http.StatusBadRequest},
	} {
		if rr := rsvCall(h, http.MethodGet, c.path, c.role); rr.Code != c.want {
			t.Errorf("%s GET %s: status = %d, want %d", c.role, c.path, rr.Code, c.want)
		}
	}
	if len(s.calls) != 0 {
		t.Errorf("usecase に届いた: %v", s.calls)
	}
}

func TestReservationQuery_EmptyListsAreArraysAndTheQueryIsPassed(t *testing.T) {
	s := &rsvQueryStub{}
	h := rsvQueryRouter(t, s)
	for _, c := range []struct{ path, role string }{
		{"/reservations?limit=5&offset=2", "user"},
		{rsvQuerySlot + "?limit=5&offset=2", "admin"},
	} {
		s.in = usecase.PageInput{}
		rr := rsvCall(h, http.MethodGet, c.path, c.role)
		var body map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || rr.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", c.path, rr.Code, rr.Body.String())
		}
		items, isArray := body["items"].([]any)
		if len(body) != 3 || !isArray || len(items) != 0 || body["limit"] != float64(20) || body["offset"] != float64(0) {
			t.Errorf("GET %s: body = %s, want items=[]・limit・offset の 3 つだけ", c.path, rr.Body.String())
		}
		if s.in.Limit == nil || *s.in.Limit != 5 || s.in.Offset == nil || *s.in.Offset != 2 {
			t.Errorf("GET %s: usecase へ %+v, want limit=5 offset=2", c.path, s.in)
		}
	}
}

func TestReservationQuery_WrongMethodIs405(t *testing.T) {
	h := rsvQueryRouter(t, &rsvQueryStub{})
	rr := rsvCall(h, http.MethodDelete, "/reservations/abc", "user")
	if rr.Code != http.StatusMethodNotAllowed || rr.Header().Get("Allow") != "GET, HEAD" {
		t.Errorf("status=%d Allow=%q, want 405 \"GET, HEAD\"", rr.Code, rr.Header().Get("Allow"))
	}
}
