package repository_test

// 代理取消の同時実行の試験。本物の MySQL(testcontainers)・本物の repository・本物の usecase を使い、
// 全員が待機してから一斉に始める。数え方は予約と本人取消の同時実行の試験と同じで、通知待ちの行の数も数える。
// 一斉に始める場面は 10 周する(周ごとに新しい枠)。枠の行を握る場面は 1 回。
// 4 つの最上位の試験は、それぞれコンテナを 1 つ立てる(名は scripts/ci/docker-tests.txt に書く)。

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// notifications は、枠の予約の通知待ちの行の数を DB から数える。
func (e *rsvEnv) notifications(t *testing.T, slotID int64) int {
	t.Helper()
	var n int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM notification_outbox o JOIN reservations r ON r.id = o.reservation_id WHERE r.slot_id = ?`, slotID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// 同じ予約に代理取消が 16 本同時に来ると、成功は 1・残りは invalid-state-transition。通知待ちと履歴は 1 行だけ増え、残席は 1 つだけ戻る。
func TestReservationRepository_Concurrent_AdminCancel(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e.reset(t, 1)
	admin := e.admin(t)

	for round := range rsvRounds {
		s := e.publishedSlot(t, 5)
		id := e.reserve(t, e.users[0], s.PublicID)
		tl := fireTogether(16, func(int) error { return e.res.Cancel(ctx, admin, id) })
		expectTally(t, tl, 1, usecase.CodeInvalidStateTransition, 15)
		c, n := e.count(t, s.ID), e.notifications(t, s.ID)
		if c != (dbCount{rows: 1, active: 0, histories: 2}) || n != 1 || e.remaining(t, s.PublicID) != 5 || e.status(t, id) != "cancelled_by_admin" {
			t.Fatalf("周 %d: DB の数 %+v・通知待ち %d・残席 %d, want 行 1・有効 0・履歴 2・通知待ち 1・残席 5", round, c, n, e.remaining(t, s.PublicID))
		}
		e.checkHistory(t, s.ID)
	}
}

// 同じ予約に本人取消 8 本と代理取消 8 本が同時に来ると、成功はちょうど 1。最後の状態はどちらか一方で、
// 通知待ちの行は代理取消が勝った時だけ 1 行。履歴は 1 行だけ増え、操作者は勝った側。
func TestReservationRepository_Concurrent_AdminAndUserCancel(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e.reset(t, 1)
	admin := e.admin(t)

	for round := range rsvRounds {
		s := e.publishedSlot(t, 5)
		id := e.reserve(t, e.users[0], s.PublicID)
		tl := fireTogether(16, func(i int) error {
			if i%2 == 0 {
				return e.res.Cancel(ctx, e.users[0], id)
			}
			return e.res.Cancel(ctx, admin, id)
		})
		expectTally(t, tl, 1, usecase.CodeInvalidStateTransition, 15)
		status := e.status(t, id)
		var wantNotifications int
		var wantActor int64
		switch status {
		case "cancelled_by_admin":
			wantNotifications, wantActor = 1, admin.UserID
		case "cancelled_by_user":
			wantNotifications, wantActor = 0, e.users[0].UserID
		default:
			t.Fatalf("周 %d: 状態 %s", round, status)
		}
		var actor int64
		if err := e.db.QueryRow(`SELECT h.actor_user_id FROM reservation_histories h JOIN reservations r ON r.id = h.reservation_id WHERE r.public_id = ? AND h.to_status = ?`, id, status).Scan(&actor); err != nil {
			t.Fatalf("周 %d: %v", round, err)
		}
		c, n := e.count(t, s.ID), e.notifications(t, s.ID)
		if c != (dbCount{rows: 1, active: 0, histories: 2}) || n != wantNotifications || actor != wantActor || e.remaining(t, s.PublicID) != 5 {
			t.Fatalf("周 %d: 状態 %s・DB の数 %+v・通知待ち %d・操作者 %d・残席 %d", round, status, c, n, actor, e.remaining(t, s.PublicID))
		}
		e.checkHistory(t, s.ID)
	}
}

// 満席の枠(定員 5)で、代理取消 1 本と別の 10 人の予約が同時に来る。代理取消は成功し、予約の成功は 1 以下で定員を超えない。
// 予約する人は、代理取消が返った後に始めた呼びの結果が出るまで呼び直す(空きができる瞬間に予約が重なるようにする)。
func TestReservationRepository_Concurrent_AdminCancelAndReserve(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e.reset(t, 15)
	admin := e.admin(t)

	for round := range rsvRounds {
		s := e.publishedSlot(t, 5)
		ids := make([]string, 5)
		for i := range ids {
			ids[i] = e.reserve(t, e.users[i], s.PublicID)
		}
		cancels, reserves := &tally{}, &tally{}
		var cancelled atomic.Bool
		fireTogether(11, func(i int) error {
			if i == 0 {
				defer cancelled.Store(true)
				cancels.add(e.res.Cancel(ctx, admin, ids[0]))
				return nil
			}
			for {
				last := cancelled.Load()
				_, err := e.res.Reserve(ctx, e.users[4+i], s.PublicID)
				if last || !usecase.IsBusiness(err, usecase.CodeCapacityExceeded) {
					reserves.add(err)
					return nil
				}
			}
		})
		if cancels.ok != 1 || cancels.failed() != 0 {
			t.Fatalf("周 %d: 代理取消の成功 %d・失敗 %v %v, want 1・0", round, cancels.ok, cancels.codes, cancels.other)
		}
		ok := reserves.ok
		if ok != 1 {
			t.Fatalf("周 %d: 予約の成功 %d, want 1", round, ok)
		}
		expectTally(t, reserves, ok, usecase.CodeCapacityExceeded, 10-ok)
		c, n := e.count(t, s.ID), e.notifications(t, s.ID)
		if c != (dbCount{rows: 5 + ok, active: 4 + ok, histories: 6 + ok}) || n != 1 || e.remaining(t, s.PublicID) != 1-ok || e.status(t, ids[0]) != "cancelled_by_admin" {
			t.Fatalf("周 %d: 予約の成功 %d・DB の数 %+v・通知待ち %d・残席 %d", round, ok, c, n, e.remaining(t, s.PublicID))
		}
		e.checkHistory(t, s.ID)
	}
}

// 代理取消の呼びは、別のトランザクションが枠の行を握っている間は待たされ、放した後に通る。予約から枠を引く読みは行のロックを
// 取らない。ロックの後に読み直すので、待つ間に取り消された予約は二重に取り消されず、通知待ちも作らない。
func TestReservationRepository_Concurrent_AdminCancelSlotLock(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e.reset(t, 1)
	admin := e.admin(t)

	t.Run("代理取消は枠の行の握りが放されるまで待つ", func(t *testing.T) {
		s := e.publishedSlot(t, 5)
		id := e.reserve(t, e.users[0], s.PublicID)
		release := e.holdSlot(ctx, t, s)
		result := make(chan error, 1)
		go func() { result <- e.res.Cancel(ctx, admin, id) }()
		mustWait(t, result)
		release(nil)
		if err := <-result; err != nil {
			t.Fatalf("握りを放した後の代理取消が失敗: %v", err)
		}
		if c, n := e.count(t, s.ID), e.notifications(t, s.ID); c != (dbCount{rows: 1, active: 0, histories: 2}) || n != 1 {
			t.Fatalf("DB の数 %+v・通知待ち %d", c, n)
		}
	})

	t.Run("待つ間に本人が取り消した予約は、読み直しで invalid-state-transition になり、通知待ちは作らない", func(t *testing.T) {
		s := e.publishedSlot(t, 5)
		id := e.reserve(t, e.users[0], s.PublicID)
		release := e.holdSlot(ctx, t, s)
		result := make(chan error, 1)
		go func() { result <- e.res.Cancel(ctx, admin, id) }()
		mustWait(t, result) // この時点で、待つ側は予約から枠を引き終え、枠の行のロックを待っている
		release(cancelInTx(e.users[0], id))
		if err := <-result; !usecase.IsBusiness(err, usecase.CodeInvalidStateTransition) {
			t.Fatalf("err = %v, want invalid-state-transition", err)
		}
		if c, n := e.count(t, s.ID), e.notifications(t, s.ID); c != (dbCount{rows: 1, active: 0, histories: 2}) || n != 0 || e.status(t, id) != "cancelled_by_user" {
			t.Fatalf("DB の数 %+v・通知待ち %d", c, n)
		}
	})

	t.Run("予約から枠を引く読みは、枠の行と予約の行が握られていても待たない", func(t *testing.T) {
		s := e.publishedSlot(t, 5)
		id := e.reserve(t, e.users[0], s.PublicID)
		holder, err := e.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		release := func() { once.Do(func() { _ = holder.Rollback() }) }
		defer release()
		var n int64
		if err := holder.QueryRowContext(ctx, `SELECT id FROM slots WHERE public_id = ? FOR UPDATE`, s.PublicID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if err := holder.QueryRowContext(ctx, `SELECT id FROM reservations WHERE public_id = ? FOR UPDATE`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() {
			result <- e.txm.WithinTx(ctx, func(ctx context.Context, tx usecase.Tx) error {
				got, ok, err := tx.Reservations().SlotOfReservation(ctx, id)
				if err != nil {
					return err
				}
				if !ok || got != s.PublicID {
					return errors.New("予約の枠が違う: " + got)
				}
				return nil
			})
		}()
		select {
		case err := <-result:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			release()
			t.Fatal("予約から枠を引く読みが行のロックを待った")
		}
	})
}
