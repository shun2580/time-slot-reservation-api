package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// NotificationRepository は notification_outbox 表への読み書きを担う。
// 確保と停止の検知は READ COMMITTED の短いトランザクションで行い、結果の記録は 1 文で行う。
type NotificationRepository struct {
	db *sql.DB
}

// NewNotificationRepository は NotificationRepository を作る。
func NewNotificationRepository(db *sql.DB) *NotificationRepository {
	return &NotificationRepository{db: db}
}

const notificationColumns = `id, kind, recipient_user_id, reservation_id, attempt_count`

func scanNotification(row rowScanner) (entity.Notification, error) {
	var n entity.Notification
	var kind string
	if err := row.Scan(&n.ID, &kind, &n.RecipientUserID, &n.ReservationID, &n.AttemptCount); err != nil {
		return entity.Notification{}, err
	}
	n.Kind = entity.NotificationKind(kind)
	return n, nil
}

// inTx は READ COMMITTED のトランザクションで fn を実行する。
func (r *NotificationRepository) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("トランザクションを開始できない: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // Commit の後は何もしない
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("コミットできない: %w", err)
	}
	return nil
}

// Claim は、after より後の「待ち」で時刻の来た行を 1 つ SELECT ... FOR UPDATE SKIP LOCKED で取り、本文と宛先の元を読み、
// 「送信中」にして commit する。行のロックを掛けるのは通知待ちの行だけで、元の読みはロックを取らない。
// 元を読めない時は何も書かずに戻り、行は「待ち」のまま残る。
func (r *NotificationRepository) Claim(ctx context.Context, now time.Time, after usecase.NotificationCursor) (usecase.NotificationClaim, bool, error) {
	afterAt := after.NextAttemptAt
	if after.ID == 0 {
		afterAt = now // 使わない値(ゼロの時刻を渡さないため)
	}
	var c usecase.NotificationClaim
	var ok bool
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		var n entity.Notification
		var kind string
		var nextAt time.Time
		err := tx.QueryRowContext(ctx,
			`SELECT `+notificationColumns+`, next_attempt_at FROM notification_outbox
WHERE status = 'pending' AND next_attempt_at <= ?
AND (? = 0 OR next_attempt_at > ? OR (next_attempt_at = ? AND id > ?))
ORDER BY next_attempt_at, id LIMIT 1 FOR UPDATE SKIP LOCKED`,
			now, after.ID, afterAt, afterAt, after.ID).
			Scan(&n.ID, &kind, &n.RecipientUserID, &n.ReservationID, &n.AttemptCount, &nextAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("notification_outbox の取得に失敗: %w", err)
		}
		n.Kind = entity.NotificationKind(kind)

		src, err := readNotificationSource(ctx, tx, n)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err() // 停止の合図。行は「待ち」のまま
			}
			return &usecase.UnreadableNotificationError{Cursor: usecase.NotificationCursor{NextAttemptAt: nextAt, ID: n.ID}}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE notification_outbox SET status = 'sending', locked_at = ?, updated_at = ? WHERE id = ?`,
			now, now, n.ID); err != nil {
			return fmt.Errorf("notification_outbox の確保に失敗: %w", err)
		}
		c, ok = usecase.NotificationClaim{Notification: n, Source: src}, true
		return nil
	})
	if err != nil {
		return usecase.NotificationClaim{}, false, err
	}
	return c, ok, nil
}

// readNotificationSource は、本文と宛先の元を読む。ロックを取らない読みで、何も決めず、何も書かない。
func readNotificationSource(ctx context.Context, tx *sql.Tx, n entity.Notification) (usecase.NotificationSource, error) {
	var src usecase.NotificationSource
	err := tx.QueryRowContext(ctx,
		`SELECT u.keycloak_sub, s.title, s.start_at, s.end_at
FROM reservations r
JOIN slots s ON s.id = r.slot_id
JOIN users u ON u.id = ?
WHERE r.id = ?`, n.RecipientUserID, n.ReservationID).
		Scan(&src.RecipientSub, &src.SlotTitle, &src.StartAt, &src.EndAt)
	return src, err
}

// MarkSent は「送信中」の行を「済み」にする。
func (r *NotificationRepository) MarkSent(ctx context.Context, id int64, now time.Time) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE notification_outbox SET status = 'sent', attempt_count = attempt_count + 1, locked_at = NULL, updated_at = ?
WHERE id = ? AND status = 'sending'`, now, id)
	if err != nil {
		return fmt.Errorf("notification_outbox の更新に失敗: %w", err)
	}
	return nil
}

// MarkRetry は「送信中」の行を「待ち」に戻し、次の送信時刻を記す。
func (r *NotificationRepository) MarkRetry(ctx context.Context, id int64, kind entity.NotificationErrorKind, nextAttemptAt, now time.Time) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE notification_outbox SET status = 'pending', attempt_count = attempt_count + 1, next_attempt_at = ?,
last_error_kind = ?, locked_at = NULL, updated_at = ? WHERE id = ? AND status = 'sending'`,
		nextAttemptAt, string(kind), now, id)
	if err != nil {
		return fmt.Errorf("notification_outbox の更新に失敗: %w", err)
	}
	return nil
}

// MarkFailed は「送信中」の行を「失敗」にする。
func (r *NotificationRepository) MarkFailed(ctx context.Context, id int64, kind entity.NotificationErrorKind, now time.Time) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE notification_outbox SET status = 'failed', attempt_count = attempt_count + 1,
last_error_kind = ?, locked_at = NULL, updated_at = ? WHERE id = ? AND status = 'sending'`,
		string(kind), now, id)
	if err != nil {
		return fmt.Errorf("notification_outbox の更新に失敗: %w", err)
	}
	return nil
}

// FailStalled は、cutoff 以前に「送信中」にした行を「失敗」にする。他がロックしている行は次の回に回す。
func (r *NotificationRepository) FailStalled(ctx context.Context, cutoff, now time.Time) ([]entity.Notification, error) {
	var out []entity.Notification
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT `+notificationColumns+` FROM notification_outbox
WHERE status = 'sending' AND locked_at <= ? FOR UPDATE SKIP LOCKED`, cutoff)
		if err != nil {
			return fmt.Errorf("notification_outbox の取得に失敗: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			n, err := scanNotification(rows)
			if err != nil {
				return fmt.Errorf("notification_outbox の読み取りに失敗: %w", err)
			}
			out = append(out, n)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("notification_outbox の読み取りに失敗: %w", err)
		}
		for i := range out {
			if _, err := tx.ExecContext(ctx,
				`UPDATE notification_outbox SET status = 'failed', attempt_count = attempt_count + 1,
last_error_kind = ?, locked_at = NULL, updated_at = ? WHERE id = ?`,
				string(entity.ErrorStalled), now, out[i].ID); err != nil {
				return fmt.Errorf("notification_outbox の更新に失敗: %w", err)
			}
			out[i].AttemptCount++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

var _ usecase.NotificationStore = (*NotificationRepository)(nil)
