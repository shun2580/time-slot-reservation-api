# 一覧の SQL の実行計画と実行時間

枠の一覧(`GET /slots`)と自分の予約一覧(`GET /reservations`)がデータベースに送る SQL を、件数を増やした作り物のデータで測った記録。
枠の一覧の SQL は、返す分の枠を先に選び、その枠に限って有効な予約を数える形に直した。空きで絞る時は、枠を選ぶ間にも枠ごとに有効な予約を数える。ここでは直す前と直した後を並べる。自分の予約一覧の SQL は変えていない。
時間はデータベースの中の時間で、API の応答の時間ではない。

## 条件と結果

### 測った条件

| 項目 | 内容 |
|---|---|
| 直す前の SQL の版 | コミット `aab14cc7398148344a8330a32c35bb407ad52f19` |
| 直した後の SQL の版 | コミット `3d820e32a416ad7e8488b08c2d35b655b50ae839` |
| データベース | `mysql:8.4.13.1@sha256:2eefa37102820b382a2655dd5f0d3c237dc9e7101881cf8606f0552b134676ac` |
| 起動の引数 | `--default-time-zone=+09:00 --character-set-server=utf8mb4 --collation-server=utf8mb4_0900_ai_ci`。環境変数は `TZ=Asia/Tokyo`。`--network none` で、口は開かない |
| 設定 | buffer pool の大きさなどは既定のまま |
| 機械の種類 | 個人の PC の WSL2 の上の Docker。CPU の数 12、メモリ 16769966080 バイト、Docker の版 29.4.3(Docker から見える値) |
| データ | 作り物。[query_plans_seed.sql](query_plans_seed.sql) を空のデータベースに流す |
| 「今」の時刻 | `2026-12-24 12:00:00`(JST)に固定。期間の指定は `2026-12-25 00:00:00` 以上 `2027-01-25 00:00:00` 未満 |
| 打ち方 | 1 本ずつ打つ(同時の負荷は無い)。暖めの 1 度を捨てた後、`EXPLAIN ANALYZE` を 5 度打つ |
| 値の読み方 | 一番外の行の actual time の終わり(ms)。5 度の中央の値(最小〜最大) |

この文書の値は、全て 1 回の走りの物。一覧の SQL を直した PR の本文に載る値とは別の走りのため、少し違う。

件数は 3 段。

| 段 | 枠 | 予約 | 利用者 | 予約の特に多い利用者の予約 |
|---|---|---|---|---|
| 小 | 1,000 | 10,000 | 1,000 | 90 |
| 中 | 10,000 | 100,000 | 5,000 | 919 |
| 大 | 100,000 | 1,000,000 | 50,000 | 9397 |

割合はこの測定のために決めた作り物の値で、実際の利用の割合ではない。

- 枠の 9 割は開始が「今」より前の 730 日、1 割は後の 90 日。締切は約 7 割が開始の 24 時間前、残りは開始と同じ。
- 状態は下書き約 5%、終了受付 約 5%、公開 約 90%。定員は 5・10・20・30。
- 公開の枠の 2 割が満席。残りの有効な予約は定員の 8 割まで。取り消した予約も入れる。
- 「満席が多い」場面だけは、開始が後の公開の枠の 95% を満席にする。

### 結び

- 利用者の空き枠の検索(場面 1・大)は、直す前 169(167〜176) ms、直した後 0.568(0.488〜0.77) ms。
- 管理者が公開の枠だけを見る一覧(場面 5・大)は、直す前 1924(1893〜2041) ms、直した後 0.367(0.334〜0.391) ms。
- 縮み方が小さい場面は、管理者が状態を指定せず「空きがある枠だけ」で探す場面(場面 7・大)で、直す前 482(471〜535) ms、直した後 342(339〜350) ms。空きを確かめるために全部の枠の予約を数えるのは、直した後も変わらない。
- 直した後は、開始位置が深い場面(場面 6・11)は、読み飛ばす分も読むので、先頭を読む場面より時間がかかる。
- 枠の一覧で返る行の数と中身は、測った全部の場面で直す前と同じ。
- 自分の予約一覧で、予約の特に多い利用者は、大の場面 14 で 34.9(33.1〜36.4) ms(ディスクから読んだページ 0)と 949(945〜965) ms(同 16210)の両方が出た。分かれ目は確かめていない。

### 件数を増やした時

値は ms。

| 場面 | 小・直す前 | 小・直した後 | 中・直す前 | 中・直した後 | 大・直す前 | 大・直した後 |
|---|---|---|---|---|---|---|
| 1 利用者・空きだけ | 1.64(1.48〜2.02) | 0.366(0.35〜0.391) | 15.9(14.9〜21.9) | 0.391(0.371〜0.655) | 169(167〜176) | 0.568(0.488〜0.77) |
| 4 管理者・条件なし | 4.51(4.17〜4.93) | 0.435(0.395〜0.653) | 47.7(44〜55.2) | 2(1.83〜3.21) | 433(426〜441) | 16.4(15.8〜18.1) |
| 5 管理者・公開だけ | 8.51(8.18〜8.81) | 0.296(0.241〜0.36) | 94.7(91.6〜98.9) | 0.306(0.276〜0.525) | 1924(1893〜2041) | 0.367(0.334〜0.391) |

### 大の件数の場面ごと

値は ms。「SQL」の欄は下の「SQL」の節の番号で、同じ番号の場面は SQL の字が同じで引数が違う。

| 場面 | 内容 | SQL | 件数・開始位置 | 返る行の数 | 直す前 | 直した後 |
|---|---|---|---|---|---|---|
| 1 | 利用者・空きだけ | S1 | 20・0 | 20 | 169(167〜176) | 0.568(0.488〜0.77) |
| 2 | 利用者・期間の指定・空きだけ | S2 | 20・0 | 20 | 33.5(31.7〜38.4) | 0.588(0.544〜0.663) |
| 3 | 利用者・条件なし | S3 | 20・0 | 20 | 164(160〜181) | 0.457(0.392〜0.58) |
| 4 | 管理者・条件なし | S4 | 20・0 | 20 | 433(426〜441) | 16.4(15.8〜18.1) |
| 5 | 管理者・公開だけ | S5 | 20・0 | 20 | 1924(1893〜2041) | 0.367(0.334〜0.391) |
| 6 | 管理者・条件なし・深い開始位置 | S4 | 20・全部の枠の 9 割 | 20 | 490(482〜498) | 28.5(28〜33.9) |
| 7 | 管理者・空きだけ | S6 | 20・0 | 20 | 482(471〜535) | 342(339〜350) |
| 8 | 管理者・空きだけ・公開だけ | S7 | 20・0 | 20 | 1963(1927〜2038) | 0.501(0.489〜0.585) |
| 9 | 管理者・期間の指定 | S8 | 20・0 | 20 | 40.2(39.8〜43.4) | 1.37(1.35〜1.46) |
| 10 | 利用者・空きだけ・上限の件数 | S1 | 100・0 | 100 | 169(167〜228) | 1.83(1.76〜1.88) |
| 11 | 利用者・空きだけ・深い開始位置 | S1 | 20・当たる枠の 9 割 | 20 | 164(163〜166) | 36.9(35.8〜38.4) |
| 12 | 利用者・空きだけ・満席が多い | S1 | 20・0 | 20 | 224(221〜282) | 4.17(4.11〜4.58) |

### 自分の予約一覧

SQL は変えていないので、直す前と直した後に分けない。値は ms。

| 場面 | 利用者 | 開始位置 | 件数の段 | 測る前にしたこと | 5 度の間にディスクから読んだページ | 値 |
|---|---|---|---|---|---|---|
| 13 | 予約の数が中くらいの利用者 | 0 | 小 | なし | 0 | 0.0886(0.0851〜0.0953) |
| 13 | 予約の数が中くらいの利用者 | 0 | 中 | なし | 0 | 0.198(0.152〜0.281) |
| 13 | 予約の数が中くらいの利用者 | 0 | 大 | なし | 0 | 0.166(0.163〜0.22) |
| 14 | 予約の特に多い利用者 | 0 | 小 | なし | 0 | 0.379(0.361〜0.408) |
| 14 | 予約の特に多い利用者 | 0 | 中 | なし | 0 | 3.33(3.17〜3.91) |
| 14 | 予約の特に多い利用者 | 0 | 大 | 同じ SQL を流す | 0 | 34.9(33.1〜36.4) |
| 14 | 予約の特に多い利用者 | 0 | 大 | 場面 1〜6 の SQL を流す | 16210 | 949(945〜965) |
| 15 | 予約の特に多い利用者 | その利用者の予約の 9 割 | 小 | なし | 0 | 0.347(0.337〜0.67) |
| 15 | 予約の特に多い利用者 | その利用者の予約の 9 割 | 中 | なし | 0 | 3.43(3.16〜3.49) |
| 15 | 予約の特に多い利用者 | その利用者の予約の 9 割 | 大 | 同じ SQL を流す | 0 | 37.1(37〜38.4) |

「5 度の間にディスクから読んだページ」は、`Innodb_buffer_pool_reads`(buffer pool で足りず、ディスクから直に読んだ回数)が、値を取った 5 度の間に増えた数。
「測る前にしたこと」は手順の名で、その時に buffer pool に何があったかは見ていない。

- 同じ SQL を流す: `SET GLOBAL innodb_old_blocks_time = 0` にして同じ SQL を 3 度流し、既定の 1000 に戻してから測った。
- 場面 1〜6 の SQL を流す: 場面 1〜6 の直す前の SQL を 2 度ずつ流した直後に測った。
- なし: このどちらもせずに測った。

### 実行計画の要の行と読み

大の件数で、上の条件で打った 1 度目の出力から、読みに使う行を引く。

**場面 1・直す前**

```text
-> Sort: s.start_at, s.id  (actual time=176..176 rows=20 loops=1)
-> Filter: (`count(r.id)` < s.capacity)  (actual time=169..173 rows=7178 loops=1)
-> Aggregate using temporary table  (actual time=169..169 rows=8942 loops=1)
-> Filter: (s.reservation_deadline_at > TIMESTAMP'2026-12-24 12:00:00')  (cost=2258 rows=16569) (actual time=72.1..81.1 rows=8942 loops=1)
-> Index lookup on s using idx_slots_status_start_at (status='published')  (cost=2258 rows=49712) (actual time=0.17..77.6 rows=90043 loops=1)
-> Covering index lookup on r using idx_reservations_slot_status (slot_id=s.id, status='active')  (cost=0.959 rows=5.36) (actual time=0.00201..0.0033 rows=8.34 loops=8942)
```

索引 `idx_slots_status_start_at` は状態の部分だけに使われ、締切を過ぎた枠も読んでから捨てる。条件に合う枠の全部の予約を数え、一時表に集めて並べてから 20 件を返す。

**場面 1・直した後**

```text
-> Sort: s.start_at, s.id  (actual time=0.566..0.568 rows=20 loops=1)
-> Aggregate using temporary table  (actual time=0.55..0.55 rows=20 loops=1)
-> Filter: ((s.reservation_deadline_at > TIMESTAMP'2026-12-24 12:00:00') and ((select #3) < s.capacity))  (cost=8475 rows=6277) (actual time=0.249..0.358 rows=20 loops=1)
-> Index range scan on s using idx_slots_status_start_at over (status = 'published' AND '2026-12-24 12:00:00' < start_at), with index condition: ((s.`status` = 'published') and (s.start_at > TIMESTAMP'2026-12-24 12:00:00'))  (cost=8475 rows=18832) (actual time=0.224..0.235 rows=92 loops=1)
-> Covering index lookup on a using idx_reservations_slot_status (slot_id=s.id, status='active')  (cost=1.5 rows=5.36) (actual time=0.00302..0.0039 rows=5.54 loops=24)
-> Single-row index lookup on s using PRIMARY (id=`page`.id)  (cost=0.255 rows=1) (actual time=0.00127..0.0013 rows=1 loops=20)
-> Covering index lookup on r using idx_reservations_slot_status (slot_id=`page`.id, status='active')  (cost=0.986 rows=5.36) (actual time=0.00201..0.00292 rows=5.4 loops=20)
```

同じ索引を、状態と「開始が今より後」の範囲で順に読み、枠ごとに有効な予約を数えて空きを確かめながら、20 件がそろった所で止まる。返す件数の集計(`active_count`)は、返す 20 件の枠だけ。

**場面 5・直す前**

```text
-> Sort: s.start_at, s.id, limit input to 20 row(s) per chunk  (actual time=1893..1893 rows=20 loops=1)
-> Aggregate using temporary table  (actual time=1859..1859 rows=90043 loops=1)
-> Index lookup on s using idx_slots_status_start_at (status='published')  (cost=5572 rows=49712) (actual time=0.171..83.9 rows=90043 loops=1)
-> Covering index lookup on r using idx_reservations_slot_status (slot_id=s.id, status='active')  (cost=0.263 rows=5.36) (actual time=0.00192..0.00327 rows=8.37 loops=90043)
```

公開の枠の全部の予約を数える。集計に一時表を使い、一時表がディスクに出る。

**場面 5・直した後**

```text
-> Sort: s.start_at, s.id  (actual time=0.333..0.334 rows=20 loops=1)
-> Aggregate using temporary table  (actual time=0.313..0.313 rows=20 loops=1)
-> Covering index lookup on s using idx_slots_status_start_at (status='published')  (cost=5114 rows=49712) (actual time=0.0522..0.0539 rows=20 loops=1)
-> Single-row index lookup on s using PRIMARY (id=`page`.id)  (cost=0.255 rows=1) (actual time=0.00127..0.0013 rows=1 loops=20)
-> Covering index lookup on r using idx_reservations_slot_status (slot_id=`page`.id, status='active')  (cost=0.29 rows=5.36) (actual time=0.00247..0.00421 rows=10.7 loops=20)
```

索引の順がそのまま並びの順になるので、20 件を読んで止まる。

**場面 7・直した後**

```text
-> Sort: s.start_at, s.id  (actual time=342..342 rows=20 loops=1)
-> Sort: s.start_at, s.id, limit input to 20 row(s) per chunk  (cost=10143 rows=99425) (actual time=342..342 rows=20 loops=1)
-> Filter: ((select #3) < s.capacity)  (cost=10143 rows=99425) (actual time=0.0602..334 rows=81983 loops=1)
-> Table scan on s  (cost=10143 rows=99425) (actual time=0.04..13.7 rows=100000 loops=1)
-> Select #3 (subquery in condition; dependent)
-> Aggregate: count(0)  (cost=1.34 rows=1) (actual time=0.00296..0.00298 rows=1 loops=100000)
-> Covering index lookup on a using idx_reservations_slot_status (slot_id=s.id, status='active')  (cost=0.799 rows=5.36) (actual time=0.00167..0.0026 rows=7.54 loops=100000)
```

全部の枠を読み、枠ごとに有効な予約を数えてから並べる。数える量が直す前とあまり変わらないので、縮み方が小さい。

**場面 14**

```text
-> Sort: s.start_at DESC, r.id, limit input to 20 row(s) per chunk  (actual time=33.1..33.1 rows=20 loops=1)
-> Index lookup on r using idx_reservations_user_status (user_id=1)  (cost=10619 rows=22128) (actual time=0.943..16.4 rows=9397 loops=1)
```

本人の予約を `idx_reservations_user_status` で全部読み、枠を引き、開始の順に並べ替えてから 20 件を返す。並びの基準(枠の開始)が予約の表に無いので、20 件で止まれない。

## SQL

直した後の SQL を、場面 1(S1)・場面 5(S5)・自分の予約一覧(S9)について載せる。`?` には「引数」の行の値が左から入る。
ほかの番号は、条件の行が増減するだけで形は同じ。全部の字は「打ち直し方」の道具で出せる。

```sql
-- S1 利用者・空きだけ
SELECT s.id, s.public_id, s.title, s.capacity, s.start_at, s.end_at, s.reservation_deadline_at, s.status, s.created_at, s.updated_at, COUNT(r.id) AS active_count
FROM (
SELECT s.id FROM slots s
WHERE s.status = ? AND s.reservation_deadline_at > ? AND s.start_at > ? AND (SELECT COUNT(*) FROM reservations a WHERE a.slot_id = s.id AND a.status = 'active') < s.capacity
ORDER BY s.start_at ASC, s.id ASC
LIMIT ? OFFSET ?
) page
JOIN slots s ON s.id = page.id
LEFT JOIN reservations r ON r.slot_id = s.id AND r.status = 'active'
GROUP BY s.id
ORDER BY s.start_at ASC, s.id ASC
-- 引数: 'published', '2026-12-24 12:00:00', '2026-12-24 12:00:00', 20, 0
```

```sql
-- S5 管理者・公開だけ
SELECT s.id, s.public_id, s.title, s.capacity, s.start_at, s.end_at, s.reservation_deadline_at, s.status, s.created_at, s.updated_at, COUNT(r.id) AS active_count
FROM (
SELECT s.id FROM slots s
WHERE s.status = ?
ORDER BY s.start_at ASC, s.id ASC
LIMIT ? OFFSET ?
) page
JOIN slots s ON s.id = page.id
LEFT JOIN reservations r ON r.slot_id = s.id AND r.status = 'active'
GROUP BY s.id
ORDER BY s.start_at ASC, s.id ASC
-- 引数: 'published', 20, 0
```

```sql
-- S9 自分の予約一覧(利用者の id=1)
SELECT r.public_id, r.status, r.created_at, s.public_id, s.title, s.start_at, s.end_at
FROM reservations r
JOIN slots s ON s.id = r.slot_id
WHERE r.user_id = ?
ORDER BY s.start_at DESC, r.id ASC
LIMIT ? OFFSET ?
-- 引数: 1, 20, 0
```

直す前の SQL(場面 1)。

```mysql
-- S1 利用者・空きだけ
SELECT s.id, s.public_id, s.title, s.capacity, s.start_at, s.end_at, s.reservation_deadline_at, s.status, s.created_at, s.updated_at, COUNT(r.id) AS active_count
FROM slots s
LEFT JOIN reservations r ON r.slot_id = s.id AND r.status = 'active'
WHERE s.status = ? AND s.reservation_deadline_at > ?
GROUP BY s.id
HAVING COUNT(r.id) < s.capacity
ORDER BY s.start_at ASC, s.id ASC
LIMIT ? OFFSET ?
-- 引数: 'published', '2026-12-24 12:00:00', 20, 0
```

## 打ち直し方

製品のリポジトリの根で打つ。使い捨てのデータベースにだけ流し、製品を動かしているデータベースには流さない。

### 使い捨てのデータベースとデータ

```sh
docker run -d --rm --name query-plans --network none -e TZ=Asia/Tokyo -e MYSQL_ALLOW_EMPTY_PASSWORD=yes \
  mysql:8.4.13.1@sha256:2eefa37102820b382a2655dd5f0d3c237dc9e7101881cf8606f0552b134676ac \
  --default-time-zone=+09:00 --character-set-server=utf8mb4 --collation-server=utf8mb4_0900_ai_ci
until docker exec query-plans mysqladmin ping -h 127.0.0.1 -uroot --silent >/dev/null 2>&1; do sleep 2; done
my() { docker exec -i query-plans mysql -uroot --default-character-set=utf8mb4 "$@"; }
load() { # load <データベースの名> <枠> <予約> <利用者> <後の枠の満席の割合>
  my -e "CREATE DATABASE $1"
  for f in migrations/*.up.sql; do my "$1" < "$f"; done
  sed "s/^SET @S := .*/SET @S := $2, @R := $3, @U := $4, @FF := $5;/" docs/query_plans_seed.sql | my --table "$1"
}
load bench_s 1000 10000 1000 20
load bench_m 10000 100000 5000 20
load bench_l 100000 1000000 50000 20
load bench_f 100000 1000000 50000 95   # 場面 12
```

### 製品の code が送る SQL の字

次の Go の道具は、製品の code を呼んで SQL の字と引数を出力する。データベースには接続しない。コミットしないで、終えたら消す。

```go
// 打ち直し用の一時の道具(コミットしない)。製品の code を usecase から呼び、DB に送る SQL の字と引数を写し取る。DB には接続しない。
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/repository"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

var errCaptured = errors.New("captured")

// capture は DB の代わり。届いた SQL と引数を出力して、error を返す。
type capture struct{ label string }

func (c capture) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, errCaptured
}

func (c capture) QueryRowContext(context.Context, string, ...any) *sql.Row { panic("使わない") }

func (c capture) QueryContext(_ context.Context, query string, args ...any) (*sql.Rows, error) {
	values := make([]string, len(args))
	for i, a := range args {
		switch v := a.(type) {
		case time.Time:
			values[i] = "'" + v.In(entity.JST).Format(time.DateTime) + "'"
		case string:
			values[i] = "'" + v + "'"
		default:
			values[i] = fmt.Sprint(v)
		}
	}
	fmt.Printf("-- %s\n%s\n-- 引数: %s\n", c.label, query, strings.Join(values, ", "))
	return nil, errCaptured
}

type clock struct{ now time.Time }

func (c clock) Now() time.Time { return c.now }

func jst(year int, month time.Month, day, hour int) *time.Time {
	t := time.Date(year, month, day, hour, 0, 0, 0, entity.JST)
	return &t
}

func main() {
	now := jst(2026, time.December, 24, 12)
	from, to := jst(2026, time.December, 25, 0), jst(2027, time.January, 25, 0)
	published := entity.SlotPublished
	user, admin := usecase.Actor{UserID: 2}, usecase.Actor{UserID: 3, IsAdmin: true}
	wanted := func(label string) bool { return len(os.Args) == 1 || slices.Contains(os.Args[1:], label[:2]) }

	slots := []struct {
		label string
		actor usecase.Actor
		in    usecase.ListSlotsInput
	}{
		{"S1 利用者・空きだけ", user, usecase.ListSlotsInput{AvailableOnly: true}},
		{"S2 利用者・期間・空きだけ", user, usecase.ListSlotsInput{From: from, To: to, AvailableOnly: true}},
		{"S3 利用者・条件なし", user, usecase.ListSlotsInput{}},
		{"S4 管理者・条件なし", admin, usecase.ListSlotsInput{}},
		{"S5 管理者・公開だけ", admin, usecase.ListSlotsInput{Status: &published}},
		{"S6 管理者・空きだけ", admin, usecase.ListSlotsInput{AvailableOnly: true}},
		{"S7 管理者・空きだけ・公開だけ", admin, usecase.ListSlotsInput{Status: &published, AvailableOnly: true}},
		{"S8 管理者・期間", admin, usecase.ListSlotsInput{From: from, To: to}},
	}
	for _, s := range slots {
		if !wanted(s.label) {
			continue
		}
		service := usecase.NewSlotService(repository.NewSlotRepository(capture{s.label}), nil, clock{*now}, nil)
		if _, err := service.List(context.Background(), s.actor, s.in); !errors.Is(err, errCaptured) {
			panic(err)
		}
	}
	if label := "S9 自分の予約一覧(利用者の id=1)"; wanted(label) {
		service := usecase.NewReservationQueryService(repository.NewReservationReader(capture{label}))
		if _, err := service.ListMine(context.Background(), usecase.Actor{UserID: 1}, usecase.PageInput{}); !errors.Is(err, errCaptured) {
			panic(err)
		}
	}
}
```

道具を取り出して、この文書の SQL と比べる。何も出なければ同じ。

```sh
mkdir tmp_capture
awk '/^```go$/{f=1;next} /^```$/{f=0} f' docs/query_plans.md > tmp_capture/main.go
diff <(go run ./tmp_capture S1 S5 S9) <(awk '/^```sql$/{f=1;next} /^```$/{f=0} f' docs/query_plans.md)
go run ./tmp_capture   # 全部の場面の SQL と引数
rm -r tmp_capture
```

直す前の SQL は、コミット `aab14cc7398148344a8330a32c35bb407ad52f19` を別の場所に取り出して、同じ道具を動かすと出る。

### 測り方

- 出力の `?` を「引数」の行の値で左から順に置き換え、`EXPLAIN ANALYZE <その SQL>` を打つ。場面の件数・開始位置が引数と違う場合は、引数の後ろの 2 つを表の値にする。
- 暖めの 1 度を捨てた後の 5 度を取り、一番外の行の actual time の終わりの値を使う。
- 返る行は、`EXPLAIN ANALYZE` を外した SQL を `my -N <データベースの名> -e "<SQL>" | sha256sum` に通して、直す前と後で比べる。
- 終えたら `docker stop query-plans`。

## 言えない事

- 本番の時間ではない。個人の PC の 1 台で測った値で、API の応答の時間でもない。
- 同時の負荷は測っていない。複数の接続や、書き込みと混ざった時の時間は分からない。
- 書き込みの遅れ(予約・取り消し・枠の作成と変更)は測っていない。
- 索引を足した時の値は載せていない。この文書の値は、テーブル定義と索引を変えない状態の物。
- 小さな件数での体感は確かめていない。小の件数の差を、使う人が感じるかは分からない。
- 件数の割合は作り物。満席の割合、予約の多い利用者の形、枠の期間が変わると、読む行の数と時間は変わる。
- SQL に値を置いた字で測った。Go のドライバが実際に使う送り方では測っていない。
- buffer pool を広げた時の、予約の特に多い利用者の値は測っていない。
- 枠の詳細や枠の予約一覧など、ほかの SQL は測っていない。
