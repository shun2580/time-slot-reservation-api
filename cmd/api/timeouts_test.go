package main

import (
	"strconv"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/shun2580/time-slot-reservation-api/internal/config"
)

// 10 秒 < 行のロックの待ちの上限 < 要求の期限 < 応答を書く期限。10 秒の待ちは通し、1 つの待ちはロックの時間切れで終わらせ、
// 期限切れの応答が呼び手に届く時間を残す。
func TestTimeouts_lockWaitThenRequestThenWrite(t *testing.T) {
	cfg, err := config.Load(func(string) string { return "3306" })
	if err != nil {
		t.Fatal(err)
	}
	dsn, err := mysql.ParseDSN(cfg.DBDSN)
	if err != nil {
		t.Fatal(err)
	}
	seconds, err := strconv.Atoi(dsn.Params["innodb_lock_wait_timeout"])
	if err != nil {
		t.Fatalf("DSN に innodb_lock_wait_timeout が無い: %v", err)
	}
	lockWait := time.Duration(seconds) * time.Second
	if !(10*time.Second < lockWait && lockWait < requestTimeout && requestTimeout < writeTimeout) {
		t.Fatalf("10 秒 < ロックの待ち %v < 要求の期限 %v < 応答の期限 %v になっていない", lockWait, requestTimeout, writeTimeout)
	}
}
