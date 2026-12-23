package repository_test

// 通知の送信を、本物の MySQL(testcontainers)と送信処理を通して確かめる試験。SMTP は偽物。

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/repository"
	"github.com/shun2580/time-slot-reservation-api/internal/repository/repotest"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

type subResolver struct{}

func (subResolver) EmailOf(_ context.Context, sub string) (string, error) {
	return sub + "@example.com", nil
}

type sendFunc func(ctx context.Context, m usecase.Mail) error

func (f sendFunc) Send(ctx context.Context, m usecase.Mail) error { return f(ctx, m) }

type movingClock struct{ t time.Time }

func (c *movingClock) Now() time.Time { return c.t }

// seedRecipients は、利用者ごとに代理取消の予約と「待ち」の通知を 1 行ずつ作り、宛先→行の id を返す。
func seedRecipients(t *testing.T, db *sql.DB, n int) map[string]int64 {
	t.Helper()
	repotest.Reset(t, db)
	slot := seedSlot(t, repository.NewSlotRepository(db), "午前の枠", 100, "2026-11-10 10:00:00", "2026-11-09 18:00:00", entity.SlotPublished)
	rows := map[string]int64{}
	for i := range n {
		sub := fmt.Sprintf("sub-%d", i)
		userID := seedUser(t, db, sub)
		res, err := db.Exec(`INSERT INTO reservations (public_id, slot_id, user_id, status, created_at, updated_at)
VALUES (?, ?, ?, 'cancelled_by_admin', ?, ?)`, entity.NewPublicID(), slot.ID, userID, outboxNow, outboxNow)
		if err != nil {
			t.Fatal(err)
		}
		reservationID, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		rows[sub+"@example.com"] = outboxSeed{userID: userID, reservationID: reservationID}.
			add(t, db, entity.NotificationPending, 0, outboxNow, time.Time{})
	}
	return rows
}

func TestNotificationDelivery_Concurrent_Senders(t *testing.T) {
	const senders, rows, rounds = 8, 20, 10
	db := repotest.StartMySQL(t)
	db.SetMaxOpenConns(senders*2 + 8)
	for round := range rounds {
		ids := seedRecipients(t, db, rows)
		var mu sync.Mutex
		sent := map[string]int{}
		mailer := sendFunc(func(ctx context.Context, m usecase.Mail) error {
			// 送信の間、行は「送信中」で commit 済みで、別のトランザクションが待たずにロックできる。
			tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			if err != nil {
				t.Error(err)
				return nil
			}
			defer func() { _ = tx.Rollback() }()
			var status string
			if err := tx.QueryRowContext(ctx, `SELECT status FROM notification_outbox WHERE id = ? FOR UPDATE NOWAIT`, ids[m.To]).Scan(&status); err != nil || status != "sending" {
				t.Errorf("送信中の行: status=%q err=%v", status, err)
			}
			mu.Lock()
			sent[m.To]++
			mu.Unlock()
			return nil
		})
		var wg sync.WaitGroup
		release := make(chan struct{})
		for range senders {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s := usecase.NewNotificationSender(repository.NewNotificationRepository(db), subResolver{}, mailer, &movingClock{t: outboxNow}, slog.New(slog.DiscardHandler))
				<-release
				if err := s.RunOnce(context.Background()); err != nil {
					t.Errorf("RunOnce: %v", err)
				}
			}()
		}
		close(release)
		wg.Wait()
		if len(sent) != rows {
			t.Fatalf("round %d: 送った宛先 = %d, want %d", round, len(sent), rows)
		}
		for to, n := range sent {
			if r := readOutbox(t, db, ids[to]); n != 1 || r.status != "sent" || r.attempts != 1 {
				t.Fatalf("round %d: %s を %d 回送った。行 = %+v", round, to, n, r)
			}
		}
	}
}

func TestNotificationDelivery_RetriesThenFails(t *testing.T) {
	db := repotest.StartMySQL(t)
	ids := seedRecipients(t, db, 1)
	id := ids["sub-0@example.com"]
	clock := &movingClock{t: outboxNow}
	sends := 0
	s := usecase.NewNotificationSender(repository.NewNotificationRepository(db), subResolver{},
		sendFunc(func(context.Context, usecase.Mail) error {
			sends++
			return &usecase.SendError{Kind: entity.ErrorSMTPTemporary, Stage: "rcpt", Code: 451, Err: errors.New("451 try later")}
		}),
		clock, slog.New(slog.DiscardHandler))
	run := func() {
		t.Helper()
		if err := s.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for i, wait := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute} {
		run()
		r := readOutbox(t, db, id)
		if sends != i+1 || r.status != "pending" || r.attempts != i+1 || !r.next.Equal(clock.t.Add(wait)) {
			t.Fatalf("%d 回目: sends=%d 行=%+v", i+1, sends, r)
		}
		clock.t = clock.t.Add(wait - time.Second)
		run()
		if sends != i+1 {
			t.Fatalf("時刻の前に送った: sends=%d", sends)
		}
		clock.t = clock.t.Add(time.Second)
	}
	run()
	clock.t = clock.t.Add(24 * time.Hour)
	run()
	if r := readOutbox(t, db, id); sends != 4 || r.status != "failed" || r.attempts != 4 || r.errorKind.String != "smtp_temporary" {
		t.Errorf("sends=%d 行=%+v", sends, r)
	}
}

// 内容を読めない行が先頭にあっても、後ろの行は送られ、回は終わる。
func TestNotificationDelivery_UnreadableRowDoesNotBlock(t *testing.T) {
	db := repotest.StartMySQL(t)
	s := seedOutboxBase(t, db)
	bad := s.addUnreadable(t, db, outboxNow.Add(-time.Hour))
	var good []int64
	for range 3 {
		good = append(good, s.add(t, db, entity.NotificationPending, 0, outboxNow, time.Time{}))
	}
	var logs bytes.Buffer
	sends := 0
	sender := usecase.NewNotificationSender(repository.NewNotificationRepository(db), subResolver{},
		sendFunc(func(context.Context, usecase.Mail) error { sends++; return nil }),
		&movingClock{t: outboxNow}, slog.New(slog.NewJSONHandler(&logs, nil)))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := sender.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatal("回が終わらなかった")
	}
	if sends != len(good) {
		t.Errorf("送った数 = %d, want %d", sends, len(good))
	}
	for _, id := range good {
		if r := readOutbox(t, db, id); r.status != "sent" {
			t.Errorf("後ろの行 %d = %+v", id, r)
		}
	}
	if r := readOutbox(t, db, bad); r.status != "pending" || r.attempts != 0 || r.errorKind.Valid {
		t.Errorf("読めない行 = %+v", r)
	}
	if strings.Count(logs.String(), "\n") != 1 || !strings.Contains(logs.String(), `"level":"WARN"`) {
		t.Errorf("WARN の 1 行でない: %s", logs.String())
	}
}
