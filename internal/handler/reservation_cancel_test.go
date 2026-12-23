package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// 取消の入口 POST /reservations/{id}/cancel の利用者の側の handler の試験。偽の usecase(rsvStub)を差し、変換だけを見る。

const rsvTestReservationID = "66666666-6666-4666-8666-666666666666"

func (s *rsvStub) Cancel(_ context.Context, _ usecase.Actor, _ string) error {
	s.calls++
	return s.err
}

func TestReservationCancel_204WithNoBody(t *testing.T) {
	stub := &rsvStub{}
	rr := rsvPost(rsvRouter(t, stub), "/reservations/"+rsvTestReservationID+"/cancel", "user")
	if rr.Code != http.StatusNoContent || rr.Body.Len() != 0 || stub.calls != 1 {
		t.Fatalf("status=%d body=%q calls=%d, want 204・本文なし・1 回", rr.Code, rr.Body.String(), stub.calls)
	}
}

func TestReservationCancel_AdminIs403AndBadIDIs404BeforeTheUsecase(t *testing.T) {
	stub := &rsvStub{}
	h := rsvRouter(t, stub)
	for _, c := range []struct {
		path, role string
		want       int
	}{
		{"/reservations/" + rsvTestReservationID + "/cancel", "admin", http.StatusForbidden},
		{"/reservations/not-a-uuid/cancel", "admin", http.StatusForbidden}, // 403 は 404 より先(R11)
		{"/reservations/not-a-uuid/cancel", "user", http.StatusNotFound},
		{"/reservations/" + rsvTestReservationID + "/cancel", "", http.StatusUnauthorized},
	} {
		if rr := rsvPost(h, c.path, c.role); rr.Code != c.want {
			t.Errorf("%s (%q): status = %d, want %d", c.path, c.role, rr.Code, c.want)
		}
	}
	if stub.calls != 0 {
		t.Errorf("usecase が呼ばれた: %d 回", stub.calls)
	}
}

func TestReservationCancel_ProblemsAreMappedFromTheUsecaseError(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		typ    string
	}{
		{"invalid-state-transition", usecase.Business(usecase.CodeInvalidStateTransition, "x"), 422, "/problems/invalid-state-transition"},
		{"cancellation-deadline-passed", usecase.Business(usecase.CodeCancellationDeadlinePassed, "x"), 422, "/problems/cancellation-deadline-passed"},
		{"not found", usecase.ErrNotFound, 404, "about:blank"},
		{"lock wait or deadlock", errors.Join(usecase.ErrUnavailable), 503, "about:blank"},
		{"unexpected", errors.New("boom"), 500, "about:blank"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rr := rsvPost(rsvRouter(t, &rsvStub{err: c.err}), "/reservations/"+rsvTestReservationID+"/cancel", "user")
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
