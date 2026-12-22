package usecase_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// 予約・再予約の業務規則の単体試験。DB は使わず、呼ばれた順と判定の順を偽の repository で見る。

var rsvNow = time.Date(2026, 11, 1, 9, 0, 0, 0, entity.JST)

type rsvFake struct {
	calls   []string
	slot    entity.Slot
	own     *entity.Reservation
	active  int
	history []usecase.ReservationHistory
	saved   entity.Reservation
}

func (f *rsvFake) WithinTx(ctx context.Context, fn func(context.Context, usecase.Tx) error) error {
	return fn(ctx, f)
}
func (f *rsvFake) Slots() usecase.SlotTx               { return f }
func (f *rsvFake) Reservations() usecase.ReservationTx { return f }

func (f *rsvFake) LockByPublicID(_ context.Context, id string) (usecase.LockedSlot, error) {
	f.calls = append(f.calls, "lock")
	if id != f.slot.PublicID {
		return usecase.LockedSlot{}, usecase.ErrNotFound
	}
	return usecase.LockedSlot{Slot: f.slot}, nil
}
func (f *rsvFake) HasAnyReservation(context.Context, usecase.LockedSlot) (bool, error) {
	panic("使わない")
}
func (f *rsvFake) HasActiveReservation(context.Context, usecase.LockedSlot) (bool, error) {
	panic("使わない")
}
func (f *rsvFake) UpdateFields(context.Context, usecase.LockedSlot, entity.Slot) error {
	panic("使わない")
}
func (f *rsvFake) UpdateStatus(context.Context, usecase.LockedSlot, entity.SlotStatus, time.Time) error {
	panic("使わない")
}
func (f *rsvFake) Delete(context.Context, usecase.LockedSlot) error { panic("使わない") }

func (f *rsvFake) FindByUser(context.Context, usecase.LockedSlot, int64) (entity.Reservation, bool, error) {
	f.calls = append(f.calls, "find")
	if f.own == nil {
		return entity.Reservation{}, false, nil
	}
	return *f.own, true, nil
}
func (f *rsvFake) CountActive(context.Context, usecase.LockedSlot) (int, error) {
	f.calls = append(f.calls, "count")
	return f.active, nil
}
func (f *rsvFake) Insert(_ context.Context, _ usecase.LockedSlot, r entity.Reservation) (entity.Reservation, error) {
	f.calls = append(f.calls, "insert")
	r.ID = 100
	f.saved = r
	return r, nil
}
func (f *rsvFake) Reactivate(_ context.Context, _ usecase.LockedSlot, r entity.Reservation, at time.Time) error {
	f.calls = append(f.calls, "reactivate")
	r.Status, r.CreatedAt, r.UpdatedAt = entity.ReservationActive, at, at
	f.saved = r
	return nil
}
func (f *rsvFake) AddHistory(_ context.Context, _ usecase.LockedSlot, h usecase.ReservationHistory) error {
	f.calls = append(f.calls, "history")
	f.history = append(f.history, h)
	return nil
}

type rsvClock struct{ t time.Time }

func (c rsvClock) Now() time.Time { return c.t }

const rsvSlotID = "22222222-2222-4222-8222-222222222222"

func rsvSlot(status entity.SlotStatus, capacity int, deadline time.Time) entity.Slot {
	return entity.Slot{ID: 7, PublicID: rsvSlotID, Title: "枠", Capacity: capacity, Status: status,
		StartAt: rsvNow.Add(48 * time.Hour), EndAt: rsvNow.Add(49 * time.Hour), ReservationDeadlineAt: deadline}
}

func rsvService(f *rsvFake, now time.Time) *usecase.ReservationService {
	return usecase.NewReservationService(f, rsvClock{now}, func() string { return "33333333-3333-4333-8333-333333333333" })
}

var rsvUser = usecase.Actor{UserID: 5, Sub: "u", IsAdmin: false}

func TestReserve_AdminIsForbiddenBeforeAnyDBCall(t *testing.T) {
	f := &rsvFake{slot: rsvSlot(entity.SlotPublished, 5, rsvNow.Add(time.Hour))}
	_, err := rsvService(f, rsvNow).Reserve(context.Background(), usecase.Actor{UserID: 1, IsAdmin: true}, rsvSlotID)
	if !errors.Is(err, usecase.ErrForbidden) || len(f.calls) != 0 {
		t.Fatalf("err=%v calls=%v, want ErrForbidden and no DB call", err, f.calls)
	}
}

func TestReserve_SlotLockIsTheFirstCallAndNewReservationWritesHistory(t *testing.T) {
	f := &rsvFake{slot: rsvSlot(entity.SlotPublished, 5, rsvNow.Add(time.Hour))}
	v, err := rsvService(f, rsvNow).Reserve(context.Background(), rsvUser, rsvSlotID)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"lock", "find", "count", "insert", "history"}
	if len(f.calls) != len(want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	for i := range want {
		if f.calls[i] != want[i] {
			t.Fatalf("calls = %v, want %v", f.calls, want)
		}
	}
	if v.Reservation.Status != entity.ReservationActive || len(f.history) != 1 || f.history[0].From != nil || f.history[0].To != entity.ReservationActive || f.history[0].ActorUserID != 5 {
		t.Fatalf("view=%+v history=%+v", v, f.history)
	}
}

func TestReserve_UnknownAndDraftSlotAre404(t *testing.T) {
	f := &rsvFake{slot: rsvSlot(entity.SlotDraft, 5, rsvNow.Add(time.Hour))}
	if _, err := rsvService(f, rsvNow).Reserve(context.Background(), rsvUser, rsvSlotID); !errors.Is(err, usecase.ErrNotFound) {
		t.Errorf("draft: err = %v, want ErrNotFound", err)
	}
	if _, err := rsvService(f, rsvNow).Reserve(context.Background(), rsvUser, "44444444-4444-4444-8444-444444444444"); !errors.Is(err, usecase.ErrNotFound) {
		t.Errorf("unknown: err = %v, want ErrNotFound", err)
	}
}

// 仕様 R11 の順: 枠の状態 → 締切 → 自分の予約の行 → 定員。重なる場面は、先に当たる物が返る。
func TestReserve_JudgmentOrder(t *testing.T) {
	past, future := rsvNow.Add(-time.Hour), rsvNow.Add(time.Hour)
	active := &entity.Reservation{ID: 1, Status: entity.ReservationActive}
	byAdmin := &entity.Reservation{ID: 1, Status: entity.ReservationCancelledByAdmin}
	cases := []struct {
		name string
		slot entity.Slot
		own  *entity.Reservation
		full bool
		want usecase.Code
	}{
		{"閉じた枠は、締切後・有効な行・満席より先", rsvSlot(entity.SlotClosed, 1, past), active, true, usecase.CodeSlotNotReservable},
		{"締切後は、有効な行・満席より先", rsvSlot(entity.SlotPublished, 1, past), active, true, usecase.CodeReservationDeadlinePassed},
		{"有効な行は、満席より先", rsvSlot(entity.SlotPublished, 1, future), active, true, usecase.CodeAlreadyReserved},
		{"代理取消の行は、満席より先", rsvSlot(entity.SlotPublished, 1, future), byAdmin, true, usecase.CodeRebookingNotAllowed},
		{"満席", rsvSlot(entity.SlotPublished, 1, future), nil, true, usecase.CodeCapacityExceeded},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &rsvFake{slot: c.slot, own: c.own}
			if c.full {
				f.active = c.slot.Capacity
			}
			_, err := rsvService(f, rsvNow).Reserve(context.Background(), rsvUser, rsvSlotID)
			if !usecase.IsBusiness(err, c.want) {
				t.Fatalf("err = %v, want %s", err, c.want)
			}
			for _, call := range f.calls {
				if call == "insert" || call == "reactivate" || call == "history" {
					t.Errorf("断った呼びが書いた: %v", f.calls)
				}
			}
		})
	}
}

func TestReserve_DeadlineBoundaryIsAfterDeadline(t *testing.T) {
	f := &rsvFake{slot: rsvSlot(entity.SlotPublished, 5, rsvNow)}
	if _, err := rsvService(f, rsvNow).Reserve(context.Background(), rsvUser, rsvSlotID); !usecase.IsBusiness(err, usecase.CodeReservationDeadlinePassed) {
		t.Errorf("締切ちょうど: err = %v, want reservation-deadline-passed", err)
	}
	if _, err := rsvService(f, rsvNow.Add(-time.Second)).Reserve(context.Background(), rsvUser, rsvSlotID); err != nil {
		t.Errorf("締切の 1 秒前: err = %v, want nil", err)
	}
}

func TestReserve_RebookingReactivatesTheSameRowThroughTheSameCapacityCheck(t *testing.T) {
	own := &entity.Reservation{ID: 9, SlotID: 7, UserID: 5, Status: entity.ReservationCancelledByUser, CreatedAt: rsvNow.Add(-72 * time.Hour)}
	f := &rsvFake{slot: rsvSlot(entity.SlotPublished, 1, rsvNow.Add(time.Hour)), own: own, active: 1}
	if _, err := rsvService(f, rsvNow).Reserve(context.Background(), rsvUser, rsvSlotID); !usecase.IsBusiness(err, usecase.CodeCapacityExceeded) {
		t.Fatalf("満席への再予約: err = %v, want capacity-exceeded", err)
	}
	for _, call := range f.calls {
		if call == "insert" || call == "reactivate" || call == "history" {
			t.Fatalf("満席への再予約が書いた: %v", f.calls)
		}
	}
	f = &rsvFake{slot: rsvSlot(entity.SlotPublished, 2, rsvNow.Add(time.Hour)), own: own, active: 1}
	v, err := rsvService(f, rsvNow).Reserve(context.Background(), rsvUser, rsvSlotID)
	if err != nil {
		t.Fatal(err)
	}
	from := entity.ReservationCancelledByUser
	if v.Reservation.ID != 9 || !v.Reservation.CreatedAt.Equal(rsvNow) || len(f.history) != 1 || f.history[0].From == nil || *f.history[0].From != from || f.history[0].To != entity.ReservationActive {
		t.Fatalf("view=%+v history=%+v", v, f.history)
	}
	for _, call := range f.calls {
		if call == "insert" {
			t.Errorf("再予約が新しい行を作った: %v", f.calls)
		}
	}
}
