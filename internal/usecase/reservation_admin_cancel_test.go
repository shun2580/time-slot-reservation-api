package usecase_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// 代理取消の業務規則の単体試験。取消の試験と同じ偽の repository(rsvFake)に、代理取消で使う 4 つを足して使う。

var rsvAdministrator = usecase.Actor{UserID: 1, Sub: "root", IsAdmin: true}

func (f *rsvFake) SlotOfReservation(_ context.Context, id string) (string, bool, error) {
	f.calls = append(f.calls, "slotOfAny")
	if f.own == nil || f.own.PublicID != id {
		return "", false, nil
	}
	return f.slot.PublicID, true, nil
}

func (f *rsvFake) FindInSlot(_ context.Context, _ usecase.LockedSlot, id string) (entity.Reservation, bool, error) {
	f.calls = append(f.calls, "rereadAny")
	if f.own == nil || f.own.PublicID != id {
		return entity.Reservation{}, false, nil
	}
	return *f.own, true, nil
}

func (f *rsvFake) CancelByAdmin(_ context.Context, _ usecase.LockedSlot, r entity.Reservation, at time.Time) error {
	f.calls = append(f.calls, "cancelByAdmin")
	r.Status, r.UpdatedAt = entity.ReservationCancelledByAdmin, at
	f.saved = r
	return nil
}

func (f *rsvFake) AddCancelNotification(_ context.Context, _ usecase.LockedSlot, reservationID int64, _ time.Time) error {
	f.calls = append(f.calls, "notify")
	if f.own == nil || f.own.ID != reservationID {
		return errors.New("通知の予約が違う")
	}
	return nil
}

func TestAdminCancel_SlotLockComesBeforeTheReReadAndWritesHistoryAndNotification(t *testing.T) {
	f := rsvCancelFake(entity.ReservationActive)
	if err := rsvService(f, rsvNow).Cancel(context.Background(), rsvAdministrator, rsvOwnID); err != nil {
		t.Fatal(err)
	}
	if want := []string{"slotOfAny", "lock", "rereadAny", "cancelByAdmin", "history", "notify"}; !slices.Equal(f.calls, want) {
		t.Fatalf("呼びの順 = %v, want %v", f.calls, want)
	}
	h := f.history[0]
	if len(f.history) != 1 || h.ReservationID != 100 || h.From == nil || *h.From != entity.ReservationActive ||
		h.To != entity.ReservationCancelledByAdmin || h.ActorUserID != rsvAdministrator.UserID || !h.At.Equal(rsvNow) {
		t.Fatalf("履歴 = %+v", f.history)
	}
	if f.saved.Status != entity.ReservationCancelledByAdmin || f.saved.SlotID != 7 || f.saved.UserID != rsvUser.UserID {
		t.Fatalf("行 = %+v", f.saved)
	}
}

func TestAdminCancel_UnknownReservationIs404(t *testing.T) {
	f := rsvCancelFake(entity.ReservationActive)
	err := rsvService(f, rsvNow).Cancel(context.Background(), rsvAdministrator, "88888888-8888-4888-8888-888888888888")
	if !errors.Is(err, usecase.ErrNotFound) || !slices.Equal(f.calls, []string{"slotOfAny"}) {
		t.Fatalf("err=%v calls=%v, want ErrNotFound and only the lookup", err, f.calls)
	}
}

func TestAdminCancel_CancelledReservationIsInvalidStateTransition(t *testing.T) {
	for _, status := range []entity.ReservationStatus{entity.ReservationCancelledByUser, entity.ReservationCancelledByAdmin} {
		f := rsvCancelFake(status)
		err := rsvService(f, rsvNow).Cancel(context.Background(), rsvAdministrator, rsvOwnID)
		if !usecase.IsBusiness(err, usecase.CodeInvalidStateTransition) || len(f.history) != 0 ||
			slices.Contains(f.calls, "cancelByAdmin") || slices.Contains(f.calls, "notify") {
			t.Errorf("%s: err=%v calls=%v, want invalid-state-transition and no write", status, err, f.calls)
		}
	}
}

// 代理取消には 24 時間前の期限を掛けない。開始の後でも取り消せる。
func TestAdminCancel_HasNoDeadline(t *testing.T) {
	start := rsvNow.Add(48 * time.Hour) // rsvSlot の開始
	for _, now := range []time.Time{start.Add(-24 * time.Hour), start.Add(-time.Second), start.Add(time.Hour)} {
		f := rsvCancelFake(entity.ReservationActive)
		if err := rsvService(f, now).Cancel(context.Background(), rsvAdministrator, rsvOwnID); err != nil || len(f.history) != 1 {
			t.Errorf("%s: err=%v 履歴 %d, want 成功", now, err, len(f.history))
		}
	}
}
