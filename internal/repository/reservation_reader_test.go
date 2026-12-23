package repository_test

// 予約の読みの repository の試験(本物の MySQL)。並びの同じ値の扱い・件数に依らない問い合わせの数・
// 書き込みが行を握っている間も返ることを見る。2 つの最上位の試験は、それぞれコンテナを 1 つ立てる。

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/repository"
	"github.com/shun2580/time-slot-reservation-api/internal/repository/repotest"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// countingDB は、DB へ出した問い合わせの数を数える。
type countingDB struct {
	db *sql.DB
	n  int
}

func (c *countingDB) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	c.n++
	return c.db.ExecContext(ctx, q, args...)
}
func (c *countingDB) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	c.n++
	return c.db.QueryContext(ctx, q, args...)
}
func (c *countingDB) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	c.n++
	return c.db.QueryRowContext(ctx, q, args...)
}

// seedRsv は reservations に 1 行直接入れて、public_id を返す。
func seedRsv(t *testing.T, db *sql.DB, slotID, userID int64, status entity.ReservationStatus, createdAt time.Time) string {
	t.Helper()
	id := entity.NewPublicID()
	if _, err := db.Exec(`INSERT INTO reservations (public_id, slot_id, user_id, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, slotID, userID, string(status), createdAt, createdAt); err != nil {
		t.Fatal(err)
	}
	return id
}

func viewIDs(items []usecase.ReservationView) []string {
	out := []string{}
	for _, v := range items {
		out = append(out, v.Reservation.PublicID)
	}
	return out
}

func slotRsvIDs(items []usecase.SlotReservation) []string {
	out := []string{}
	for _, v := range items {
		out = append(out, v.PublicID)
	}
	return out
}

func TestReservationRepository_Reads(t *testing.T) {
	db := repotest.StartMySQL(t)
	ctx := context.Background()
	slots := repository.NewSlotRepository(db)
	reader := repository.NewReservationReader(db)

	t.Run("並びの値が同じ予約は予約の id の昇順。ページを分けても同じ並び", func(t *testing.T) {
		repotest.Reset(t, db)
		me := seedUser(t, db, "me")
		others := []int64{seedUser(t, db, "u1"), seedUser(t, db, "u2"), seedUser(t, db, "u3")}
		// 開始日時が同じ 3 つの枠。予約は id の順に入れるが、枠の id・利用者の id・状態の字の順は逆向きにして、
		// 索引の順がそのまま id の順にならないようにする。
		same := make([]entity.Slot, 3)
		for i := range same {
			same[i] = seedSlot(t, slots, "同じ開始", 5, "2026-11-10 10:00:00", "2026-11-09 10:00:00", entity.SlotPublished)
		}
		statuses := []entity.ReservationStatus{entity.ReservationCancelledByUser, entity.ReservationCancelledByAdmin, entity.ReservationActive}
		var mine []string
		for i := range same {
			mine = append(mine, seedRsv(t, db, same[2-i].ID, me, statuses[i], at("2026-11-01 09:00:00")))
		}
		got, err := reader.ListByUser(ctx, me, 100, 0)
		if err != nil || !slices.Equal(viewIDs(got), mine) {
			t.Fatalf("自分の一覧 = %v (%v), want %v", viewIDs(got), err, mine)
		}
		var paged []string
		for offset := range 3 {
			p, err := reader.ListByUser(ctx, me, 1, offset)
			if err != nil {
				t.Fatal(err)
			}
			paged = append(paged, viewIDs(p)...)
		}
		if !slices.Equal(paged, mine) {
			t.Fatalf("1 件ずつ = %v, want %v", paged, mine)
		}

		s := seedSlot(t, slots, "作成が同じ", 5, "2026-11-20 10:00:00", "2026-11-19 10:00:00", entity.SlotPublished)
		var onSlot []string
		for i := range others {
			onSlot = append(onSlot, seedRsv(t, db, s.ID, others[2-i], statuses[i], at("2026-11-01 09:00:00")))
		}
		list, err := reader.ListBySlot(ctx, s.ID, 100, 0)
		if err != nil || !slices.Equal(slotRsvIDs(list), onSlot) {
			t.Fatalf("枠の一覧 = %v (%v), want %v", slotRsvIDs(list), err, onSlot)
		}
		paged = nil
		for offset := range 3 {
			p, err := reader.ListBySlot(ctx, s.ID, 1, offset)
			if err != nil {
				t.Fatal(err)
			}
			paged = append(paged, slotRsvIDs(p)...)
		}
		if !slices.Equal(paged, onSlot) {
			t.Fatalf("1 件ずつ = %v, want %v", paged, onSlot)
		}
	})

	t.Run("問い合わせの数は件数に依らない(詳細 1・自分の一覧 1・枠の一覧 2)", func(t *testing.T) {
		repotest.Reset(t, db)
		me := seedUser(t, db, "me")
		big := seedSlot(t, slots, "多い枠", 100, "2026-11-10 10:00:00", "2026-11-09 10:00:00", entity.SlotPublished)
		for i := range 30 {
			seedRsv(t, db, big.ID, seedUser(t, db, entity.NewPublicID()), entity.ReservationActive, at("2026-11-01 09:00:00").Add(time.Duration(i)*time.Second))
		}
		var first string
		for range 30 {
			s := seedSlot(t, slots, "自分の枠", 5, "2026-11-10 10:00:00", "2026-11-09 10:00:00", entity.SlotPublished)
			first = seedRsv(t, db, s.ID, me, entity.ReservationActive, at("2026-11-01 09:00:00"))
		}
		counted := &countingDB{db: db}
		svc := usecase.NewReservationQueryService(repository.NewReservationReader(counted))
		admin, user := usecase.Actor{UserID: me, IsAdmin: true}, usecase.Actor{UserID: me}
		for _, limit := range []int{1, 30} {
			counted.n = 0
			page, err := svc.ListMine(ctx, user, usecase.PageInput{Limit: &limit})
			if err != nil || len(page.Items) != limit || counted.n != 1 {
				t.Fatalf("自分の一覧: %d 件・問い合わせ %d 回 (%v), want %d 件・1 回", len(page.Items), counted.n, err, limit)
			}
			counted.n = 0
			sp, err := svc.ListForSlot(ctx, admin, big.PublicID, usecase.PageInput{Limit: &limit})
			if err != nil || len(sp.Items) != limit || counted.n != 2 {
				t.Fatalf("枠の一覧: %d 件・問い合わせ %d 回 (%v), want %d 件・2 回", len(sp.Items), counted.n, err, limit)
			}
		}
		counted.n = 0
		if _, err := svc.Get(ctx, user, first); err != nil || counted.n != 1 {
			t.Fatalf("詳細: 問い合わせ %d 回 (%v), want 1 回", counted.n, err)
		}
	})
}

func TestReservationRepository_ReadsDoNotWaitForLocks(t *testing.T) {
	db := repotest.StartMySQL(t)
	ctx := context.Background()
	repotest.Reset(t, db)
	slots := repository.NewSlotRepository(db)
	me := seedUser(t, db, "me")
	s := seedSlot(t, slots, "握られる枠", 5, "2026-11-10 10:00:00", "2026-11-09 10:00:00", entity.SlotPublished)
	id := seedRsv(t, db, s.ID, me, entity.ReservationActive, at("2026-11-01 09:00:00"))

	// 別のトランザクションが、枠の行・その枠の予約の行・利用者の行を FOR UPDATE で握る。
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	for _, q := range []string{
		`SELECT id FROM slots WHERE id = ? FOR UPDATE`,
		`SELECT id FROM reservations WHERE slot_id = ? FOR UPDATE`,
		`SELECT u.id FROM users u JOIN reservations r ON r.user_id = u.id WHERE r.slot_id = ? FOR UPDATE`,
	} {
		rows, err := holder.QueryContext(ctx, q, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}

	svc := usecase.NewReservationQueryService(repository.NewReservationReader(db))
	admin, user := usecase.Actor{UserID: me, IsAdmin: true}, usecase.Actor{UserID: me}
	reads := []struct {
		name string
		read func(context.Context) (int, error)
	}{
		{"自分の一覧", func(ctx context.Context) (int, error) {
			p, err := svc.ListMine(ctx, user, usecase.PageInput{})
			return len(p.Items), err
		}},
		{"詳細(本人)", func(ctx context.Context) (int, error) {
			_, err := svc.Get(ctx, user, id)
			return 1, err
		}},
		{"詳細(管理者)", func(ctx context.Context) (int, error) {
			_, err := svc.Get(ctx, admin, id)
			return 1, err
		}},
		{"枠の一覧", func(ctx context.Context) (int, error) {
			p, err := svc.ListForSlot(ctx, admin, s.PublicID, usecase.PageInput{})
			return len(p.Items), err
		}},
	}
	for _, r := range reads {
		t.Run(r.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			began := time.Now()
			n, err := r.read(ctx)
			if took := time.Since(began); err != nil || n != 1 || took >= 700*time.Millisecond {
				t.Fatalf("握られている間の読み: %d 件・%s・err=%v, want 1 件が 0.7 秒の内", n, took, err)
			}
		})
	}
}
