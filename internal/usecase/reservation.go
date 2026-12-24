package usecase

import (
	"context"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
)

// ReservationHistory は、予約の状態の変化 1 回分。予約の状態が変わるたびに、同じトランザクションで 1 行足す。
type ReservationHistory struct {
	ReservationID int64
	From          *entity.ReservationStatus // nil は新規の予約
	To            entity.ReservationStatus
	ActorUserID   int64
	At            time.Time
}

// ReservationView は、予約と、その枠の要約の元になる枠。
type ReservationView struct {
	Reservation entity.Reservation
	Slot        entity.Slot
}

// ReservationTx は、トランザクションの中で使う予約の操作。取消が枠を見つける読み(SlotOfOwnReservation と
// SlotOfReservation)を除き、どれも LockedSlot を受けるので、枠の行のロックより前に予約の行の状態を読んだり、
// 行を書いたりすることはできない。
type ReservationTx interface {
	// SlotOfOwnReservation は、userID の予約 reservationPublicID の枠の public_id を返す。無ければ(他人の予約を含む)ok=false。
	// 取消は予約の id から入るので、枠の行のロックの前に呼ぶ。行のロックを取らない普通の読みで、
	// 返すのは枠の public_id だけ。判断は、枠の行をロックした後に予約の行を読み直して行う。
	SlotOfOwnReservation(ctx context.Context, userID int64, reservationPublicID string) (slotPublicID string, ok bool, err error)
	// FindByPublicID は、ロックした枠 s にある userID の予約 reservationPublicID の行を返す。無ければ ok=false。
	FindByPublicID(ctx context.Context, s LockedSlot, userID int64, reservationPublicID string) (r entity.Reservation, ok bool, err error)
	// CancelByUser は、有効な予約の行を本人取消にし、updated_at を at にする。ロックした枠の有効な行でなければ誤りにする。
	CancelByUser(ctx context.Context, s LockedSlot, r entity.Reservation, at time.Time) error
	// FindByUser は、枠の中の userID の予約の行(取消済みを含む)を返す。無ければ ok=false。
	FindByUser(ctx context.Context, s LockedSlot, userID int64) (r entity.Reservation, ok bool, err error)
	// CountActive は、枠の有効な予約の数を数える。
	CountActive(ctx context.Context, s LockedSlot) (int, error)
	// Insert は新しい予約の行を入れ、ID を埋めて返す。(slot_id, user_id) の重複は already-reserved にする。
	Insert(ctx context.Context, s LockedSlot, r entity.Reservation) (entity.Reservation, error)
	// Reactivate は、取り消し済みの行を有効に戻し、created_at と updated_at を at にする。
	Reactivate(ctx context.Context, s LockedSlot, r entity.Reservation, at time.Time) error
	// AddHistory は履歴を 1 行足す。h.ReservationID の予約の行が、ロックした枠 s の行でなければ誤りにする。
	AddHistory(ctx context.Context, s LockedSlot, h ReservationHistory) error
	// SlotOfReservation は、持ち主を問わず予約 reservationPublicID の枠の public_id を返す(代理取消が使う)。無ければ ok=false。
	// SlotOfOwnReservation と同じく、行のロックを取らない普通の読みで、返すのは枠の public_id だけ。
	SlotOfReservation(ctx context.Context, reservationPublicID string) (slotPublicID string, ok bool, err error)
	// FindInSlot は、ロックした枠 s にある予約 reservationPublicID の行を、持ち主を問わず返す。無ければ ok=false。
	FindInSlot(ctx context.Context, s LockedSlot, reservationPublicID string) (r entity.Reservation, ok bool, err error)
	// CancelByAdmin は、有効な予約の行を代理取消にし、updated_at を at にする。ロックした枠の有効な行でなければ誤りにする。
	CancelByAdmin(ctx context.Context, s LockedSlot, r entity.Reservation, at time.Time) error
	// AddCancelNotification は、予約 reservationID の利用者あての代理取消の通知待ちを 1 行足す(状態は待ち、試行回数は 0、
	// 次の送信時刻は at)。予約の行が、ロックした枠 s の行でなければ誤りにする。
	AddCancelNotification(ctx context.Context, s LockedSlot, reservationID int64, at time.Time) error
}

// ReservationService は予約と再予約の業務規則を持つ。
type ReservationService struct {
	tx    TxRunner
	clock Clock
	newID func() string
}

// NewReservationService は ReservationService を作る。
func NewReservationService(tx TxRunner, clock Clock, newID func() string) *ReservationService {
	return &ReservationService{tx: tx, clock: clock, newID: newID}
}

// Reserve は、枠 slotPublicID への予約を作る。本人取消済みの行があれば、新しい行を作らず有効に戻す(再予約)。
//
// 判定の順(R11): 管理者なら 403(DB を引く前)→ 枠が無い・下書きなら 404 → 枠のロックの後に、
// 閉じた枠(slot-not-reservable)→ 締切(reservation-deadline-passed)→ 自分の予約の行
// (有効なら already-reserved・代理取消なら rebooking-not-allowed)→ 定員(capacity-exceeded)。
func (s *ReservationService) Reserve(ctx context.Context, actor Actor, slotPublicID string) (ReservationView, error) {
	if actor.IsAdmin {
		return ReservationView{}, ErrForbidden
	}
	var out ReservationView
	err := s.tx.WithinTx(ctx, func(ctx context.Context, tx Tx) error {
		locked, err := tx.Slots().LockByPublicID(ctx, slotPublicID) // 最初に枠の行をロックする
		if err != nil {
			return err
		}
		slot := locked.Slot
		if slot.Status == entity.SlotDraft {
			return ErrNotFound
		}
		if slot.Status == entity.SlotClosed {
			return Business(CodeSlotNotReservable, "閉じた枠は予約できない")
		}
		now := s.clock.Now()
		if !now.Before(slot.ReservationDeadlineAt) { // 締切ちょうどは締切後(R4)
			return Business(CodeReservationDeadlinePassed, "予約の締切を過ぎている")
		}
		// 保存と応答には秒へ切り捨てた時刻を使う。DATETIME は秒までで、秒未満を付けて書くと丸まるため、そのままでは
		// 後の読みと値が違い、締切の直前の予約が締切ちょうどで残る。締切の判定は、切り捨てる前の now で終えている。
		at := normalize(now)
		own, found, err := tx.Reservations().FindByUser(ctx, locked, actor.UserID)
		if err != nil {
			return err
		}
		if found {
			switch own.Status {
			case entity.ReservationActive:
				return Business(CodeAlreadyReserved, "この枠はすでに予約している")
			case entity.ReservationCancelledByAdmin:
				return Business(CodeRebookingNotAllowed, "代理取消された枠は再予約できない")
			}
		}
		active, err := tx.Reservations().CountActive(ctx, locked) // ロックの後、同じトランザクションの中で数える
		if err != nil {
			return err
		}
		if active >= slot.Capacity {
			return Business(CodeCapacityExceeded, "定員に達している")
		}
		if found { // 本人取消済み: 同じ行を有効に戻す
			from := own.Status
			if err := tx.Reservations().Reactivate(ctx, locked, own, at); err != nil {
				return err
			}
			own.Status, own.CreatedAt, own.UpdatedAt = entity.ReservationActive, at, at
			if err := tx.Reservations().AddHistory(ctx, locked, ReservationHistory{ReservationID: own.ID, From: &from, To: entity.ReservationActive, ActorUserID: actor.UserID, At: at}); err != nil {
				return err
			}
			out = ReservationView{Reservation: own, Slot: slot}
			return nil
		}
		saved, err := tx.Reservations().Insert(ctx, locked, entity.Reservation{
			PublicID: s.newID(), SlotID: slot.ID, UserID: actor.UserID, Status: entity.ReservationActive, CreatedAt: at, UpdatedAt: at,
		})
		if err != nil {
			return err
		}
		if err := tx.Reservations().AddHistory(ctx, locked, ReservationHistory{ReservationID: saved.ID, To: entity.ReservationActive, ActorUserID: actor.UserID, At: at}); err != nil {
			return err
		}
		out = ReservationView{Reservation: saved, Slot: slot}
		return nil
	})
	if err != nil {
		return ReservationView{}, err
	}
	return out, nil
}
