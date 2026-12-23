package usecase_test

import (
	"context"
	"errors"
	"testing"

	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// 予約の読みの業務規則の単体試験。DB は使わず、保存先に何が渡るか(渡らないか)を偽物で見る。

type rsvStoreFake struct {
	calls                []string
	owner                *int64
	found, slotFound     bool
	gotLimit, gotOffset  int
	gotUserID, gotSlotID int64
}

func (f *rsvStoreFake) FindView(_ context.Context, _ string, owner *int64) (usecase.ReservationView, bool, error) {
	f.calls, f.owner = append(f.calls, "find"), owner
	return usecase.ReservationView{}, f.found, nil
}

func (f *rsvStoreFake) ListByUser(_ context.Context, userID int64, limit, offset int) ([]usecase.ReservationView, error) {
	f.calls, f.gotUserID, f.gotLimit, f.gotOffset = append(f.calls, "listByUser"), userID, limit, offset
	return []usecase.ReservationView{}, nil
}

func (f *rsvStoreFake) SlotID(context.Context, string) (int64, bool, error) {
	f.calls = append(f.calls, "slotID")
	return 7, f.slotFound, nil
}

func (f *rsvStoreFake) ListBySlot(_ context.Context, slotID int64, limit, offset int) ([]usecase.SlotReservation, error) {
	f.calls, f.gotSlotID, f.gotLimit, f.gotOffset = append(f.calls, "listBySlot"), slotID, limit, offset
	return []usecase.SlotReservation{}, nil
}

var rsvAdmin = usecase.Actor{UserID: 1, IsAdmin: true}

func intp(n int) *int { return &n }

func TestListMine_AdminIsForbiddenBeforeAnyDBCall(t *testing.T) {
	f := &rsvStoreFake{}
	_, err := usecase.NewReservationQueryService(f).ListMine(context.Background(), rsvAdmin, usecase.PageInput{Limit: intp(0)})
	if !errors.Is(err, usecase.ErrForbidden) || len(f.calls) != 0 {
		t.Fatalf("err=%v calls=%v, want ErrForbidden and no DB call", err, f.calls)
	}
}

func TestListForSlot_UserIsForbiddenBeforeAnyDBCall(t *testing.T) {
	f := &rsvStoreFake{slotFound: true}
	_, err := usecase.NewReservationQueryService(f).ListForSlot(context.Background(), rsvUser, "x", usecase.PageInput{Limit: intp(0)})
	if !errors.Is(err, usecase.ErrForbidden) || len(f.calls) != 0 {
		t.Fatalf("err=%v calls=%v, want ErrForbidden and no DB call", err, f.calls)
	}
}

func TestListForSlot_UnknownSlotIs404AndListsNothing(t *testing.T) {
	f := &rsvStoreFake{}
	_, err := usecase.NewReservationQueryService(f).ListForSlot(context.Background(), rsvAdmin, "x", usecase.PageInput{})
	if !errors.Is(err, usecase.ErrNotFound) || len(f.calls) != 1 {
		t.Fatalf("err=%v calls=%v, want ErrNotFound after the lookup of the slot only", err, f.calls)
	}
}

func TestReservationGet_UserSeesOnlyOwnAndAdminSeesAll(t *testing.T) {
	f := &rsvStoreFake{found: true}
	s := usecase.NewReservationQueryService(f)
	if _, err := s.Get(context.Background(), rsvUser, "x"); err != nil || f.owner == nil || *f.owner != rsvUser.UserID {
		t.Fatalf("利用者: err=%v owner=%v, want owner=%d", err, f.owner, rsvUser.UserID)
	}
	if _, err := s.Get(context.Background(), rsvAdmin, "x"); err != nil || f.owner != nil {
		t.Fatalf("管理者: err=%v owner=%v, want 絞りなし", err, f.owner)
	}
	f.found = false
	if _, err := s.Get(context.Background(), rsvUser, "x"); !errors.Is(err, usecase.ErrNotFound) {
		t.Fatalf("無い予約: err=%v, want ErrNotFound", err)
	}
}

func TestReservationLists_PageDefaultsAndRange(t *testing.T) {
	lists := map[string]func(*usecase.ReservationQueryService, usecase.PageInput) (int, int, error){
		"自分の一覧": func(s *usecase.ReservationQueryService, in usecase.PageInput) (int, int, error) {
			p, err := s.ListMine(context.Background(), rsvUser, in)
			return p.Limit, p.Offset, err
		},
		"枠の一覧": func(s *usecase.ReservationQueryService, in usecase.PageInput) (int, int, error) {
			p, err := s.ListForSlot(context.Background(), rsvAdmin, "x", in)
			return p.Limit, p.Offset, err
		},
	}
	for name, list := range lists {
		for _, c := range []struct {
			in            usecase.PageInput
			limit, offset int
		}{
			{usecase.PageInput{}, 20, 0},
			{usecase.PageInput{Limit: intp(1), Offset: intp(3)}, 1, 3},
			{usecase.PageInput{Limit: intp(100)}, 100, 0},
		} {
			f := &rsvStoreFake{slotFound: true}
			limit, offset, err := list(usecase.NewReservationQueryService(f), c.in)
			if err != nil || limit != c.limit || offset != c.offset || f.gotLimit != c.limit || f.gotOffset != c.offset {
				t.Errorf("%s: limit=%d offset=%d 保存先へ %d・%d err=%v, want %d・%d", name, limit, offset, f.gotLimit, f.gotOffset, err, c.limit, c.offset)
			}
		}
		for _, in := range []usecase.PageInput{{Limit: intp(0)}, {Limit: intp(101)}, {Offset: intp(-1)}} {
			f := &rsvStoreFake{slotFound: true}
			_, _, err := list(usecase.NewReservationQueryService(f), in)
			var ve *usecase.ValidationError
			if !errors.As(err, &ve) || len(f.calls) != 0 {
				t.Errorf("%s: err=%v calls=%v, want ValidationError and no DB call", name, err, f.calls)
			}
		}
	}
}
