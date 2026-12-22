package repository_test

// 予約・再予約の同時実行の試験。本物の MySQL(testcontainers)・本物の repository・本物の usecase を使い、
// 全員が待機してから一斉に始める。数えるのは、成功の数・失敗した Code ごとの数・想定外の誤りの数と、
// 終わった後に DB を直接数えた有効な予約・行・履歴の数。各場面を 10 周する(周ごとに新しい枠)。
// 4 つの最上位の試験は、それぞれコンテナを 1 つ立てる(名は scripts/ci/docker-tests.txt に書く)。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/repository"
	"github.com/shun2580/time-slot-reservation-api/internal/repository/repotest"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

const (
	rsvWorkers = 32 // 同時の本数
	rsvRounds  = 10 // 各場面の周回数
	rsvOthers  = rsvWorkers - 1
)

// 時計は 2026-11-01 09:00 に固定。枠は 11-10 10:00 開始・締切は前日 18:00(予約できる)。
var rsvClockNow = at("2026-11-01 09:00:00")

type rsvFixedClock struct{}

func (rsvFixedClock) Now() time.Time { return rsvClockNow }

type rsvEnv struct {
	db    *sql.DB
	slots *repository.SlotRepository
	res   *usecase.ReservationService
	slotU *usecase.SlotService
	txm   *repository.TxManager
	users []usecase.Actor
}

func newRsvEnv(t *testing.T) *rsvEnv {
	t.Helper()
	db := repotest.StartMySQL(t) // Docker が使えぬときは t.Fatal(Skip しない)
	db.SetMaxOpenConns(rsvWorkers + 8)
	txm := repository.NewTxManager(db)
	slots := repository.NewSlotRepository(db)
	return &rsvEnv{
		db: db, slots: slots, txm: txm,
		res:   usecase.NewReservationService(txm, rsvFixedClock{}, entity.NewPublicID),
		slotU: usecase.NewSlotService(slots, txm, rsvFixedClock{}, entity.NewPublicID),
	}
}

// reset は表を空にし、利用者 n 人と管理者 1 人を作り直す。
func (e *rsvEnv) reset(t *testing.T, n int) {
	t.Helper()
	repotest.Reset(t, e.db)
	e.users = e.users[:0]
	for i := range n {
		e.users = append(e.users, usecase.Actor{UserID: seedUser(t, e.db, fmt.Sprintf("user-%02d", i)), Sub: fmt.Sprintf("user-%02d", i)})
	}
}

func (e *rsvEnv) admin(t *testing.T) usecase.Actor {
	t.Helper()
	return usecase.Actor{UserID: seedUser(t, e.db, "admin"), Sub: "admin", IsAdmin: true}
}

func (e *rsvEnv) publishedSlot(t *testing.T, capacity int) entity.Slot {
	t.Helper()
	return seedSlot(t, e.slots, "枠", capacity, "2026-11-10 10:00:00", "2026-11-09 18:00:00", entity.SlotPublished)
}

// ---- 数える ----

type tally struct {
	mu       sync.Mutex
	ok       int
	notFound int // 枠が消えていて ErrNotFound(404)
	codes    map[usecase.Code]int
	other    []error // 想定外の誤り(500 になる物・1205・1213・漏れた 1062 を含む)
}

func (tl *tally) add(err error) {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	var be *usecase.BusinessError
	switch {
	case err == nil:
		tl.ok++
	case errors.Is(err, usecase.ErrNotFound):
		tl.notFound++
	case errors.As(err, &be):
		if tl.codes == nil {
			tl.codes = map[usecase.Code]int{}
		}
		tl.codes[be.Code]++
	default:
		tl.other = append(tl.other, err)
	}
}

func (tl *tally) failed() int {
	n := len(tl.other) + tl.notFound
	for _, c := range tl.codes {
		n += c
	}
	return n
}

// fireTogether は、n 本の fn を全員が待機してから一斉に始める。
func fireTogether(n int, fn func(i int) error) *tally {
	tl := &tally{}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			tl.add(fn(i))
		}()
	}
	close(start)
	wg.Wait()
	return tl
}

type dbCount struct{ rows, active, histories int }

func (e *rsvEnv) count(t *testing.T, slotID int64) dbCount {
	t.Helper()
	var c dbCount
	q := func(dest *int, query string) {
		if err := e.db.QueryRow(query, slotID).Scan(dest); err != nil {
			t.Fatal(err)
		}
	}
	q(&c.rows, `SELECT COUNT(*) FROM reservations WHERE slot_id = ?`)
	q(&c.active, `SELECT COUNT(*) FROM reservations WHERE slot_id = ? AND status = 'active'`)
	q(&c.histories, `SELECT COUNT(*) FROM reservation_histories h JOIN reservations r ON r.id = h.reservation_id WHERE r.slot_id = ?`)
	return c
}

// checkHistory は、予約ごとに履歴の from → to が切れ目なくつながり、最後の to が予約の status と一致することを確かめる。
func (e *rsvEnv) checkHistory(t *testing.T, slotID int64) {
	t.Helper()
	rows, err := e.db.Query(`SELECT r.id, r.status, h.from_status, h.to_status FROM reservations r
JOIN reservation_histories h ON h.reservation_id = r.id WHERE r.slot_id = ? ORDER BY r.id, h.id`, slotID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var lastID int64
	var lastTo, status string
	for rows.Next() {
		var id int64
		var st, to string
		var from sql.NullString
		if err := rows.Scan(&id, &st, &from, &to); err != nil {
			t.Fatal(err)
		}
		if id == lastID && from.String != lastTo {
			t.Errorf("予約 %d の履歴が切れている: 前の to=%s, from=%q", id, lastTo, from.String)
		}
		if id != lastID && lastID != 0 && lastTo != status {
			t.Errorf("予約 %d の最後の履歴の to=%s が status=%s と違う", lastID, lastTo, status)
		}
		lastID, lastTo, status = id, to, st
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if lastID != 0 && lastTo != status {
		t.Errorf("予約 %d の最後の履歴の to=%s が status=%s と違う", lastID, lastTo, status)
	}
}

func (e *rsvEnv) remaining(t *testing.T, publicID string) int {
	t.Helper()
	s, err := e.slots.GetWithRemaining(context.Background(), publicID)
	if err != nil {
		t.Fatal(err)
	}
	return s.Remaining
}

func expectTally(t *testing.T, tl *tally, ok int, code usecase.Code, failed int) {
	t.Helper()
	if tl.ok != ok || tl.codes[code] != failed || tl.failed() != failed || len(tl.other) != 0 {
		t.Fatalf("成功 %d(want %d)・%s %d(want %d)・失敗の計 %d・想定外 %v", tl.ok, ok, code, tl.codes[code], failed, tl.failed(), tl.other)
	}
}

// ---- 場面 ----

// 別々の 32 人が 1 つの枠へ同時に予約する(定員 5・1)と、成功は定員ちょうど、残りは全て capacity-exceeded。
// 同じ 1 人が 32 本同時に予約すると、成功は 1・残りは全て already-reserved。
func TestReservationRepository_Concurrent_Capacity(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	for _, capacity := range []int{5, 1} {
		t.Run(fmt.Sprintf("32 人 × 定員 %d", capacity), func(t *testing.T) {
			e.reset(t, rsvWorkers)
			for round := range rsvRounds {
				s := e.publishedSlot(t, capacity)
				tl := fireTogether(rsvWorkers, func(i int) error {
					_, err := e.res.Reserve(ctx, e.users[i], s.PublicID)
					return err
				})
				expectTally(t, tl, capacity, usecase.CodeCapacityExceeded, rsvWorkers-capacity)
				c := e.count(t, s.ID)
				if c != (dbCount{rows: capacity, active: capacity, histories: capacity}) || e.remaining(t, s.PublicID) != 0 {
					t.Fatalf("周 %d: DB の数 %+v・残席 %d, want 行・有効・履歴が %d・残席 0", round, c, e.remaining(t, s.PublicID), capacity)
				}
				e.checkHistory(t, s.ID)
			}
		})
	}

	t.Run("同じ 1 人 × 32 本", func(t *testing.T) {
		e.reset(t, 1)
		for round := range rsvRounds {
			s := e.publishedSlot(t, 5)
			tl := fireTogether(rsvWorkers, func(int) error {
				_, err := e.res.Reserve(ctx, e.users[0], s.PublicID)
				return err
			})
			expectTally(t, tl, 1, usecase.CodeAlreadyReserved, rsvOthers)
			if c := e.count(t, s.ID); c != (dbCount{rows: 1, active: 1, histories: 1}) || e.remaining(t, s.PublicID) != 4 {
				t.Fatalf("周 %d: DB の数 %+v", round, c)
			}
			e.checkHistory(t, s.ID)
		}
	})

	t.Run("(slot, user) の UNIQUE 違反は、生の誤りでなく already-reserved になる", func(t *testing.T) {
		e.reset(t, 1)
		s := e.publishedSlot(t, 5)
		err := e.txm.WithinTx(ctx, func(ctx context.Context, tx usecase.Tx) error {
			locked, err := tx.Slots().LockByPublicID(ctx, s.PublicID)
			if err != nil {
				return err
			}
			for range 2 { // 定員の判定を通らずに、同じ (slot, user) を 2 回入れる(最後の防壁)
				if _, err := tx.Reservations().Insert(ctx, locked, entity.Reservation{PublicID: entity.NewPublicID(), UserID: e.users[0].UserID, Status: entity.ReservationActive, CreatedAt: rsvClockNow, UpdatedAt: rsvClockNow}); err != nil {
					return err
				}
			}
			return nil
		})
		if !usecase.IsBusiness(err, usecase.CodeAlreadyReserved) {
			t.Fatalf("err = %v, want already-reserved", err)
		}
		if c := e.count(t, s.ID); c.rows != 0 {
			t.Fatalf("戻っていない: %+v", c)
		}
	})

	t.Run("履歴は、ロックした枠の予約の行にだけ足せる", func(t *testing.T) {
		e.reset(t, 1)
		a, b := e.publishedSlot(t, 5), e.publishedSlot(t, 5)
		view, err := e.res.Reserve(ctx, e.users[0], a.PublicID) // 枠 a の予約(履歴 1 行)
		if err != nil {
			t.Fatal(err)
		}
		h := usecase.ReservationHistory{ReservationID: view.Reservation.ID, To: entity.ReservationActive, ActorUserID: e.users[0].UserID, At: rsvClockNow}
		// 枠 b をロックし、同じトランザクションで枠 b の予約を 1 行入れてから、枠 a の予約の履歴を足そうとする。
		// 誤りになり、履歴は足されず、先に入れた行も残らない(トランザクションごと戻る)。
		inserted := false
		err = e.txm.WithinTx(ctx, func(ctx context.Context, tx usecase.Tx) error {
			locked, err := tx.Slots().LockByPublicID(ctx, b.PublicID)
			if err != nil {
				return err
			}
			if _, err := tx.Reservations().Insert(ctx, locked, entity.Reservation{PublicID: entity.NewPublicID(), UserID: e.users[0].UserID, Status: entity.ReservationActive, CreatedAt: rsvClockNow, UpdatedAt: rsvClockNow}); err != nil {
				return err
			}
			inserted = true
			return tx.Reservations().AddHistory(ctx, locked, h)
		})
		if !inserted || err == nil {
			t.Fatalf("別の枠をロックした履歴の書きが誤りになっていない: 先の行 %v, err = %v", inserted, err)
		}
		if c := e.count(t, a.ID); c.histories != 1 {
			t.Fatalf("履歴が増えた: %+v", c)
		}
		if c := e.count(t, b.ID); c.rows != 0 || c.histories != 0 {
			t.Fatalf("トランザクションが戻っていない: %+v", c)
		}
		// 枠 a をロックして足すと、ちょうど 1 行足される。
		err = e.txm.WithinTx(ctx, func(ctx context.Context, tx usecase.Tx) error {
			locked, err := tx.Slots().LockByPublicID(ctx, a.PublicID)
			if err != nil {
				return err
			}
			return tx.Reservations().AddHistory(ctx, locked, h)
		})
		if err != nil {
			t.Fatalf("枠 a をロックして履歴を足せない: %v", err)
		}
		if c := e.count(t, a.ID); c.histories != 2 {
			t.Fatalf("履歴 %d 行, want 2", c.histories)
		}
	})
}

// 再予約も、新規と同じ定員の確認を通る。定員 5・有効 3・本人取消済み 10 人が同時に再予約すると、成功は 2・残りは capacity-exceeded。
// 本人取消済みの同じ 1 人が 16 本同時に再予約すると、成功は 1・残りは already-reserved。どちらも行は増えない。
func TestReservationRepository_Concurrent_Rebooking(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	t.Run("定員 5・有効 3・取消済み 10 人", func(t *testing.T) {
		e.reset(t, 13)
		for round := range rsvRounds {
			s := e.publishedSlot(t, 5)
			for i, u := range e.users {
				st := entity.ReservationActive
				if i >= 3 {
					st = entity.ReservationCancelledByUser
				}
				seedReservation(t, e.db, s.ID, u.UserID, st)
			}
			tl := fireTogether(10, func(i int) error {
				_, err := e.res.Reserve(ctx, e.users[3+i], s.PublicID)
				return err
			})
			expectTally(t, tl, 2, usecase.CodeCapacityExceeded, 8)
			if c := e.count(t, s.ID); c != (dbCount{rows: 13, active: 5, histories: 2}) || e.remaining(t, s.PublicID) != 0 {
				t.Fatalf("周 %d: DB の数 %+v", round, c)
			}
			e.checkHistory(t, s.ID)
		}
	})

	t.Run("最後の 1 席を、再予約 1 本と新規 1 本が争う", func(t *testing.T) {
		e.reset(t, 6)
		for round := range rsvRounds {
			s := e.publishedSlot(t, 5)
			for i, u := range e.users[:5] { // 有効 4 人・本人取消済み 1 人(5 人目)
				st := entity.ReservationActive
				if i == 4 {
					st = entity.ReservationCancelledByUser
				}
				seedReservation(t, e.db, s.ID, u.UserID, st)
			}
			tl := fireTogether(2, func(i int) error { // 0: 5 人目の再予約・1: 6 人目の新規
				_, err := e.res.Reserve(ctx, e.users[4+i], s.PublicID)
				return err
			})
			expectTally(t, tl, 1, usecase.CodeCapacityExceeded, 1)
			var status string // 勝った方で行の数が変わる(再予約は同じ行・新規は新しい行)
			if err := e.db.QueryRow(`SELECT status FROM reservations WHERE slot_id = ? AND user_id = ?`, s.ID, e.users[4].UserID).Scan(&status); err != nil {
				t.Fatal(err)
			}
			wantRows := 6
			if status == string(entity.ReservationActive) {
				wantRows = 5
			}
			if c := e.count(t, s.ID); c != (dbCount{rows: wantRows, active: 5, histories: 1}) || e.remaining(t, s.PublicID) != 0 {
				t.Fatalf("周 %d: DB の数 %+v, want 行 %d・有効 5・履歴 1", round, c, wantRows)
			}
			e.checkHistory(t, s.ID)
		}
	})

	t.Run("取消済みの同じ 1 人 × 16 本", func(t *testing.T) {
		e.reset(t, 1)
		for round := range rsvRounds {
			s := e.publishedSlot(t, 5)
			seedReservation(t, e.db, s.ID, e.users[0].UserID, entity.ReservationCancelledByUser)
			tl := fireTogether(16, func(int) error {
				_, err := e.res.Reserve(ctx, e.users[0], s.PublicID)
				return err
			})
			expectTally(t, tl, 1, usecase.CodeAlreadyReserved, 15)
			if c := e.count(t, s.ID); c != (dbCount{rows: 1, active: 1, histories: 1}) {
				t.Fatalf("周 %d: DB の数 %+v", round, c)
			}
			e.checkHistory(t, s.ID)
		}
	})
}

// 有効な予約が 0 の枠に、別々の 16 人の予約と管理者の操作 1 本が同時に来ると、結末は 2 通りだけ。
// 閉じる: (a) 閉じるが先: 閉じるは成功・予約は全て slot-not-reservable・有効 0。
//
//	(b) 予約が先: 閉じるは slot-has-active-reservations・予約は定員ちょうど成功し、残りは capacity-exceeded。
//
// 削除:   (a) 削除が先: 削除は成功・枠は無く、予約は全て ErrNotFound(404)。
//
//	(b) 予約が先: 削除は slot-has-reservation-history・予約は定員ちょうど成功し、残りは capacity-exceeded。
//
// どちらでも「閉じた枠に有効な予約がある」状態や、予約の行が残ったままの枠の削除はできない。
func TestReservationRepository_Concurrent_CloseAndDelete(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e.reset(t, 16)
	admin := e.admin(t)

	race := func(s entity.Slot, adminOp func() error) (*tally, error) {
		var opErr error
		reserves := &tally{}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := e.res.Reserve(ctx, e.users[i], s.PublicID)
				reserves.add(err)
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			opErr = adminOp()
		}()
		close(start)
		wg.Wait()
		return reserves, opErr
	}

	t.Run("閉じる", func(t *testing.T) {
		for round := range rsvRounds {
			s := e.publishedSlot(t, 5)
			reserves, closeErr := race(s, func() error { return e.slotU.Close(ctx, admin, s.PublicID) })
			c := e.count(t, s.ID)
			switch {
			case closeErr == nil: // (a)
				if reserves.ok != 0 || reserves.codes[usecase.CodeSlotNotReservable] != 16 || c.active != 0 || len(reserves.other) != 0 || reserves.notFound != 0 {
					t.Fatalf("周 %d (a): 予約 %+v・DB %+v", round, reserves, c)
				}
			case usecase.IsBusiness(closeErr, usecase.CodeSlotHasActiveReservations): // (b)
				if reserves.ok != 5 || reserves.codes[usecase.CodeCapacityExceeded] != 11 || c.active != 5 || len(reserves.other) != 0 || reserves.notFound != 0 {
					t.Fatalf("周 %d (b): 予約 %+v・DB %+v", round, reserves, c)
				}
			default:
				t.Fatalf("周 %d: 閉じるの結果が 2 通りのどちらでもない: %v", round, closeErr)
			}
			got, err := e.slots.GetWithRemaining(ctx, s.PublicID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status == entity.SlotClosed && c.active != 0 {
				t.Fatalf("周 %d: 閉じた枠に有効な予約が %d 件ある", round, c.active)
			}
			e.checkHistory(t, s.ID)
		}
	})

	t.Run("削除", func(t *testing.T) {
		for round := range rsvRounds {
			s := e.publishedSlot(t, 5)
			reserves, delErr := race(s, func() error { return e.slotU.Delete(ctx, admin, s.PublicID) })
			c := e.count(t, s.ID)
			_, getErr := e.slots.GetWithRemaining(ctx, s.PublicID)
			switch {
			case delErr == nil: // (a)
				if reserves.ok != 0 || reserves.notFound != 16 || len(reserves.codes) != 0 || len(reserves.other) != 0 || !errors.Is(getErr, usecase.ErrNotFound) || c.rows != 0 {
					t.Fatalf("周 %d (a): 予約 %+v・DB %+v・枠の読み %v", round, reserves, c, getErr)
				}
			case usecase.IsBusiness(delErr, usecase.CodeSlotHasReservationHistory): // (b)
				if reserves.ok != 5 || reserves.codes[usecase.CodeCapacityExceeded] != 11 || reserves.notFound != 0 || len(reserves.other) != 0 || getErr != nil || c.active != 5 {
					t.Fatalf("周 %d (b): 予約 %+v・DB %+v・枠の読み %v", round, reserves, c, getErr)
				}
			default:
				t.Fatalf("周 %d: 削除の結果が 2 通りのどちらでもない: %v", round, delErr)
			}
			e.checkHistory(t, s.ID)
		}
	})
}

// 別のトランザクションが枠の行を握っている間、予約と再予約は待たされて通らず(0.7 秒)、握りを放した後に通る。
// ロックの待ちが時間切れになった時と、デッドロックで中断された時は ErrUnavailable(503)になり、業務エラーにも 500 にもならない。
func TestReservationRepository_Concurrent_SlotLock(t *testing.T) {
	e := newRsvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e.reset(t, 3)

	hold := func(t *testing.T, s entity.Slot) func() {
		t.Helper()
		locked, release := make(chan struct{}), make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- e.txm.WithinTx(ctx, func(ctx context.Context, tx usecase.Tx) error {
				if _, err := tx.Slots().LockByPublicID(ctx, s.PublicID); err != nil {
					return err
				}
				close(locked)
				<-release
				return nil
			})
		}()
		<-locked
		return func() { close(release); <-done }
	}

	for _, rebook := range []bool{false, true} {
		name := "予約"
		if rebook {
			name = "再予約"
		}
		t.Run(name+"は枠の行の握りが放されるまで待つ", func(t *testing.T) {
			s := e.publishedSlot(t, 5)
			if rebook {
				seedReservation(t, e.db, s.ID, e.users[0].UserID, entity.ReservationCancelledByUser)
			}
			releaseLock := hold(t, s)
			result := make(chan error, 1)
			go func() { _, err := e.res.Reserve(ctx, e.users[0], s.PublicID); result <- err }()
			select {
			case err := <-result:
				t.Fatalf("枠の行を握られている間に通った (err=%v)", err)
			case <-time.After(700 * time.Millisecond):
			}
			releaseLock()
			if err := <-result; err != nil {
				t.Fatalf("握りを放した後の %s が失敗: %v", name, err)
			}
			if c := e.count(t, s.ID); c.active != 1 {
				t.Fatalf("DB の数 %+v", c)
			}
		})
	}

	t.Run("ロックの待ちの時間切れは ErrUnavailable", func(t *testing.T) {
		// 接続を 2 本だけにして、2 本とも「ロックの待ち 1 秒」の設定にして池へ戻す(全体の設定は権限が要るので使わない)。
		// 接続の設定は、池へ戻しても残る。握る側と予約の側が 1 本ずつ使う。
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
		s := e.publishedSlot(t, 5)
		releaseLock := hold(t, s)
		_, err = e.res.Reserve(ctx, e.users[1], s.PublicID)
		releaseLock()
		if !errors.Is(err, usecase.ErrUnavailable) || usecase.IsBusiness(err, usecase.CodeCapacityExceeded) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		if c := e.count(t, s.ID); c.rows != 0 {
			t.Fatalf("時間切れの呼びが行を残した: %+v", c)
		}
	})

	t.Run("デッドロックで中断された方は ErrUnavailable", func(t *testing.T) {
		a, b := e.publishedSlot(t, 5), e.publishedSlot(t, 5)
		var gotA, gotB = make(chan struct{}), make(chan struct{})
		run := func(first, second entity.Slot, mine, theirs chan struct{}) error {
			return e.txm.WithinTx(ctx, func(ctx context.Context, tx usecase.Tx) error {
				if _, err := tx.Slots().LockByPublicID(ctx, first.PublicID); err != nil {
					return err
				}
				close(mine)
				<-theirs // 相手も最初の枠を握ってから、逆の順で 2 つ目を取りに行く
				_, err := tx.Slots().LockByPublicID(ctx, second.PublicID)
				return err
			})
		}
		errs := make(chan error, 2)
		go func() { errs <- run(a, b, gotA, gotB) }()
		go func() { errs <- run(b, a, gotB, gotA) }()
		e1, e2 := <-errs, <-errs
		unavailable := 0
		for _, err := range []error{e1, e2} {
			if errors.Is(err, usecase.ErrUnavailable) {
				unavailable++
			} else if err != nil {
				t.Fatalf("想定外の誤り: %v", err)
			}
		}
		if unavailable != 1 {
			t.Fatalf("ErrUnavailable の数 = %d (%v, %v), want 1(片方だけが中断される)", unavailable, e1, e2)
		}
	})
}
