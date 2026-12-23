package repository_test

// 本人取消の同時実行の試験。本物の MySQL(testcontainers)・本物の repository・本物の usecase を使い、
// 全員が待機してから一斉に始める。数え方は予約の同時実行の試験と同じ。一斉に始める場面は 10 周する(周ごとに新しい枠)。枠の行を握る場面は 1 回。
// 3 つの最上位の試験は、それぞれコンテナを 1 つ立てる(名は scripts/ci/docker-tests.txt に書く)。

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// reserve は、利用者 u の予約を usecase で 1 件入れて(履歴 1 行)、予約の id を返す。
func (e *rsvEnv) reserve(t *testing.T, u usecase.Actor, slotPublicID string) string {
	t.Helper()
	v, err := e.res.Reserve(context.Background(), u, slotPublicID)
	if err != nil {
		t.Fatal(err)
	}
	return v.Reservation.PublicID
}

func (e *rsvEnv) status(t *testing.T, reservationPublicID string) string {
	t.Helper()
	var status string
	if err := e.db.QueryRow(`SELECT status FROM reservations WHERE public_id = ?`, reservationPublicID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// holdSlot は、枠の行をロックしたトランザクションを開く。返す関数に渡した fn を同じトランザクションで実行してから commit する。
// 試験が途中で失敗しても握りが残らぬように、試験の終わりにも放す(残ると後の場面が打ち切りまで止まる)。
func (e *rsvEnv) holdSlot(ctx context.Context, t *testing.T, s entity.Slot) func(fn func(context.Context, usecase.Tx, usecase.LockedSlot) error) {
	t.Helper()
	locked := make(chan struct{})
	release := make(chan func(context.Context, usecase.Tx, usecase.LockedSlot) error)
	done := make(chan error, 1)
	go func() {
		done <- e.txm.WithinTx(ctx, func(ctx context.Context, tx usecase.Tx) error {
			l, err := tx.Slots().LockByPublicID(ctx, s.PublicID)
			if err != nil {
				return err
			}
			close(locked)
			if fn := <-release; fn != nil {
				return fn(ctx, tx, l)
			}
			return nil
		})
	}()
	select {
	case <-locked:
	case err := <-done:
		t.Fatalf("枠の行を握れない: %v", err)
	}
	var once sync.Once
	send := func(fn func(context.Context, usecase.Tx, usecase.LockedSlot) error) {
		once.Do(func() {
			release <- fn
			if err := <-done; err != nil {
				t.Errorf("握った側の失敗: %v", err)
			}
		})
	}
	t.Cleanup(func() { send(nil) })
	return send
}

func mustWait(t *testing.T, result <-chan error) {
	t.Helper()
	select {
	case err := <-result:
		t.Fatalf("枠の行を握られている間に通った (err=%v)", err)
	case <-time.After(700 * time.Millisecond):
	}
}

// cancelInTx は、枠の行を握っているトランザクションの中で、利用者 u の予約を本人取消にする。
func cancelInTx(u usecase.Actor, id string) func(context.Context, usecase.Tx, usecase.LockedSlot) error {
	return func(ctx context.Context, tx usecase.Tx, l usecase.LockedSlot) error {
		own, _, err := tx.Reservations().FindByPublicID(ctx, l, u.UserID, id)
		if err != nil {
			return err
		}
		if err := tx.Reservations().CancelByUser(ctx, l, own, rsvClockNow); err != nil {
			return err
		}
		from := entity.ReservationActive
		return tx.Reservations().AddHistory(ctx, l, usecase.ReservationHistory{ReservationID: own.ID, From: &from, To: entity.ReservationCancelledByUser, ActorUserID: u.UserID, At: rsvClockNow})
	}
}

// 同じ予約を 1 人が 16 本同時に取り消すと、成功は 1・残りは invalid-state-transition。残席は 1 つだけ戻り、履歴は 1 行だけ増える。
func TestReservationRepository_Concurrent_Cancel(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e.reset(t, 1)

	for round := range rsvRounds {
		s := e.publishedSlot(t, 5)
		id := e.reserve(t, e.users[0], s.PublicID)
		tl := fireTogether(16, func(int) error { return e.res.Cancel(ctx, e.users[0], id) })
		expectTally(t, tl, 1, usecase.CodeInvalidStateTransition, 15)
		c := e.count(t, s.ID)
		if c != (dbCount{rows: 1, active: 0, histories: 2}) || e.remaining(t, s.PublicID) != 5 || e.status(t, id) != "cancelled_by_user" {
			t.Fatalf("周 %d: DB の数 %+v・残席 %d, want 行 1・有効 0・履歴 2・残席 5", round, c, e.remaining(t, s.PublicID))
		}
		e.checkHistory(t, s.ID)
	}
}

// 取消と予約を同じ枠へ同時に当てる。終わった後の有効な予約の数は「初めの数 − 取消の成功 + 予約の成功」で、定員以下。
func TestReservationRepository_Concurrent_CancelAndReserve(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	t.Run("満席の枠で、5 人の取消と別の 10 人の予約", func(t *testing.T) {
		e.reset(t, 15)
		for round := range rsvRounds {
			s := e.publishedSlot(t, 5)
			ids := make([]string, 5)
			for i := range ids {
				ids[i] = e.reserve(t, e.users[i], s.PublicID)
			}
			cancels, reserves := &tally{}, &tally{}
			fireTogether(15, func(i int) error {
				if i < 5 {
					cancels.add(e.res.Cancel(ctx, e.users[i], ids[i]))
					return nil
				}
				_, err := e.res.Reserve(ctx, e.users[i], s.PublicID)
				reserves.add(err)
				return nil
			})
			if cancels.ok != 5 || cancels.failed() != 0 {
				t.Fatalf("周 %d: 取消の成功 %d・失敗 %v %v, want 5・0", round, cancels.ok, cancels.codes, cancels.other)
			}
			expectTally(t, reserves, reserves.ok, usecase.CodeCapacityExceeded, 10-reserves.ok)
			c := e.count(t, s.ID)
			want := dbCount{rows: 5 + reserves.ok, active: reserves.ok, histories: 10 + reserves.ok} // 初めの 5 行・取消 5 行・予約の成功
			if reserves.ok > 5 || c != want || e.remaining(t, s.PublicID) != 5-c.active {
				t.Fatalf("周 %d: 予約の成功 %d・DB の数 %+v・残席 %d, want %+v", round, reserves.ok, c, e.remaining(t, s.PublicID), want)
			}
			e.checkHistory(t, s.ID)
		}
	})

	t.Run("有効な予約を持つ 1 人の、取消 1 本と予約 1 本", func(t *testing.T) {
		e.reset(t, 1)
		for round := range rsvRounds {
			s := e.publishedSlot(t, 5)
			id := e.reserve(t, e.users[0], s.PublicID)
			var cancelErr, reserveErr error
			fireTogether(2, func(i int) error {
				if i == 0 {
					cancelErr = e.res.Cancel(ctx, e.users[0], id)
					return nil
				}
				_, reserveErr = e.res.Reserve(ctx, e.users[0], s.PublicID)
				return nil
			})
			if cancelErr != nil {
				t.Fatalf("周 %d: 取消が失敗: %v", round, cancelErr)
			}
			c, status := e.count(t, s.ID), e.status(t, id)
			switch {
			case reserveErr == nil: // 取消が先: 予約は再予約になり、最後は有効
				if status != "active" || c != (dbCount{rows: 1, active: 1, histories: 3}) {
					t.Fatalf("周 %d: 取消が先: 状態 %s・DB の数 %+v", round, status, c)
				}
			case usecase.IsBusiness(reserveErr, usecase.CodeAlreadyReserved): // 予約が先: 最後は本人取消
				if status != "cancelled_by_user" || c != (dbCount{rows: 1, active: 0, histories: 2}) {
					t.Fatalf("周 %d: 予約が先: 状態 %s・DB の数 %+v", round, status, c)
				}
			default:
				t.Fatalf("周 %d: 想定外の結末: %v", round, reserveErr)
			}
			e.checkHistory(t, s.ID)
		}
	})

	t.Run("満席の枠への予約は、取消が終わるまで待ち、空いた席を得る", func(t *testing.T) {
		e.reset(t, 6)
		s := e.publishedSlot(t, 5)
		ids := make([]string, 5)
		for i := range ids {
			ids[i] = e.reserve(t, e.users[i], s.PublicID)
		}
		release := e.holdSlot(ctx, t, s)
		result := make(chan error, 1)
		go func() {
			_, err := e.res.Reserve(ctx, e.users[5], s.PublicID)
			result <- err
		}()
		mustWait(t, result)
		release(cancelInTx(e.users[0], ids[0]))
		if err := <-result; err != nil {
			t.Fatalf("取消の後の予約が失敗: %v", err)
		}
		if c := e.count(t, s.ID); c != (dbCount{rows: 6, active: 5, histories: 7}) || e.remaining(t, s.PublicID) != 0 {
			t.Fatalf("DB の数 %+v・残席 %d", c, e.remaining(t, s.PublicID))
		}
		e.checkHistory(t, s.ID)
	})
}

// 取消の呼びは、別のトランザクションが枠の行を握っている間は待たされ、放した後に通る。予約から枠を引く読みは行のロックを
// 取らない。ロックの後に読み直すので、待つ間に取り消された予約は二重に取り消されない。待ちの時間切れは ErrUnavailable。
func TestReservationRepository_Concurrent_CancelSlotLock(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e.reset(t, 1)

	t.Run("取消は枠の行の握りが放されるまで待つ", func(t *testing.T) {
		s := e.publishedSlot(t, 5)
		id := e.reserve(t, e.users[0], s.PublicID)
		release := e.holdSlot(ctx, t, s)
		result := make(chan error, 1)
		go func() { result <- e.res.Cancel(ctx, e.users[0], id) }()
		mustWait(t, result)
		release(nil)
		if err := <-result; err != nil {
			t.Fatalf("握りを放した後の取消が失敗: %v", err)
		}
		if c := e.count(t, s.ID); c != (dbCount{rows: 1, active: 0, histories: 2}) {
			t.Fatalf("DB の数 %+v", c)
		}
	})

	t.Run("待つ間に取り消された予約は、ロックの後の読み直しで invalid-state-transition になる", func(t *testing.T) {
		s := e.publishedSlot(t, 5)
		id := e.reserve(t, e.users[0], s.PublicID)
		release := e.holdSlot(ctx, t, s)
		result := make(chan error, 1)
		go func() { result <- e.res.Cancel(ctx, e.users[0], id) }()
		mustWait(t, result) // この時点で、待つ側は予約から枠を引き終え、枠の行のロックを待っている
		release(cancelInTx(e.users[0], id))
		if err := <-result; !usecase.IsBusiness(err, usecase.CodeInvalidStateTransition) {
			t.Fatalf("err = %v, want invalid-state-transition", err)
		}
		if c := e.count(t, s.ID); c != (dbCount{rows: 1, active: 0, histories: 2}) || e.remaining(t, s.PublicID) != 5 {
			t.Fatalf("二重に取り消した: %+v", c)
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
		for _, q := range []struct{ query, publicID string }{
			{`SELECT id FROM slots WHERE public_id = ? FOR UPDATE`, s.PublicID},
			{`SELECT id FROM reservations WHERE public_id = ? FOR UPDATE`, id},
		} {
			var n int64
			if err := holder.QueryRowContext(ctx, q.query, q.publicID).Scan(&n); err != nil {
				t.Fatal(err)
			}
		}
		result := make(chan error, 1)
		go func() {
			result <- e.txm.WithinTx(ctx, func(ctx context.Context, tx usecase.Tx) error {
				got, ok, err := tx.Reservations().SlotOfOwnReservation(ctx, e.users[0].UserID, id)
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

	t.Run("ロックの待ちの時間切れは ErrUnavailable で、何も書かない", func(t *testing.T) {
		s := e.publishedSlot(t, 5)
		id := e.reserve(t, e.users[0], s.PublicID)
		// 接続を 2 本だけにして、2 本とも「ロックの待ち 1 秒」の設定にして池へ戻す。握る側と取消の側が 1 本ずつ使う。
		e.db.SetMaxOpenConns(2)
		e.db.SetMaxIdleConns(2)
		c1, err := e.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		c2, err := e.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []*sql.Conn{c1, c2} {
			if _, err := c.ExecContext(ctx, `SET SESSION innodb_lock_wait_timeout = 1`); err != nil {
				t.Fatal(err)
			}
		}
		_ = c1.Close()
		_ = c2.Close()
		release := e.holdSlot(ctx, t, s)
		err = e.res.Cancel(ctx, e.users[0], id)
		release(nil)
		if !errors.Is(err, usecase.ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		if c := e.count(t, s.ID); c != (dbCount{rows: 1, active: 1, histories: 1}) {
			t.Fatalf("時間切れの呼びが何かを書いた: %+v", c)
		}
	})
}
