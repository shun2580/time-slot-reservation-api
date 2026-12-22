package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// MySQL のエラー番号。
const (
	mysqlErrDuplicateEntry = 1062 // UNIQUE 違反
	mysqlErrLockWait       = 1205 // ロックの待ちの時間切れ
	mysqlErrDeadlock       = 1213 // デッドロックで中断された
)

// ReservationRepository は reservations 表と reservation_histories 表への永続化を担う。
// トランザクションの中(*sql.Tx)で使い、枠の行のロックの後にだけ呼ばれる(どのメソッドも LockedSlot を受ける)。
type ReservationRepository struct {
	db DBTX
}

// NewReservationRepository は ReservationRepository を作る。
func NewReservationRepository(db DBTX) *ReservationRepository { return &ReservationRepository{db: db} }

const reservationColumns = `id, public_id, slot_id, user_id, status, created_at, updated_at`

func scanReservation(row rowScanner) (entity.Reservation, error) {
	var r entity.Reservation
	var status string
	if err := row.Scan(&r.ID, &r.PublicID, &r.SlotID, &r.UserID, &status, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return entity.Reservation{}, err
	}
	r.Status = entity.ReservationStatus(status)
	return r, nil
}

// FindByUser は、枠の中の userID の予約の行(取消済みを含む)を返す。
func (r *ReservationRepository) FindByUser(ctx context.Context, s usecase.LockedSlot, userID int64) (entity.Reservation, bool, error) {
	res, err := scanReservation(r.db.QueryRowContext(ctx,
		`SELECT `+reservationColumns+` FROM reservations WHERE slot_id = ? AND user_id = ?`, s.Slot.ID, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return entity.Reservation{}, false, nil
	}
	if err != nil {
		return entity.Reservation{}, false, fmt.Errorf("reservations の取得に失敗: %w", err)
	}
	return res, true, nil
}

// CountActive は、枠の有効な予約の数(remainingSelect と同じ意味: status = 'active')。
func (r *ReservationRepository) CountActive(ctx context.Context, s usecase.LockedSlot) (int, error) {
	var n int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM reservations WHERE slot_id = ? AND status = 'active'`, s.Slot.ID).Scan(&n); err != nil {
		return 0, fmt.Errorf("reservations の件数に失敗: %w", err)
	}
	return n, nil
}

// Insert は予約の行を入れる。(slot_id, user_id) の重複は、生の UNIQUE 違反でなく already-reserved にする(最後の防壁)。
func (r *ReservationRepository) Insert(ctx context.Context, s usecase.LockedSlot, in entity.Reservation) (entity.Reservation, error) {
	res, err := r.db.ExecContext(ctx,
		`INSERT INTO reservations (public_id, slot_id, user_id, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		in.PublicID, s.Slot.ID, in.UserID, string(in.Status), in.CreatedAt, in.UpdatedAt)
	if err != nil {
		var me *mysql.MySQLError
		if errors.As(err, &me) && me.Number == mysqlErrDuplicateEntry {
			return entity.Reservation{}, usecase.Business(usecase.CodeAlreadyReserved, "この枠はすでに予約している")
		}
		return entity.Reservation{}, fmt.Errorf("reservations への挿入に失敗: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return entity.Reservation{}, fmt.Errorf("reservations の id を得られない: %w", err)
	}
	in.ID, in.SlotID = id, s.Slot.ID
	return in, nil
}

// Reactivate は、取り消し済みの行を有効に戻す。slot_id と user_id は変えない。
func (r *ReservationRepository) Reactivate(ctx context.Context, s usecase.LockedSlot, res entity.Reservation, at time.Time) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE reservations SET status = 'active', created_at = ?, updated_at = ? WHERE id = ? AND slot_id = ?`,
		at, at, res.ID, s.Slot.ID)
	if err != nil {
		return fmt.Errorf("reservations の更新に失敗: %w", err)
	}
	return nil
}

// AddHistory は履歴を 1 行足す。履歴は、ロックした枠 s の予約の行にだけ足せる(予約の行を id と slot_id で引いて入れ、
// 入った行がちょうど 1 でなければ、何も足さずに誤りを返す)。
func (r *ReservationRepository) AddHistory(ctx context.Context, s usecase.LockedSlot, h usecase.ReservationHistory) error {
	var from any
	if h.From != nil {
		from = string(*h.From)
	}
	res, err := r.db.ExecContext(ctx,
		`INSERT INTO reservation_histories (reservation_id, from_status, to_status, actor_user_id, occurred_at)
SELECT id, ?, ?, ?, ? FROM reservations WHERE id = ? AND slot_id = ?`,
		from, string(h.To), h.ActorUserID, h.At, h.ReservationID, s.Slot.ID)
	if err != nil {
		return fmt.Errorf("reservation_histories への挿入に失敗: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("reservation_histories の挿入の行数を得られない: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("reservation_histories: 予約 %d はロックした枠 %d の行でない(入った行 %d)", h.ReservationID, s.Slot.ID, n)
	}
	return nil
}

// unavailableOrSame は、ロックの待ちの時間切れ・デッドロックを usecase.ErrUnavailable に写す。他の error はそのまま返す。
func unavailableOrSame(err error) error {
	var me *mysql.MySQLError
	if errors.As(err, &me) && (me.Number == mysqlErrLockWait || me.Number == mysqlErrDeadlock) {
		return fmt.Errorf("%w (mysql %d)", usecase.ErrUnavailable, me.Number)
	}
	return err
}

var _ usecase.ReservationTx = (*ReservationRepository)(nil)
