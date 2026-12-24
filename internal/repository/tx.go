package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// TxManager は usecase.TxRunner を満たし、トランザクションを張る。
type TxManager struct {
	db *sql.DB
}

// NewTxManager は TxManager を作る。
func NewTxManager(db *sql.DB) *TxManager { return &TxManager{db: db} }

// WithinTx は、READ COMMITTED のトランザクションで fn を実行する。
//
// READ COMMITTED にする理由: 枠を FOR UPDATE でロックした「後」に有効な予約を数える(定員の判定)とき、
// 各文が最新の確定済みの行を読むようにするため。REPEATABLE READ(MySQL の既定)では、
// ロックの前に通常の SELECT を1回でも挟むとスナップショットが古くなり、定員超過をすり抜けうる。
func (m *TxManager) WithinTx(ctx context.Context, fn func(ctx context.Context, tx usecase.Tx) error) (err error) {
	sqlTx, err := m.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("トランザクションを開始できない: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = sqlTx.Rollback()
			panic(p)
		}
		if err != nil {
			_ = sqlTx.Rollback()
		}
	}()

	if err = fn(ctx, txScope{slots: NewSlotRepository(sqlTx), reservations: NewReservationRepository(sqlTx)}); err != nil {
		return unavailableOrSame(err) // ロックの待ちの時間切れとデッドロックだけ ErrUnavailable に写す。他は包み直さない
	}
	if err = sqlTx.Commit(); err != nil {
		// 最後の文と COMMIT の間で期限が切れると、database/sql が先に取引を戻して ErrTxDone を返す。
		// COMMIT は送られておらず行は残らないので、期限切れの error として返す。
		if errors.Is(err, sql.ErrTxDone) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("%w (%w)", context.DeadlineExceeded, err)
		}
		return fmt.Errorf("コミットできない: %w", unavailableOrSame(err))
	}
	return nil
}

// txScope は usecase.Tx の実装。同じトランザクションに束ねた repository を返す。
type txScope struct {
	slots        *SlotRepository
	reservations *ReservationRepository
}

func (t txScope) Slots() usecase.SlotTx               { return t.slots }
func (t txScope) Reservations() usecase.ReservationTx { return t.reservations }
