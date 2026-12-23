package usecase

import (
	"context"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
)

// cancellationNotice は、本人取消の期限。枠の開始のこの時間より前だけ取り消せる(ちょうどは取り消せない)。
const cancellationNotice = 24 * time.Hour

// Cancel は、利用者が自分の予約 reservationPublicID を取り消す(本人取消)。行は消さず、状態を変えて履歴を 1 行足す。
//
// 取消は予約の id から入るので、予約から枠を引き、枠の行をロックし、ロックの後に予約の行を読み直して判断する
// (仕様「同時実行」)。管理者なら 403(DB を引く前。代理取消は第2段階)、無い予約と他人の予約は 404。
// 読み直した行は、状態(取消済みは 422 invalid-state-transition)→ 期限の順で判定する(仕様の R11)。
func (s *ReservationService) Cancel(ctx context.Context, actor Actor, reservationPublicID string) error {
	if actor.IsAdmin {
		return ErrForbidden
	}
	return s.tx.WithinTx(ctx, func(ctx context.Context, tx Tx) error {
		slotPublicID, found, err := tx.Reservations().SlotOfOwnReservation(ctx, actor.UserID, reservationPublicID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		locked, err := tx.Slots().LockByPublicID(ctx, slotPublicID) // 予約の行の判断と書きより前に、枠の行をロックする
		if err != nil {
			return err
		}
		own, found, err := tx.Reservations().FindByPublicID(ctx, locked, actor.UserID, reservationPublicID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if own.Status != entity.ReservationActive {
			return Business(CodeInvalidStateTransition, "取り消し済みの予約は取り消せない")
		}
		now := s.clock.Now()
		if !now.Before(locked.Slot.StartAt.Add(-cancellationNotice)) {
			return Business(CodeCancellationDeadlinePassed, "取消の期限(開始の24時間前)を過ぎている")
		}
		if err := tx.Reservations().CancelByUser(ctx, locked, own, now); err != nil {
			return err
		}
		from := own.Status
		return tx.Reservations().AddHistory(ctx, locked, ReservationHistory{ReservationID: own.ID, From: &from, To: entity.ReservationCancelledByUser, ActorUserID: actor.UserID, At: now})
	})
}
