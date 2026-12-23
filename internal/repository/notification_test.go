package repository_test

// 通知待ちの確保・結果の記録・停止の検知の試験。本物の MySQL(testcontainers)を使う。
// 最上位の試験ごとにコンテナを 1 つ立てる(名は scripts/ci/docker-tests.txt に書く)。

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/repository"
	"github.com/shun2580/time-slot-reservation-api/internal/repository/repotest"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

var outboxNow = at("2026-11-01 09:00:00")

type outboxSeed struct {
	userID, reservationID int64
}

// seedOutboxBase は利用者・枠・代理取消された予約を 1 つずつ作る。
func seedOutboxBase(t *testing.T, db *sql.DB) outboxSeed {
	t.Helper()
	repotest.Reset(t, db)
	userID := seedUser(t, db, "sub-1")
	slot := seedSlot(t, repository.NewSlotRepository(db), "午前の枠", 5, "2026-11-10 10:00:00", "2026-11-09 18:00:00", entity.SlotPublished)
	res, err := db.Exec(`INSERT INTO reservations (public_id, slot_id, user_id, status, created_at, updated_at)
VALUES (?, ?, ?, 'cancelled_by_admin', ?, ?)`, entity.NewPublicID(), slot.ID, userID, outboxNow, outboxNow)
	if err != nil {
		t.Fatal(err)
	}
	reservationID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return outboxSeed{userID: userID, reservationID: reservationID}
}

// addUnreadable は、宛先の利用者が居ない(本文と宛先の元を読めない)「待ち」の行を 1 行入れる。
func (s outboxSeed) addUnreadable(t *testing.T, db *sql.DB, next time.Time) int64 {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 0"); err != nil {
		t.Fatal(err)
	}
	res, err := conn.ExecContext(ctx, `INSERT INTO notification_outbox
(kind, recipient_user_id, reservation_id, status, attempt_count, next_attempt_at, created_at, updated_at)
VALUES ('cancelled_by_admin', 999999, ?, 'pending', 0, ?, ?, ?)`, s.reservationID, next, outboxNow, outboxNow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 1"); err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// claim は先頭から 1 件確保する。
func claim(ctx context.Context, repo *repository.NotificationRepository, now time.Time) (entity.Notification, bool, error) {
	c, ok, err := repo.Claim(ctx, now, usecase.NotificationCursor{})
	return c.Notification, ok, err
}

// add は通知待ちを 1 行入れる。lockedAt がゼロなら NULL。
func (s outboxSeed) add(t *testing.T, db *sql.DB, status entity.NotificationStatus, attempts int, next, lockedAt time.Time) int64 {
	t.Helper()
	var locked any
	if !lockedAt.IsZero() {
		locked = lockedAt
	}
	res, err := db.Exec(`INSERT INTO notification_outbox
(kind, recipient_user_id, reservation_id, status, attempt_count, next_attempt_at, locked_at, created_at, updated_at)
VALUES ('cancelled_by_admin', ?, ?, ?, ?, ?, ?, ?, ?)`, s.userID, s.reservationID, string(status), attempts, next, locked, outboxNow, outboxNow)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type outboxRow struct {
	status    string
	attempts  int
	next      time.Time
	locked    sql.NullTime
	errorKind sql.NullString
}

func readOutbox(t *testing.T, db *sql.DB, id int64) outboxRow {
	t.Helper()
	var r outboxRow
	err := db.QueryRow(`SELECT status, attempt_count, next_attempt_at, locked_at, last_error_kind FROM notification_outbox WHERE id = ?`, id).
		Scan(&r.status, &r.attempts, &r.next, &r.locked, &r.errorKind)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestNotificationRepository_ClaimAndRecord(t *testing.T) {
	db := repotest.StartMySQL(t)
	repo := repository.NewNotificationRepository(db)
	ctx := context.Background()

	t.Run("時刻の来た待ちの行だけを古い順に確保する", func(t *testing.T) {
		s := seedOutboxBase(t, db)
		later := s.add(t, db, entity.NotificationPending, 1, outboxNow, time.Time{})
		earlier := s.add(t, db, entity.NotificationPending, 0, outboxNow.Add(-time.Minute), time.Time{})
		s.add(t, db, entity.NotificationPending, 0, outboxNow.Add(time.Second), time.Time{})
		s.add(t, db, entity.NotificationSent, 1, outboxNow.Add(-time.Hour), time.Time{})
		s.add(t, db, entity.NotificationFailed, 4, outboxNow.Add(-time.Hour), time.Time{})
		s.add(t, db, entity.NotificationSending, 0, outboxNow.Add(-time.Hour), outboxNow)
		for _, want := range []int64{earlier, later} {
			n, ok, err := claim(ctx, repo, outboxNow)
			if err != nil || !ok || n.ID != want {
				t.Fatalf("Claim = %+v, %v, %v, want id %d", n, ok, err, want)
			}
			row := readOutbox(t, db, want)
			if row.status != "sending" || !row.locked.Valid || !row.locked.Time.Equal(outboxNow) {
				t.Errorf("確保した行 = %+v", row)
			}
		}
		if n, ok, err := claim(ctx, repo, outboxNow); err != nil || ok {
			t.Errorf("3 回目の Claim = %+v, %v, %v, want 無し", n, ok, err)
		}
	})

	t.Run("他がロックしている行は待たずに飛ばす", func(t *testing.T) {
		s := seedOutboxBase(t, db)
		locked := s.add(t, db, entity.NotificationPending, 0, outboxNow.Add(-time.Minute), time.Time{})
		free := s.add(t, db, entity.NotificationPending, 0, outboxNow, time.Time{})
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		var id int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM notification_outbox WHERE id = ? FOR UPDATE`, locked).Scan(&id); err != nil {
			t.Fatal(err)
		}
		short, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		n, ok, err := claim(short, repo, outboxNow)
		if err != nil || !ok || n.ID != free {
			t.Fatalf("Claim = %+v, %v, %v, want id %d", n, ok, err, free)
		}
	})

	t.Run("結果の記録", func(t *testing.T) {
		s := seedOutboxBase(t, db)
		sent := s.add(t, db, entity.NotificationSending, 0, outboxNow, outboxNow)
		retry := s.add(t, db, entity.NotificationSending, 1, outboxNow, outboxNow)
		failed := s.add(t, db, entity.NotificationSending, 3, outboxNow, outboxNow)
		if err := repo.MarkSent(ctx, sent, outboxNow); err != nil {
			t.Fatal(err)
		}
		if err := repo.MarkRetry(ctx, retry, entity.ErrorSMTPTemporary, outboxNow.Add(5*time.Minute), outboxNow); err != nil {
			t.Fatal(err)
		}
		if err := repo.MarkFailed(ctx, failed, entity.ErrorRecipientNotFound, outboxNow); err != nil {
			t.Fatal(err)
		}
		if r := readOutbox(t, db, sent); r.status != "sent" || r.attempts != 1 || r.locked.Valid || r.errorKind.Valid {
			t.Errorf("sent = %+v", r)
		}
		if r := readOutbox(t, db, retry); r.status != "pending" || r.attempts != 2 || r.locked.Valid ||
			!r.next.Equal(outboxNow.Add(5*time.Minute)) || r.errorKind.String != "smtp_temporary" {
			t.Errorf("retry = %+v", r)
		}
		if r := readOutbox(t, db, failed); r.status != "failed" || r.attempts != 4 || r.locked.Valid || r.errorKind.String != "recipient_not_found" {
			t.Errorf("failed = %+v", r)
		}
	})

	t.Run("10分以上の送信中は失敗にし、後から来た結果で上書きしない", func(t *testing.T) {
		s := seedOutboxBase(t, db)
		cutoff := outboxNow.Add(-10 * time.Minute)
		old := s.add(t, db, entity.NotificationSending, 0, outboxNow, cutoff)
		young := s.add(t, db, entity.NotificationSending, 0, outboxNow, cutoff.Add(time.Second))
		got, err := repo.FailStalled(ctx, cutoff, outboxNow)
		if err != nil || len(got) != 1 || got[0].ID != old || got[0].AttemptCount != 1 {
			t.Fatalf("FailStalled = %+v, %v, want id %d だけ", got, err, old)
		}
		// 止まった行には、後から来たどの結果も書かない。1 つずつ打って、その都度確かめる。
		for _, late := range []struct {
			name string
			mark func() error
		}{
			{"MarkSent", func() error { return repo.MarkSent(ctx, old, outboxNow) }},
			{"MarkRetry", func() error { return repo.MarkRetry(ctx, old, entity.ErrorSMTPTemporary, outboxNow, outboxNow) }},
			{"MarkFailed", func() error { return repo.MarkFailed(ctx, old, entity.ErrorSMTPPermanent, outboxNow) }},
		} {
			if err := late.mark(); err != nil {
				t.Fatal(err)
			}
			if r := readOutbox(t, db, old); r.status != "failed" || r.attempts != 1 || r.errorKind.String != "stalled" {
				t.Fatalf("%s の後の止まった行 = %+v", late.name, r)
			}
		}
		if r := readOutbox(t, db, young); r.status != "sending" || r.attempts != 0 {
			t.Errorf("10分未満の行 = %+v", r)
		}
		if _, ok, err := claim(ctx, repo, outboxNow.Add(time.Hour)); err != nil || ok {
			t.Errorf("失敗の行を確保した: ok=%v err=%v", ok, err)
		}
	})

	t.Run("確保は本文と宛先の元を一緒に返す", func(t *testing.T) {
		s := seedOutboxBase(t, db)
		s.add(t, db, entity.NotificationPending, 0, outboxNow, time.Time{})
		c, ok, err := repo.Claim(ctx, outboxNow, usecase.NotificationCursor{})
		if err != nil || !ok {
			t.Fatalf("Claim = %v, %v", ok, err)
		}
		if src := c.Source; src.RecipientSub != "sub-1" || src.SlotTitle != "午前の枠" ||
			!src.StartAt.Equal(at("2026-11-10 10:00:00")) || !src.EndAt.Equal(at("2026-11-10 11:00:00")) {
			t.Errorf("src = %+v", src)
		}
	})

	t.Run("元を読めない行は確保せず待ちのまま残す", func(t *testing.T) {
		s := seedOutboxBase(t, db)
		bad := s.addUnreadable(t, db, outboxNow.Add(-time.Minute))
		good := s.add(t, db, entity.NotificationPending, 0, outboxNow, time.Time{})
		_, ok, err := repo.Claim(ctx, outboxNow, usecase.NotificationCursor{})
		var unreadable *usecase.UnreadableNotificationError
		if ok || !errors.As(err, &unreadable) || unreadable.Cursor.ID != bad {
			t.Fatalf("Claim = %v, %v, want id %d を読めない", ok, err, bad)
		}
		if r := readOutbox(t, db, bad); r.status != "pending" || r.attempts != 0 || r.locked.Valid || r.errorKind.Valid {
			t.Errorf("読めない行 = %+v", r)
		}
		c, ok, err := repo.Claim(ctx, outboxNow, unreadable.Cursor)
		if err != nil || !ok || c.Notification.ID != good {
			t.Fatalf("その後の Claim = %+v, %v, %v, want id %d", c.Notification, ok, err, good)
		}
	})
}

// 確保が行のロックを掛けるのは通知待ちの行だけ。枠・予約・利用者の行を他がロックしていても、待たずに終わる。
func TestNotificationRepository_ClaimLocksOnlyTheOutbox(t *testing.T) {
	db := repotest.StartMySQL(t)
	repo := repository.NewNotificationRepository(db)
	s := seedOutboxBase(t, db)
	id := s.add(t, db, entity.NotificationPending, 0, outboxNow, time.Time{})
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		`SELECT id FROM slots FOR UPDATE`,
		`SELECT id FROM reservations FOR UPDATE`,
		`SELECT id FROM users FOR UPDATE`,
	} {
		var locked int64
		if err := tx.QueryRowContext(ctx, q).Scan(&locked); err != nil {
			t.Fatal(err)
		}
	}
	short, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n, ok, err := claim(short, repo, outboxNow)
	if err != nil || !ok || n.ID != id {
		t.Fatalf("枠・予約・利用者の行がロックされている間の Claim = %+v, %v, %v, want id %d", n, ok, err, id)
	}
}

func TestNotificationRepository_Concurrent_Claim(t *testing.T) {
	const workers, rows, rounds = 32, 20, 10
	db := repotest.StartMySQL(t)
	db.SetMaxOpenConns(workers + 8)
	repo := repository.NewNotificationRepository(db)

	for round := range rounds {
		s := seedOutboxBase(t, db)
		for range rows {
			s.add(t, db, entity.NotificationPending, 0, outboxNow, time.Time{})
		}
		var mu sync.Mutex
		var wg sync.WaitGroup
		claimed := map[int64]int{}
		release := make(chan struct{})
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-release
				for {
					n, ok, err := claim(context.Background(), repo, outboxNow)
					if err != nil {
						t.Errorf("round %d: Claim: %v", round, err)
						return
					}
					if !ok {
						return
					}
					mu.Lock()
					claimed[n.ID]++
					mu.Unlock()
				}
			}()
		}
		close(release)
		wg.Wait()
		if len(claimed) != rows {
			t.Fatalf("round %d: 確保した行 = %d, want %d", round, len(claimed), rows)
		}
		for id, n := range claimed {
			if n != 1 {
				t.Fatalf("round %d: 行 %d を %d 回確保した", round, id, n)
			}
		}
	}
}
