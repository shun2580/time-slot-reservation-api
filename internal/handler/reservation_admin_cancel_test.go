package handler_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// rsvActorStub は、取消の呼びに渡った actor と予約の id を覚える偽の usecase。
type rsvActorStub struct {
	rsvStub
	actor usecase.Actor
	id    string
}

func (s *rsvActorStub) Cancel(_ context.Context, actor usecase.Actor, id string) error {
	s.calls++
	s.actor, s.id = actor, id
	return nil
}

func TestReservationCancel_AdminRoleReachesTheUsecase(t *testing.T) {
	for role, admin := range map[string]bool{"admin": true, "user": false} {
		stub := &rsvActorStub{}
		rr := rsvPost(rsvRouter(t, stub), "/reservations/"+rsvTestReservationID+"/cancel", role)
		if rr.Code != http.StatusNoContent || rr.Body.Len() != 0 || stub.calls != 1 {
			t.Fatalf("%s: status=%d body=%q calls=%d, want 204・本文なし・1 回", role, rr.Code, rr.Body.String(), stub.calls)
		}
		if stub.actor.IsAdmin != admin || stub.actor.UserID != 5 || stub.id != rsvTestReservationID {
			t.Errorf("%s: actor=%+v id=%s", role, stub.actor, stub.id)
		}
	}
}
