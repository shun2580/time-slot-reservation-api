package usecase

import (
	"context"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
)

// cancellationNotice は、本人取消の期限。枠の開始のこの時間より前だけ取り消せる(ちょうどは取り消せない)。
const cancellationNotice = 24 * time.Hour

// Cancel は、予約 reservationPublicID を取り消す。呼んだ人のロール(管理者か)だけで、代理取消と本人取消に分ける。
// どちらも行は消さず、状態を変えて履歴を 1 行足す。
//
// 取消は予約の id から入るので、予約から枠を引き、枠の行をロックし、ロックの後に予約の行を読み直して判断する
// (仕様「同時実行」)。本人取消は、無い予約と他人の予約が 404 で、読み直した行を、状態(取消済みは 422
// invalid-state-transition)→ 期限の順で判定する(仕様の R11)。代理取消は cancelByAdmin。
func (s *ReservationService) Cancel(ctx context.Context, actor Actor, reservationPublicID string) error {
	if actor.IsAdmin {
		return s.cancelByAdmin(ctx, actor, reservationPublicID)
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
		at := normalize(now) // 保存する時刻は秒へ切り捨てる(丸まると期限ちょうどで残り得る)。期限の判定は now で終えている
		if err := tx.Reservations().CancelByUser(ctx, locked, own, at); err != nil {
			return err
		}
		from := own.Status
		return tx.Reservations().AddHistory(ctx, locked, ReservationHistory{ReservationID: own.ID, From: &from, To: entity.ReservationCancelledByUser, ActorUserID: actor.UserID, At: at})
	})
}

// cancelByAdmin は代理取消。持ち主を問わず予約を引き、無ければ 404、有効でなければ 422 invalid-state-transition。
// 本人取消の 24 時間前の期限は掛けない。状態の変更・履歴・通知待ちの行は、同じトランザクションで書く。
// メールは送信処理が commit の後に送るので、ここでは何も送らない。
func (s *ReservationService) cancelByAdmin(ctx context.Context, actor Actor, reservationPublicID string) error {
	return s.tx.WithinTx(ctx, func(ctx context.Context, tx Tx) error {
		slotPublicID, found, err := tx.Reservations().SlotOfReservation(ctx, reservationPublicID)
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
		target, found, err := tx.Reservations().FindInSlot(ctx, locked, reservationPublicID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if target.Status != entity.ReservationActive {
			return Business(CodeInvalidStateTransition, "取り消し済みの予約は取り消せない")
		}
		at := normalize(s.clock.Now()) // 秒へ切り捨てる(通知の次の送信時刻が、取消より後にならないように)
		if err := tx.Reservations().CancelByAdmin(ctx, locked, target, at); err != nil {
			return err
		}
		from := target.Status
		if err := tx.Reservations().AddHistory(ctx, locked, ReservationHistory{ReservationID: target.ID, From: &from, To: entity.ReservationCancelledByAdmin, ActorUserID: actor.UserID, At: at}); err != nil {
			return err
		}
		return tx.Reservations().AddCancelNotification(ctx, locked, target.ID, at)
	})
}
