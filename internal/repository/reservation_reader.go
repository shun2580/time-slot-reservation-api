package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// ReservationReader は、予約を読むだけの repository。*sql.DB で使い、トランザクションを開かず、
// 行のロックを取る句を付けない(読みは、書き込みが握る枠の行を待たない)。
type ReservationReader struct {
	db DBTX
}

// NewReservationReader は ReservationReader を作る。
func NewReservationReader(db DBTX) *ReservationReader { return &ReservationReader{db: db} }

// reservationViewSelect は、予約と枠の要約を JOIN 1 本で読む(予約ごとの追加クエリ=N+1 にしない)。
const reservationViewSelect = `SELECT r.public_id, r.status, r.created_at, s.public_id, s.title, s.start_at, s.end_at
FROM reservations r
JOIN slots s ON s.id = r.slot_id`

func scanReservationView(row rowScanner) (usecase.ReservationView, error) {
	var v usecase.ReservationView
	var status string
	if err := row.Scan(&v.Reservation.PublicID, &status, &v.Reservation.CreatedAt,
		&v.Slot.PublicID, &v.Slot.Title, &v.Slot.StartAt, &v.Slot.EndAt); err != nil {
		return usecase.ReservationView{}, err
	}
	v.Reservation.Status = entity.ReservationStatus(status)
	return v, nil
}

// FindView は public_id の予約を返す。ownerUserID が非 nil なら、その利用者の予約だけを見る。
func (r *ReservationReader) FindView(ctx context.Context, publicID string, ownerUserID *int64) (usecase.ReservationView, bool, error) {
	query := reservationViewSelect + ` WHERE r.public_id = ?`
	args := []any{publicID}
	if ownerUserID != nil {
		query += ` AND r.user_id = ?`
		args = append(args, *ownerUserID)
	}
	v, err := scanReservationView(r.db.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return usecase.ReservationView{}, false, nil
	}
	if err != nil {
		return usecase.ReservationView{}, false, fmt.Errorf("予約の取得に失敗: %w", err)
	}
	return v, true, nil
}

// ListByUser は userID の予約を、枠の開始日時の降順、同じ日時なら予約の id の昇順で返す。
func (r *ReservationReader) ListByUser(ctx context.Context, userID int64, limit, offset int) ([]usecase.ReservationView, error) {
	rows, err := r.db.QueryContext(ctx,
		reservationViewSelect+`
WHERE r.user_id = ?
ORDER BY s.start_at DESC, r.id ASC
LIMIT ? OFFSET ?`, userID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("予約の一覧に失敗: %w", err)
	}
	defer rows.Close()

	items := []usecase.ReservationView{}
	for rows.Next() {
		v, err := scanReservationView(rows)
		if err != nil {
			return nil, fmt.Errorf("予約の読取に失敗: %w", err)
		}
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("予約の読取に失敗: %w", err)
	}
	return items, nil
}

// SlotID は枠の public_id から id を返す。
func (r *ReservationReader) SlotID(ctx context.Context, slotPublicID string) (int64, bool, error) {
	var id int64
	err := r.db.QueryRowContext(ctx, `SELECT id FROM slots WHERE public_id = ?`, slotPublicID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("枠の取得に失敗: %w", err)
	}
	return id, true, nil
}

// ListBySlot は枠の予約を、作成日時の昇順、同じ日時なら予約の id の昇順で返す。利用者は JOIN 1 本で sub にする。
func (r *ReservationReader) ListBySlot(ctx context.Context, slotID int64, limit, offset int) ([]usecase.SlotReservation, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT r.public_id, u.keycloak_sub, r.status, r.created_at
FROM reservations r
JOIN users u ON u.id = r.user_id
WHERE r.slot_id = ?
ORDER BY r.created_at ASC, r.id ASC
LIMIT ? OFFSET ?`, slotID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("枠の予約の一覧に失敗: %w", err)
	}
	defer rows.Close()

	items := []usecase.SlotReservation{}
	for rows.Next() {
		var it usecase.SlotReservation
		var status string
		if err := rows.Scan(&it.PublicID, &it.UserSub, &status, &it.CreatedAt); err != nil {
			return nil, fmt.Errorf("枠の予約の読取に失敗: %w", err)
		}
		it.Status = entity.ReservationStatus(status)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("枠の予約の読取に失敗: %w", err)
	}
	return items, nil
}

var _ usecase.ReservationStore = (*ReservationReader)(nil)
