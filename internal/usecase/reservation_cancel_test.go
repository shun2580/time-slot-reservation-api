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

// 本人取消の業務規則の単体試験。予約の試験と同じ偽の repository(rsvFake)に、取消で使う 3 つを足して使う。

const rsvOwnID = "44444444-4444-4444-8444-444444444444"

func (f *rsvFake) SlotOfOwnReservation(_ context.Context, userID int64, id string) (string, bool, error) {
	f.calls = append(f.calls, "slotOf")
	if f.own == nil || f.own.PublicID != id || f.own.UserID != userID {
		return "", false, nil
	}
	return f.slot.PublicID, true, nil
}

func (f *rsvFake) FindByPublicID(_ context.Context, _ usecase.LockedSlot, userID int64, id string) (entity.Reservation, bool, error) {
	f.calls = append(f.calls, "reread")
	if f.own == nil || f.own.PublicID != id || f.own.UserID != userID {
		return entity.Reservation{}, false, nil
	}
	return *f.own, true, nil
}

func (f *rsvFake) CancelByUser(_ context.Context, _ usecase.LockedSlot, r entity.Reservation, at time.Time) error {
	f.calls = append(f.calls, "cancel")
	r.Status, r.UpdatedAt = entity.ReservationCancelledByUser, at
	f.saved = r
	return nil
}

// rsvCancelFake は、開始が rsvNow の 48 時間後の枠と、rsvUser の予約 1 行を持つ偽物。
func rsvCancelFake(status entity.ReservationStatus) *rsvFake {
	return &rsvFake{
		slot: rsvSlot(entity.SlotPublished, 5, rsvNow.Add(time.Hour)),
		own: &entity.Reservation{ID: 100, PublicID: rsvOwnID, SlotID: 7, UserID: rsvUser.UserID, Status: status,
			CreatedAt: rsvNow, UpdatedAt: rsvNow},
	}
}

func TestCancel_AdminIsForbiddenBeforeAnyDBCall(t *testing.T) {
	f := rsvCancelFake(entity.ReservationActive)
	err := rsvService(f, rsvNow).Cancel(context.Background(), usecase.Actor{UserID: rsvUser.UserID, IsAdmin: true}, rsvOwnID)
	if !errors.Is(err, usecase.ErrForbidden) || len(f.calls) != 0 {
		t.Fatalf("err=%v calls=%v, want ErrForbidden and no DB call", err, f.calls)
	}
}

func TestCancel_SlotLockComesBeforeTheReReadAndWritesHistory(t *testing.T) {
	f := rsvCancelFake(entity.ReservationActive)
	if err := rsvService(f, rsvNow).Cancel(context.Background(), rsvUser, rsvOwnID); err != nil {
		t.Fatal(err)
	}
	if want := []string{"slotOf", "lock", "reread", "cancel", "history"}; !slices.Equal(f.calls, want) {
		t.Fatalf("呼びの順 = %v, want %v", f.calls, want)
	}
	h := f.history[0]
	if len(f.history) != 1 || h.ReservationID != 100 || h.From == nil || *h.From != entity.ReservationActive ||
		h.To != entity.ReservationCancelledByUser || h.ActorUserID != rsvUser.UserID || !h.At.Equal(rsvNow) {
		t.Fatalf("履歴 = %+v", f.history)
	}
	if f.saved.Status != entity.ReservationCancelledByUser || f.saved.SlotID != 7 {
		t.Fatalf("行 = %+v", f.saved)
	}
}

func TestCancel_UnknownAndOthersReservationAre404(t *testing.T) {
	for name, c := range map[string]struct {
		actor usecase.Actor
		id    string
	}{
		"無い予約":  {rsvUser, "88888888-8888-4888-8888-888888888888"},
		"他人の予約": {usecase.Actor{UserID: rsvUser.UserID + 1}, rsvOwnID},
	} {
		f := rsvCancelFake(entity.ReservationActive)
		err := rsvService(f, rsvNow).Cancel(context.Background(), c.actor, c.id)
		if !errors.Is(err, usecase.ErrNotFound) || !slices.Equal(f.calls, []string{"slotOf"}) {
			t.Errorf("%s: err=%v calls=%v, want ErrNotFound and only the lookup", name, err, f.calls)
		}
	}
}

// 期限は「開始の 24 時間前より前」。ちょうど 24 時間前は取り消せない。
func TestCancel_DeadlineIs24HoursBeforeStart(t *testing.T) {
	start := rsvNow.Add(48 * time.Hour) // rsvSlot の開始
	for _, c := range []struct {
		name string
		now  time.Time
		ok   bool
	}{
		{"24 時間と 1 秒前", start.Add(-24*time.Hour - time.Second), true},
		{"ちょうど 24 時間前", start.Add(-24 * time.Hour), false},
		{"23 時間 59 分前", start.Add(-23*time.Hour - 59*time.Minute), false},
		{"開始の後", start.Add(time.Second), false},
	} {
		f := rsvCancelFake(entity.ReservationActive)
		err := rsvService(f, c.now).Cancel(context.Background(), rsvUser, rsvOwnID)
		if c.ok {
			if err != nil || len(f.history) != 1 {
				t.Errorf("%s: err=%v 履歴 %d, want 成功", c.name, err, len(f.history))
			}
			continue
		}
		if !usecase.IsBusiness(err, usecase.CodeCancellationDeadlinePassed) || len(f.history) != 0 || slices.Contains(f.calls, "cancel") {
			t.Errorf("%s: err=%v calls=%v, want cancellation-deadline-passed and no write", c.name, err, f.calls)
		}
	}
}

// 取消済み(本人・代理)の予約の取消は invalid-state-transition。期限より前の場面だけを見る。
func TestCancel_CancelledReservationIsInvalidStateTransition(t *testing.T) {
	for _, status := range []entity.ReservationStatus{entity.ReservationCancelledByUser, entity.ReservationCancelledByAdmin} {
		f := rsvCancelFake(status)
		err := rsvService(f, rsvNow).Cancel(context.Background(), rsvUser, rsvOwnID)
		if !usecase.IsBusiness(err, usecase.CodeInvalidStateTransition) || len(f.history) != 0 || slices.Contains(f.calls, "cancel") {
			t.Errorf("%s: err=%v calls=%v, want invalid-state-transition and no write", status, err, f.calls)
		}
	}
}

// 取消済みで期限も過ぎた予約の取消は、状態を先に判定して invalid-state-transition(仕様の R11)。
func TestCancel_CancelledReservationPastDeadlineIsInvalidStateTransition(t *testing.T) {
	start := rsvNow.Add(48 * time.Hour) // rsvSlot の開始
	for _, status := range []entity.ReservationStatus{entity.ReservationCancelledByUser, entity.ReservationCancelledByAdmin} {
		for _, now := range []time.Time{start.Add(-24 * time.Hour), start.Add(time.Second)} {
			f := rsvCancelFake(status)
			err := rsvService(f, now).Cancel(context.Background(), rsvUser, rsvOwnID)
			if !usecase.IsBusiness(err, usecase.CodeInvalidStateTransition) || len(f.history) != 0 || slices.Contains(f.calls, "cancel") {
				t.Errorf("%s(%s): err=%v calls=%v, want invalid-state-transition and no write", status, now, err, f.calls)
			}
		}
	}
}
