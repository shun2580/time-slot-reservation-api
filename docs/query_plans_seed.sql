-- docs/query_plans.md の測定に使う、作り物のデータを入れる SQL。使い捨ての空のデータベースにだけ流す。
-- 前提: migrations/ の up を番号順に当てた直後の、行が 1 つも無いデータベース。
-- 流し終えると、作業用の表(d・seq・plan・pubrn)は消える。
--
-- 件数と割合は次の 1 行で変える。左から、枠の件数、予約の件数、利用者の件数、
-- 開始が「今」より後の公開の枠のうち満席にする割合(%)。
-- 「満席が多い」場面の組では、この割合を 95 にする。
SET @S := 1000, @R := 10000, @U := 1000, @FF := 20;

-- 乱れは CRC32(種の値・札・番号) だけで作る。同じ件数なら、何度流しても同じデータになる。
SET @seed := 524;
-- 「今」は 2026-12-24 12:00:00(JST)に固定する(実行した日に依らないように、字で書く)。

CREATE TABLE d (i INT PRIMARY KEY);
INSERT INTO d VALUES (0),(1),(2),(3),(4),(5),(6),(7),(8),(9);
CREATE TABLE seq (n INT PRIMARY KEY);
INSERT INTO seq
SELECT x.n FROM (SELECT a.i + 10*b.i + 100*c.i + 1000*e.i + 10000*f.i + 100000*g.i + 1 AS n
  FROM d a, d b, d c, d e, d f, d g) x
WHERE x.n <= GREATEST(@S, @U) ORDER BY x.n;

INSERT INTO users (id, keycloak_sub, created_at, updated_at)
SELECT n, CONCAT('sub-', LPAD(n, 8, '0')), TIMESTAMP'2026-12-24 12:00:00' - INTERVAL 800 DAY, TIMESTAMP'2026-12-24 12:00:00' - INTERVAL 800 DAY
FROM seq WHERE n <= @U ORDER BY n;

-- 枠: id の先頭 9 割は、開始が「今」より前の 730 日に並ぶ。残り 1 割は「今」より後の 90 日に並ぶ。
-- どちらも前後 36 時間ずらし、時の単位にそろえる。定員は 5・10・20・30。
-- 締切は約 7 割が開始の 24 時間前、残りは開始と同じ。状態は下書き約 5%、終了受付 約 5%、公開 約 90%。
SET @P := FLOOR(@S * 9 / 10);
SET @F := @S - @P;
INSERT INTO slots (id, public_id, title, capacity, start_at, end_at, reservation_deadline_at, status, created_at, updated_at)
SELECT t.n,
  CONCAT(SUBSTR(t.m,1,8),'-',SUBSTR(t.m,9,4),'-',SUBSTR(t.m,13,4),'-',SUBSTR(t.m,17,4),'-',SUBSTR(t.m,21,12)),
  CONCAT('slot ', t.n),
  ELT(1 + CRC32(CONCAT(@seed,':cap:',t.n)) % 4, 5, 10, 20, 30),
  t.start_at, t.start_at + INTERVAL 1 HOUR,
  IF(CRC32(CONCAT(@seed,':dl:',t.n)) % 10 < 7, t.start_at - INTERVAL 24 HOUR, t.start_at),
  CASE WHEN CRC32(CONCAT(@seed,':st:',t.n)) % 100 < 5 THEN 'draft'
       WHEN CRC32(CONCAT(@seed,':st:',t.n)) % 100 < 10 THEN 'closed'
       ELSE 'published' END,
  LEAST(t.start_at, TIMESTAMP'2026-12-24 12:00:00') - INTERVAL 60 DAY, LEAST(t.start_at, TIMESTAMP'2026-12-24 12:00:00') - INTERVAL 60 DAY
FROM (
  SELECT s.n, MD5(CONCAT(@seed,':slot:',s.n)) AS m,
    IF(s.n <= @P,
       LEAST(TIMESTAMP'2026-12-24 12:00:00' - INTERVAL 730 DAY + INTERVAL (FLOOR((s.n-1) * 730*24 / @P) + CAST(CRC32(CONCAT(@seed,':j:',s.n)) % 73 AS SIGNED) - 36) HOUR, TIMESTAMP'2026-12-24 12:00:00' - INTERVAL 1 HOUR),
       GREATEST(TIMESTAMP'2026-12-24 12:00:00' + INTERVAL (FLOOR((s.n-@P-1) * 90*24 / @F) + CAST(CRC32(CONCAT(@seed,':j:',s.n)) % 73 AS SIGNED) - 36) HOUR, TIMESTAMP'2026-12-24 12:00:00' + INTERVAL 1 HOUR)
    ) AS start_at
  FROM seq s WHERE s.n <= @S
) t ORDER BY t.n;

-- 枠ごとの予約の数を先に決める。下書きは予約なし。終了受付の枠は取り消した予約だけが 0〜4 件。
-- 公開の枠は 2 割が満席(開始が後の枠は @FF %)、残りは有効な予約が定員の 8 割まで。取り消した予約は 0〜3 件。
CREATE TABLE plan (slot_id BIGINT PRIMARY KEY, n_active INT NOT NULL, n_cancel INT NOT NULL);
INSERT INTO plan
SELECT id,
  CASE WHEN status <> 'published' THEN 0
       WHEN CRC32(CONCAT(@seed,':full:',id)) % 100 < IF(start_at > TIMESTAMP'2026-12-24 12:00:00', @FF, 20) THEN capacity
       ELSE CRC32(CONCAT(@seed,':act:',id)) % (FLOOR(capacity * 8 / 10) + 1) END,
  CASE status WHEN 'draft' THEN 0 WHEN 'closed' THEN CRC32(CONCAT(@seed,':cc:',id)) % 5 ELSE CRC32(CONCAT(@seed,':cnc:',id)) % 4 END
FROM slots ORDER BY id;

-- 予約の総数を @R にそろえる。足りない分は、公開の枠に取り消した予約として均等に足す(定員には影響しない)。
SET @deficit := @R - (SELECT SUM(n_active + n_cancel) FROM plan);
SELECT @deficit AS deficit_before_topup;
SET @npub := (SELECT COUNT(*) FROM slots WHERE status = 'published');
CREATE TABLE pubrn (rn INT NOT NULL, slot_id BIGINT PRIMARY KEY);
INSERT INTO pubrn SELECT ROW_NUMBER() OVER (ORDER BY id), id FROM slots WHERE status = 'published';
UPDATE plan p JOIN pubrn q ON q.slot_id = p.slot_id
  SET p.n_cancel = p.n_cancel + FLOOR(@deficit / @npub) + IF(q.rn <= MOD(@deficit, @npub), 1, 0);

-- 予約の行。同じ枠の中で利用者は重ならない。
-- 利用者の id=1 は予約の特に多い利用者で、下書きでない枠のうち id の末尾が 3 の枠に 1 件ずつ持つ。
INSERT INTO reservations (public_id, slot_id, user_id, status, created_at, updated_at)
SELECT CONCAT(SUBSTR(x.m,1,8),'-',SUBSTR(x.m,9,4),'-',SUBSTR(x.m,13,4),'-',SUBSTR(x.m,17,4),'-',SUBSTR(x.m,21,12)),
  x.slot_id, x.user_id, x.status, x.created_at, x.created_at
FROM (
  SELECT MD5(CONCAT(@seed,':r:',p.slot_id,':',k.n)) AS m,
    p.slot_id,
    IF(p.slot_id % 10 = 3 AND k.n = 1 + CRC32(CONCAT(@seed,':hk:',p.slot_id)) % (p.n_active + p.n_cancel),
       1,
       2 + ((CRC32(CONCAT(@seed,':u:',p.slot_id)) + k.n * 7919) % (@U - 1))) AS user_id,
    CASE WHEN k.n <= p.n_active THEN 'active'
         WHEN CRC32(CONCAT(@seed,':cs:',p.slot_id,':',k.n)) % 10 < 9 THEN 'cancelled_by_user'
         ELSE 'cancelled_by_admin' END AS status,
    LEAST(s.reservation_deadline_at, TIMESTAMP'2026-12-24 12:00:00') - INTERVAL (1 + CRC32(CONCAT(@seed,':ra:',p.slot_id,':',k.n)) % 720) HOUR AS created_at,
    k.n AS k
  FROM plan p
  JOIN slots s ON s.id = p.slot_id
  JOIN seq k ON k.n <= p.n_active + p.n_cancel
) x
ORDER BY x.created_at, x.slot_id, x.k;

DROP TABLE d, seq, plan, pubrn;
ANALYZE TABLE users, slots, reservations;

-- 入った件数(打ち直した時は、docs/query_plans.md の件数の表と同じになる)。
SELECT 'users' AS t, COUNT(*) AS n FROM users UNION ALL SELECT 'slots', COUNT(*) FROM slots UNION ALL SELECT 'reservations', COUNT(*) FROM reservations;
SELECT status, start_at > TIMESTAMP'2026-12-24 12:00:00' AS future, COUNT(*) AS n FROM slots GROUP BY status, future ORDER BY status, future;
SELECT status, COUNT(*) AS n FROM reservations GROUP BY status ORDER BY status;
SELECT COUNT(*) AS heavy_user_reservations FROM reservations WHERE user_id = 1;
