package repository_test

// 予約まわりの同時実行の総合試験。本物の MySQL(testcontainers)・本物の repository・本物の usecase を使う。
// 予約・再予約・本人取消が混ざる場面と、枠の書き込み(閉じる・削除・変更・公開)が枠の行を最初に取ることを確かめる。
// 予約だけ・取消だけの場面は reservation_concurrent_test.go と reservation_cancel_concurrent_test.go にある。
// 3 つの最上位の試験は、それぞれコンテナを 1 つ立てる(名は scripts/ci/docker-tests.txt に書く)。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// 定員と同じ人数の予約は 1 人も断られない。再予約と新規が同じ残りの席を争うと、残りの席の数だけ成功する。
// 同じ利用者の予約と取消が混ざっても、デッドロックもロックの待ちの時間切れも起きず、履歴は切れ目なくつながる。
func TestReservationRepository_Concurrent_Mixed(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	t.Run("32 人 × 定員 32", func(t *testing.T) {
		e.reset(t, rsvWorkers)
		for round := range rsvRounds {
			s := e.publishedSlot(t, rsvWorkers)
			tl := fireTogether(rsvWorkers, func(i int) error {
				_, err := e.res.Reserve(ctx, e.users[i], s.PublicID)
				return err
			})
			expectTally(t, tl, rsvWorkers, usecase.CodeCapacityExceeded, 0)
			c := e.count(t, s.ID)
			if c != (dbCount{rows: rsvWorkers, active: rsvWorkers, histories: rsvWorkers}) || e.remaining(t, s.PublicID) != 0 {
				t.Fatalf("周 %d: DB の数 %+v・残席 %d, want 行・有効・履歴が %d・残席 0", round, c, e.remaining(t, s.PublicID), rsvWorkers)
			}
			e.checkHistory(t, s.ID)
		}
	})

	t.Run("定員 4・有効 2 の枠へ、再予約 6 本と新規 6 本", func(t *testing.T) {
		e.reset(t, 14) // 0〜1: 有効・2〜7: 本人取消済み・8〜13: 初めて
		for round := range rsvRounds {
			s := e.publishedSlot(t, 4)
			for i, u := range e.users[:8] {
				st := entity.ReservationActive
				if i >= 2 {
					st = entity.ReservationCancelledByUser
				}
				seedReservation(t, e.db, s.ID, u.UserID, st)
			}
			rebooks, news := &tally{}, &tally{}
			fireTogether(12, func(i int) error {
				_, err := e.res.Reserve(ctx, e.users[2+i], s.PublicID)
				if i < 6 {
					rebooks.add(err)
				} else {
					news.add(err)
				}
				return nil
			})
			ok, full := rebooks.ok+news.ok, rebooks.codes[usecase.CodeCapacityExceeded]+news.codes[usecase.CodeCapacityExceeded]
			if ok != 2 || full != 10 || rebooks.failed()+news.failed() != 10 {
				t.Fatalf("周 %d: 成功 %d・capacity-exceeded %d, want 2・10(想定外 %v %v)", round, ok, full, rebooks.other, news.other)
			}
			c := e.count(t, s.ID)
			if c != (dbCount{rows: 8 + news.ok, active: 4, histories: 2}) || e.remaining(t, s.PublicID) != 0 {
				t.Fatalf("周 %d: DB の数 %+v・残席 %d, want 行 %d・有効 4・履歴 2・残席 0", round, c, e.remaining(t, s.PublicID), 8+news.ok)
			}
			e.checkHistory(t, s.ID)
		}
	})

	t.Run("同じ 1 人の、予約 16 本と取消 16 本", func(t *testing.T) {
		e.reset(t, 1)
		for round := range rsvRounds {
			s := e.publishedSlot(t, 5)
			id := e.reserve(t, e.users[0], s.PublicID)
			reserves, cancels := &tally{}, &tally{}
			fireTogether(32, func(i int) error {
				if i%2 == 0 {
					cancels.add(e.res.Cancel(ctx, e.users[0], id))
					return nil
				}
				_, err := e.res.Reserve(ctx, e.users[0], s.PublicID)
				reserves.add(err)
				return nil
			})
			// 断りは、予約は already-reserved・取消は invalid-state-transition だけ。デッドロックと時間切れは想定外に入る。
			if reserves.ok+reserves.codes[usecase.CodeAlreadyReserved] != 16 || cancels.ok+cancels.codes[usecase.CodeInvalidStateTransition] != 16 {
				t.Fatalf("周 %d: 予約 成功 %d %v 想定外 %v・取消 成功 %d %v 想定外 %v", round, reserves.ok, reserves.codes, reserves.other, cancels.ok, cancels.codes, cancels.other)
			}
			c, status := e.count(t, s.ID), e.status(t, id)
			active := 1 - cancels.ok + reserves.ok
			want := dbCount{rows: 1, active: active, histories: 1 + cancels.ok + reserves.ok}
			if c != want || (active == 1) != (status == string(entity.ReservationActive)) || e.remaining(t, s.PublicID) != 5-active {
				t.Fatalf("周 %d: DB の数 %+v・状態 %s・残席 %d, want %+v", round, c, status, e.remaining(t, s.PublicID), want)
			}
			e.checkHistory(t, s.ID)
		}
	})

	t.Run("満席 5 の枠で、代理取消 2 本と本人取消 2 本と新規 10 本", func(t *testing.T) {
		e.reset(t, 15) // 0〜4: 予約を持つ人・5〜14: 初めて
		admin := e.admin(t)
		for round := range rsvRounds {
			s := e.publishedSlot(t, 5)
			ids := make([]string, 5)
			for i := range ids {
				ids[i] = e.reserve(t, e.users[i], s.PublicID)
			}
			cancels, reserves := &tally{}, &tally{}
			var cancelled atomic.Int32
			fireTogether(14, func(i int) error {
				if i < 4 { // 0〜1: 管理者の代理取消・2〜3: 持ち主の本人取消
					defer cancelled.Add(1)
					who := admin
					if i >= 2 {
						who = e.users[i]
					}
					cancels.add(e.res.Cancel(ctx, who, ids[i]))
					return nil
				}
				// 断られても、4 本の取消が返った後に始めた呼びの結果が出るまで呼び直す。
				for {
					last := cancelled.Load() == 4
					_, err := e.res.Reserve(ctx, e.users[1+i], s.PublicID)
					if last || !usecase.IsBusiness(err, usecase.CodeCapacityExceeded) {
						reserves.add(err)
						return nil
					}
				}
			})
			if cancels.ok != 4 || cancels.failed() != 0 {
				t.Fatalf("周 %d: 取消の成功 %d・失敗 %v %v, want 4・0", round, cancels.ok, cancels.codes, cancels.other)
			}
			expectTally(t, reserves, 4, usecase.CodeCapacityExceeded, 6)
			c, n := e.count(t, s.ID), e.notifications(t, s.ID)
			if c != (dbCount{rows: 9, active: 5, histories: 13}) || n != 2 || e.remaining(t, s.PublicID) != 0 {
				t.Fatalf("周 %d: DB の数 %+v・通知待ち %d・残席 %d, want 行 9・有効 5・履歴 13・通知待ち 2・残席 0", round, c, n, e.remaining(t, s.PublicID))
			}
			e.checkHistory(t, s.ID)
		}
	})
}

// 乱数の混在の試験の形。呼びの並び(種類・枠・利用者)は、固定の種と呼びの番号の SHA-256 から作る。種が同じなら毎回同じになる。
// 8 本の並列のどれが先に DB に届くかは固定できないので、結末は走りごとに違いうる。
const (
	rndSeed    = 20261223
	rndCalls   = 200
	rndWorkers = 8
	rndUsers   = 20
)

type rndCall struct {
	kind, slot, user, pick int
}

const (
	rndReserve = iota // 利用者 user の予約(取消済みの行があれば再予約)
	rndCancel         // その枠の有効な予約の pick 番目を、持ち主が取り消す
	rndRebook         // その枠の本人取消済みの予約の pick 番目の持ち主が、予約し直す
)

func rndPlan() []rndCall {
	plan := make([]rndCall, rndCalls)
	for i := range plan {
		h := sha256.Sum256(fmt.Appendf(nil, "%d/%d", rndSeed, i))
		kind := rndReserve
		switch n := int(h[0]) % 10; {
		case n >= 8:
			kind = rndRebook
		case n >= 5:
			kind = rndCancel
		}
		plan[i] = rndCall{kind: kind, slot: int(h[1]) % 3, user: int(h[2]) % rndUsers, pick: int(binary.BigEndian.Uint16(h[3:5]))}
	}
	return plan
}

// pickReservation は、枠の中で状態が status の予約の pick 番目(id の順)の、公開 ID と持ち主を返す。無ければ ok=false。
func (e *rsvEnv) pickReservation(ctx context.Context, slotID int64, status entity.ReservationStatus, pick int) (string, usecase.Actor, bool, error) {
	rows, err := e.db.QueryContext(ctx, `SELECT public_id, user_id FROM reservations WHERE slot_id = ? AND status = ? ORDER BY id`, slotID, string(status))
	if err != nil {
		return "", usecase.Actor{}, false, err
	}
	defer rows.Close()
	var ids []string
	var owners []int64
	for rows.Next() {
		var id string
		var owner int64
		if err := rows.Scan(&id, &owner); err != nil {
			return "", usecase.Actor{}, false, err
		}
		ids, owners = append(ids, id), append(owners, owner)
	}
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return "", usecase.Actor{}, false, err
	}
	n := pick % len(ids)
	for _, u := range e.users {
		if u.UserID == owners[n] {
			return ids[n], u, true, nil
		}
	}
	return "", usecase.Actor{}, false, errors.New("予約の持ち主が試験の利用者にいない")
}

// replay は、枠の履歴を id の順(枠の行のロックの下で足されるので、確定の順)にたどり、
// どの時点でも有効な予約が定員を超えないことを確かめ、終わりの有効な数を返す。
func (e *rsvEnv) replay(t *testing.T, s entity.Slot) int {
	t.Helper()
	rows, err := e.db.Query(`SELECT h.from_status, h.to_status FROM reservation_histories h
JOIN reservations r ON r.id = h.reservation_id WHERE r.slot_id = ? ORDER BY h.id`, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	active := 0
	for rows.Next() {
		var from sql.NullString
		var to string
		if err := rows.Scan(&from, &to); err != nil {
			t.Fatal(err)
		}
		if from.String == string(entity.ReservationActive) {
			active--
		}
		if to == string(entity.ReservationActive) {
			active++
		}
		if active > s.Capacity {
			t.Fatalf("定員 %d の枠の有効な予約が途中で %d になった", s.Capacity, active)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return active
}

// 予約・取消・再予約を、枠 3 つ(定員 2・3・5)へ 20 人が合計 200 回、8 本の並列で無作為に呼ぶ。
// 終わった後に DB を直接読み、定員・履歴の切れ目の無さ・成功した状態の変更の数を確かめる。
func TestReservationRepository_Concurrent_Random(t *testing.T) {
	e := newRsvEnv(t)
	e.reset(t, rndUsers)
	slots := []entity.Slot{e.publishedSlot(t, 2), e.publishedSlot(t, 3), e.publishedSlot(t, 5)}
	t.Logf("乱数の種 %d・呼び %d 回・並列 %d 本", rndSeed, rndCalls, rndWorkers)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // 2 分で終わらなければ失敗
	defer cancel()

	calls := make(chan rndCall, rndCalls)
	for _, c := range rndPlan() {
		calls <- c
	}
	close(calls)

	unknown := make(chan struct{}, rndCalls) // 有効な予約が無い枠の取消は、存在しない ID で呼ぶ(404)
	one := func(c rndCall) error {
		s := slots[c.slot]
		actor := e.users[c.user]
		switch c.kind {
		case rndCancel:
			id, owner, ok, err := e.pickReservation(ctx, s.ID, entity.ReservationActive, c.pick)
			if err != nil {
				return err
			}
			if !ok {
				unknown <- struct{}{}
				return e.res.Cancel(ctx, actor, entity.NewPublicID())
			}
			return e.res.Cancel(ctx, owner, id)
		case rndRebook:
			_, owner, ok, err := e.pickReservation(ctx, s.ID, entity.ReservationCancelledByUser, c.pick)
			if err != nil {
				return err
			}
			if ok {
				actor = owner
			}
		}
		_, err := e.res.Reserve(ctx, actor, s.PublicID)
		return err
	}
	tl := &tally{}
	fireTogether(rndWorkers, func(int) error {
		for c := range calls {
			tl.add(one(c))
		}
		return nil
	})
	if ctx.Err() != nil {
		t.Fatalf("種 %d: 2 分で終わらない: %v", rndSeed, ctx.Err())
	}

	allowed := tl.codes[usecase.CodeCapacityExceeded] + tl.codes[usecase.CodeAlreadyReserved] + tl.codes[usecase.CodeInvalidStateTransition]
	if len(tl.other) != 0 || tl.notFound != len(unknown) || tl.ok+allowed+tl.notFound != rndCalls {
		t.Fatalf("種 %d: 成功 %d・断り %v・404 %d(want %d)・想定外 %v", rndSeed, tl.ok, tl.codes, tl.notFound, len(unknown), tl.other)
	}
	histories, rows := 0, 0
	for _, s := range slots {
		c := e.count(t, s.ID)
		if active := e.replay(t, s); active != c.active || c.active > s.Capacity || e.remaining(t, s.PublicID) != s.Capacity-c.active {
			t.Fatalf("種 %d: 定員 %d の枠: DB の数 %+v・履歴から数えた有効 %d", rndSeed, s.Capacity, c, active)
		}
		e.checkHistory(t, s.ID)
		histories, rows = histories+c.histories, rows+c.rows
	}
	if histories != tl.ok || rows > rndUsers*len(slots) {
		t.Fatalf("種 %d: 履歴 %d 行(want 成功 %d)・予約の行 %d(上限 %d)", rndSeed, histories, tl.ok, rows, rndUsers*len(slots))
	}
	// 場面が空振りでないこと: 新規・取消・再予約・定員超過がどれも 1 回は起きる。
	var news, cancels, rebooks int
	if err := e.db.QueryRow(`SELECT COALESCE(SUM(from_status IS NULL), 0), COALESCE(SUM(to_status = 'cancelled_by_user'), 0),
COALESCE(SUM(from_status = 'cancelled_by_user'), 0) FROM reservation_histories`).Scan(&news, &cancels, &rebooks); err != nil {
		t.Fatal(err)
	}
	t.Logf("新規 %d・取消 %d・再予約 %d・断り %v・404 %d", news, cancels, rebooks, tl.codes, tl.notFound)
	if news == 0 || cancels == 0 || rebooks == 0 || tl.codes[usecase.CodeCapacityExceeded] == 0 {
		t.Fatalf("種 %d: 起きていない場面がある: 新規 %d・取消 %d・再予約 %d・定員超過 %d", rndSeed, news, cancels, rebooks, tl.codes[usecase.CodeCapacityExceeded])
	}
}

// 枠の書き込み(閉じる・削除・変更・公開)は、枠の行を最初にロックする。別のトランザクションが枠の行を握っている間は
// 通らず、握った側が確定した内容を読んで判断する。握る側は LockByPublicID を使わず、SQL で行をロックする。
func TestReservationRepository_Concurrent_SlotWrites(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e.reset(t, 1)
	admin := e.admin(t)

	// addReservation は、握っているトランザクションの中で、利用者 0 の予約を 1 行入れる。
	addReservation := func(status entity.ReservationStatus) func(*sql.Tx, entity.Slot) error {
		return func(tx *sql.Tx, s entity.Slot) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO reservations (public_id, slot_id, user_id, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
				entity.NewPublicID(), s.ID, e.users[0].UserID, string(status), rsvClockNow, rsvClockNow)
			return err
		}
	}
	title := "別の名"
	cases := []struct {
		name   string
		start  entity.SlotStatus
		change func(*sql.Tx, entity.Slot) error // 握っている間に入れる変更
		op     func(entity.Slot) error
		want   usecase.Code
		after  entity.SlotStatus
	}{
		{"閉じる", entity.SlotPublished, addReservation(entity.ReservationActive),
			func(s entity.Slot) error { return e.slotU.Close(ctx, admin, s.PublicID) },
			usecase.CodeSlotHasActiveReservations, entity.SlotPublished},
		{"削除", entity.SlotPublished, addReservation(entity.ReservationCancelledByUser),
			func(s entity.Slot) error { return e.slotU.Delete(ctx, admin, s.PublicID) },
			usecase.CodeSlotHasReservationHistory, entity.SlotPublished},
		{"変更", entity.SlotPublished, addReservation(entity.ReservationActive),
			func(s entity.Slot) error {
				return e.slotU.Update(ctx, admin, s.PublicID, usecase.UpdateSlotInput{Title: &title})
			},
			usecase.CodeUpdateNotAllowed, entity.SlotPublished},
		{"公開", entity.SlotDraft,
			func(tx *sql.Tx, s entity.Slot) error {
				_, err := tx.ExecContext(ctx, `UPDATE slots SET status = ? WHERE id = ?`, string(entity.SlotPublished), s.ID)
				return err
			},
			func(s entity.Slot) error { return e.slotU.Publish(ctx, admin, s.PublicID) },
			usecase.CodeInvalidStateTransition, entity.SlotPublished},
	}
	for _, c := range cases {
		t.Run(c.name+"は枠の行を先にロックし、確定した内容で判断する", func(t *testing.T) {
			s := seedSlot(t, e.slots, "枠", 5, "2026-11-10 10:00:00", "2026-11-09 18:00:00", c.start)
			holder, err := e.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback() }() // 途中で失敗しても握りを残さない(commit の後は何もしない)
			var n int64
			if err := holder.QueryRowContext(ctx, `SELECT id FROM slots WHERE public_id = ? FOR UPDATE`, s.PublicID).Scan(&n); err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() { result <- c.op(s) }()
			mustWait(t, result)
			if err := c.change(holder, s); err != nil {
				t.Fatal(err)
			}
			if err := holder.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-result; !usecase.IsBusiness(err, c.want) {
				t.Fatalf("err = %v, want %s", err, c.want)
			}
			got, err := e.slots.GetWithRemaining(ctx, s.PublicID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != c.after || got.Title != "枠" {
				t.Fatalf("断られた呼びが枠を変えた: 状態 %s・表示名 %s", got.Status, got.Title)
			}
		})
	}
}
