package repotest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// この file の試験は container を立てず、Docker を要しない。起こし直しの規則(startReady・waitPing)に
// 偽の「起こす」「Ping」「止める」を渡し、短い時間で規則を確かめる。

// fatalStop は fakeT.Fatalf が呼びを打ち切る印(testing.T の Fatalf が Goexit で打ち切るのに当たる)。
type fatalStop struct{}

// fakeT は startT の偽物。Fatalf の文面と Logf の行と Cleanup を覚える。
type fakeT struct {
	logs     []string
	fatal    string
	fataled  bool
	cleanups []func()
}

func (f *fakeT) Helper() {}

func (f *fakeT) Logf(format string, args ...any) {
	f.logs = append(f.logs, fmt.Sprintf(format, args...))
}

func (f *fakeT) Fatalf(format string, args ...any) {
	f.fatal = fmt.Sprintf(format, args...)
	f.fataled = true
	panic(fatalStop{})
}

func (f *fakeT) Cleanup(fn func()) { f.cleanups = append(f.cleanups, fn) }

// runCleanups は試験の終わりの t.Cleanup を、後に登録した物から順に呼ぶ。
func (f *fakeT) runCleanups() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
	f.cleanups = nil
}

// call は fn を呼び、Fatalf で打ち切られたかを返す。
func (f *fakeT) call(fn func()) (fataled bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(fatalStop); !ok {
				panic(r)
			}
			fataled = true
		}
	}()
	fn()
	return false
}

// restartLines は「MySQL container restart」を含む行だけを返す。
func (f *fakeT) restartLines() []string {
	var lines []string
	for _, l := range f.logs {
		if strings.Contains(l, "MySQL container restart") {
			lines = append(lines, l)
		}
	}
	return lines
}

// refusedErr は本物の dial の拒みと同じ包みの error(dial の OpError が ECONNREFUSED を包む)を、
// label を付けて作る。
func refusedErr(label string) error {
	op := &net.OpError{
		Op:   "dial",
		Net:  "tcp",
		Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1},
		Err:  os.NewSyscallError("connect", syscall.ECONNREFUSED),
	}
	return fmt.Errorf("%s: %w", label, op)
}

// fakeStarts は偽の container の並び。i 番目(1 から)の container の Ping は pings[i] が決める。
type fakeStarts struct {
	pings    map[int]func(call int) error // container の番号 → その Ping の n 回目の結果
	events   []string                     // "start 1" "stop 1" ... の順
	starts   int
	stops    map[int]int
	startAt  []time.Time
	pingN    map[int]int
	failWith map[int]error // この番号の container は起こす所で失敗する
}

func newFakeStarts() *fakeStarts {
	return &fakeStarts{
		pings: map[int]func(int) error{},
		stops: map[int]int{},
		pingN: map[int]int{},
	}
}

func (f *fakeStarts) start(ctx context.Context) (*mysqlHandle, error) {
	f.starts++
	n := f.starts
	f.startAt = append(f.startAt, time.Now())
	f.events = append(f.events, fmt.Sprintf("start %d", n))
	h := &mysqlHandle{
		dsn: fmt.Sprintf("fake-%d", n),
		ping: func(ctx context.Context) error {
			f.pingN[n]++
			if fn, ok := f.pings[n]; ok {
				return fn(f.pingN[n])
			}
			return refusedErr(fmt.Sprintf("container %d", n))
		},
		stop: func() {
			f.stops[n]++
			f.events = append(f.events, fmt.Sprintf("stop %d", n))
		},
	}
	if err := f.failWith[n]; err != nil {
		return h, err
	}
	return h, nil
}

// shortPolicy は試験用の短い決まり。上限の回数は本物の maxRestarts のまま。
func shortPolicy(grace time.Duration) restartPolicy {
	return restartPolicy{grace: grace, maxRestarts: maxRestarts, interval: 2 * time.Millisecond}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRestart_RefusedForTheGraceRestarts(t *testing.T) {
	ft := &fakeT{}
	fs := newFakeStarts()
	// 1 つ目は拒み続け、2 つ目は最初の Ping で通る。
	fs.pings[2] = func(int) error { return nil }
	afterCalls := 0

	var got *mysqlHandle
	fataled := ft.call(func() {
		got = startReady(ft, context.Background(), shortPolicy(40*time.Millisecond), fs.start, func(*mysqlHandle) { afterCalls++ })
	})
	if fataled {
		t.Fatalf("起こし直しの後の成功が失敗になった: %s", ft.fatal)
	}
	if got == nil || got.dsn != "fake-2" {
		t.Fatalf("返った container = %+v, 2 つ目のはず", got)
	}
	if fs.starts != 2 {
		t.Errorf("起こした数 = %d, 2 のはず", fs.starts)
	}
	// 次を起こす前に、拒まれた container を止める。成功の時点で止めたのは 1 つ目の 1 回だけ。
	if want := []string{"start 1", "stop 1", "start 2"}; !equalStrings(fs.events, want) {
		t.Errorf("順 = %v, %v のはず(次の前に拒まれた container を止める)", fs.events, want)
	}
	if fs.stops[2] != 0 {
		t.Errorf("成功した container を止めた: stops[2] = %d", fs.stops[2])
	}
	if lines := ft.restartLines(); len(lines) != 1 {
		t.Errorf("起こし直しの行 = %d 行 %q, 1 行のはず", len(lines), lines)
	}
	if afterCalls != 1 {
		t.Errorf("待ちの後の処理の呼び = %d, 1 のはず", afterCalls)
	}
	// 試験の終わりに、起こした container は 1 つずつ丁度 1 度だけ止まる。
	ft.runCleanups()
	for n := 1; n <= 2; n++ {
		if fs.stops[n] != 1 {
			t.Errorf("container %d を止めた回数 = %d, 1 のはず", n, fs.stops[n])
		}
	}
}

func TestRestart_StopsAfterTheLimit(t *testing.T) {
	if p := mysqlRestartPolicy(); p.grace != refusedGrace || p.maxRestarts != maxRestarts {
		t.Fatalf("使う決まり = %+v, 定数(%v, %d)のはず", p, refusedGrace, maxRestarts)
	}
	if maxRestarts != 2 {
		t.Fatalf("maxRestarts = %d, 2 のはず", maxRestarts)
	}

	ft := &fakeT{}
	fs := newFakeStarts() // どの container も拒み続ける
	afterCalls := 0
	fataled := ft.call(func() {
		startReady(ft, context.Background(), shortPolicy(30*time.Millisecond), fs.start, func(*mysqlHandle) { afterCalls++ })
	})
	if !fataled {
		t.Fatal("全ての container が拒まれたのに、呼びが成功した")
	}
	if fs.starts != 3 {
		t.Errorf("起こした数 = %d, 丁度 3 のはず", fs.starts)
	}
	if afterCalls != 0 {
		t.Errorf("待ちの後の処理を呼んだ: %d", afterCalls)
	}
	// 今の文面(repotest: MySQL に接続できない: ... (最後のエラー: ...))のまま。
	if !strings.HasPrefix(ft.fatal, "repotest: MySQL に接続できない: ") || !strings.Contains(ft.fatal, "(最後のエラー: ") {
		t.Errorf("失敗の文面 = %q, 今までの形のはず", ft.fatal)
	}
	if !strings.Contains(ft.fatal, "connection refused") || !strings.Contains(ft.fatal, "container 3") {
		t.Errorf("失敗の文面に最後の container の拒みが無い: %q", ft.fatal)
	}
	// 失敗の時点で止まっているのは、拒まれて起こし直した 2 つ。3 つ目は試験の終わりに止める。
	if fs.stops[1] != 1 || fs.stops[2] != 1 || fs.stops[3] != 0 {
		t.Errorf("失敗の時点の止め = %v, 1 と 2 だけのはず", fs.stops)
	}
	ft.runCleanups()
	for n := 1; n <= 3; n++ {
		if fs.stops[n] != 1 {
			t.Errorf("container %d を止めた回数 = %d, 丁度 1 のはず", n, fs.stops[n])
		}
	}
	if lines := ft.restartLines(); len(lines) != 2 {
		t.Errorf("起こし直しの行 = %d 行, 2 行のはず: %q", len(lines), lines)
	}
}

func TestRestart_NotAfterAConnectionWorked(t *testing.T) {
	t.Run("the first ping works", func(t *testing.T) {
		ft := &fakeT{}
		fs := newFakeStarts()
		fs.pings[1] = func(int) error { return nil }
		afterCalls := 0
		fataled := ft.call(func() {
			startReady(ft, context.Background(), shortPolicy(30*time.Millisecond), fs.start, func(*mysqlHandle) { afterCalls++ })
		})
		if fataled || fs.starts != 1 || afterCalls != 1 {
			t.Fatalf("fataled=%v starts=%d after=%d, 失敗なし・1 つ・後の処理 1 回のはず(%s)", fataled, fs.starts, afterCalls, ft.fatal)
		}
		if len(ft.restartLines()) != 0 || len(ft.logs) != 0 {
			t.Errorf("何も起こし直さぬのに行がある: %q", ft.logs)
		}
		if fs.stops[1] != 0 {
			t.Errorf("成功した container を止めた: %v", fs.stops)
		}
	})

	t.Run("a refusal after the wait ends the call", func(t *testing.T) {
		ft := &fakeT{}
		fs := newFakeStarts()
		fs.pings[1] = func(int) error { return nil }
		afterErr := refusedErr("after the wait")
		afterCalls := 0
		fataled := ft.call(func() {
			startReady(ft, context.Background(), shortPolicy(30*time.Millisecond), fs.start, func(*mysqlHandle) {
				afterCalls++
				// 待ちの後(migrateUp と同じ位置)で、拒みの error で落ちる。
				ft.Fatalf("repotest: migrate up: %v", afterErr)
			})
		})
		if !fataled {
			t.Fatal("待ちの後の拒みで落ちたのに、呼びが成功した")
		}
		if !strings.Contains(ft.fatal, "connection refused") {
			t.Errorf("失敗の文面に待ちの後の error が無い: %q", ft.fatal)
		}
		if fs.starts != 1 || afterCalls != 1 {
			t.Errorf("starts=%d after=%d, 1 つ・後の処理 1 回(打ち直さぬ)のはず", fs.starts, afterCalls)
		}
		if len(ft.restartLines()) != 0 || fs.stops[1] != 0 {
			t.Errorf("待ちの後の拒みで起こし直した: logs=%q stops=%v", ft.logs, fs.stops)
		}
	})
}

func TestRestart_NotForOtherErrors(t *testing.T) {
	other := errors.New("Error 1045: Access denied") // 拒みでない error(MySQL が返した物)
	const deadline = 400 * time.Millisecond

	// failsAtDeadline は、起こし直さずに期限まで待って落ちることを確かめる。
	failsAtDeadline := func(t *testing.T, ping func(call int) error, grace time.Duration) {
		t.Helper()
		ft := &fakeT{}
		fs := newFakeStarts()
		fs.pings[1] = ping
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		fataled := ft.call(func() {
			startReady(ft, ctx, shortPolicy(grace), fs.start, func(*mysqlHandle) {})
		})
		if !fataled {
			t.Fatal("成功しない Ping なのに呼びが成功した")
		}
		if fs.starts != 1 {
			t.Errorf("起こした数 = %d, 1 のはず(起こし直さぬ)", fs.starts)
		}
		if len(ft.restartLines()) != 0 || fs.stops[1] != 0 {
			t.Errorf("起こし直した: logs=%q stops=%v", ft.logs, fs.stops)
		}
		if !strings.Contains(ft.fatal, "context deadline exceeded") {
			t.Errorf("失敗の文面 = %q, 期限の切れのはず", ft.fatal)
		}
	}

	t.Run("errors that are not a refusal for longer than the grace", func(t *testing.T) {
		failsAtDeadline(t, func(int) error { return other }, 30*time.Millisecond)
	})

	t.Run("a refusal and then one other error", func(t *testing.T) {
		// 拒み 3 回の後に拒みでない error が 1 つ。その後はまた拒みが続き、grace を超える。
		failsAtDeadline(t, func(call int) error {
			if call == 4 {
				return other
			}
			return refusedErr("after the other error")
		}, 150*time.Millisecond)
	})

	t.Run("one other error and then refusals", func(t *testing.T) {
		failsAtDeadline(t, func(call int) error {
			if call == 1 {
				return other
			}
			return refusedErr("after the first error")
		}, 150*time.Millisecond)
	})

	t.Run("a success after refusals shorter than the grace", func(t *testing.T) {
		ft := &fakeT{}
		fs := newFakeStarts()
		fs.pings[1] = func(call int) error {
			if call <= 3 {
				return refusedErr("short refusals")
			}
			return nil
		}
		afterCalls := 0
		fataled := ft.call(func() {
			startReady(ft, context.Background(), shortPolicy(10*time.Second), fs.start, func(*mysqlHandle) { afterCalls++ })
		})
		if fataled || fs.starts != 1 || afterCalls != 1 {
			t.Fatalf("fataled=%v starts=%d after=%d, 失敗なし・1 つ・後の処理 1 回のはず(%s)", fataled, fs.starts, afterCalls, ft.fatal)
		}
		if len(ft.logs) != 0 || fs.stops[1] != 0 {
			t.Errorf("起こし直した: logs=%q stops=%v", ft.logs, fs.stops)
		}
	})

	t.Run("a container that cannot be started is not restarted", func(t *testing.T) {
		ft := &fakeT{}
		fs := newFakeStarts()
		fs.failWith = map[int]error{1: refusedErr("start failed")}
		fataled := ft.call(func() {
			startReady(ft, context.Background(), shortPolicy(10*time.Millisecond), fs.start, func(*mysqlHandle) {})
		})
		if !fataled || fs.starts != 1 || len(ft.logs) != 0 {
			t.Fatalf("fataled=%v starts=%d logs=%q, 起こす所の失敗は 1 つで落ちるはず", fataled, fs.starts, ft.logs)
		}
		ft.runCleanups()
		if fs.stops[1] != 1 {
			t.Errorf("失敗した container も 1 度止める: stops=%v", fs.stops)
		}
	})
}

func TestRestart_RefusedIsRealRefusal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 開いて、閉じた loopback の port: 本物の dial は拒まれる。
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closedAddr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	var d net.Dialer
	if _, err := d.DialContext(ctx, "tcp", closedAddr); err == nil {
		t.Fatalf("閉じた port %s に dial が通った(他の program がこの port を使ったか)", closedAddr)
	} else if !isRefused(err) {
		t.Errorf("閉じた port への dial の error = %v, 拒みと読むはず", err)
	}

	// MySQL の driver を通した Ping の error も、拒みと読める。
	closedDB, err := sql.Open("mysql", "test:test@tcp("+closedAddr+")/none")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer closedDB.Close()
	if err := closedDB.PingContext(ctx); err == nil {
		t.Fatal("閉じた port への Ping が通った")
	} else if !isRefused(err) {
		t.Errorf("閉じた port への Ping の error = %v, 拒みと読むはず", err)
	}

	// 受け付けて、すぐ閉じる listener: 接続は通るので拒みではない。
	acc, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer acc.Close()
	go func() {
		for {
			c, err := acc.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	conn, err := d.DialContext(ctx, "tcp", acc.Addr().String())
	if err != nil {
		t.Fatalf("受け付ける listener への dial が通らない: %v", err)
	}
	_ = conn.Close()

	closingDB, err := sql.Open("mysql", "test:test@tcp("+acc.Addr().String()+")/none")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer closingDB.Close()
	err = closingDB.PingContext(ctx)
	if err == nil {
		t.Fatal("すぐ閉じる listener への Ping が通った")
	}
	if isRefused(err) {
		t.Errorf("受け付けた後に切れた Ping の error = %v, 拒みでないはず", err)
	}

	// 偽の error の読み: 他の error と nil は拒みでない。
	if isRefused(nil) || isRefused(errors.New("connection refused")) {
		t.Error("nil か文字だけの error を拒みと読んだ(errors.Is で ECONNREFUSED を見るはず)")
	}
	if !isRefused(refusedErr("fake")) {
		t.Error("包んだ ECONNREFUSED を拒みと読まなかった")
	}
}

func TestRestart_LogsOneLinePerRestart(t *testing.T) {
	t.Run("two restarts and a success", func(t *testing.T) {
		ft := &fakeT{}
		fs := newFakeStarts()
		fs.pings[3] = func(int) error { return nil }
		fataled := ft.call(func() {
			startReady(ft, context.Background(), shortPolicy(30*time.Millisecond), fs.start, func(*mysqlHandle) {})
		})
		if fataled || fs.starts != 3 {
			t.Fatalf("fataled=%v starts=%d (%s), 失敗なし・3 つのはず", fataled, fs.starts, ft.fatal)
		}
		lines := ft.restartLines()
		if len(lines) != 2 || len(ft.logs) != 2 {
			t.Fatalf("行 = %q, 起こし直しごとに丁度 1 行(2 行)のはず", ft.logs)
		}
		for i, want := range []string{"2 of 3", "3 of 3"} {
			if !strings.Contains(lines[i], want) {
				t.Errorf("%d 行目 %q に %q が無い", i+1, lines[i], want)
			}
			// 行に残る最後の error は、その時に拒まれた container の物。
			if !strings.Contains(lines[i], fmt.Sprintf("container %d", i+1)) || !strings.Contains(lines[i], "connection refused") {
				t.Errorf("%d 行目 %q に最後の error が無い", i+1, lines[i])
			}
		}
	})

	t.Run("a call that fails after two restarts", func(t *testing.T) {
		ft := &fakeT{}
		fs := newFakeStarts()
		fataled := ft.call(func() {
			startReady(ft, context.Background(), shortPolicy(20*time.Millisecond), fs.start, func(*mysqlHandle) {})
		})
		if !fataled {
			t.Fatal("全て拒まれたのに成功した")
		}
		if lines := ft.restartLines(); len(lines) != 2 {
			t.Errorf("起こし直しの行 = %d, 2 行のはず: %q", len(lines), ft.logs)
		}
	})

	t.Run("nothing is restarted", func(t *testing.T) {
		ft := &fakeT{}
		fs := newFakeStarts()
		fs.pings[1] = func(call int) error {
			if call == 1 {
				return refusedErr("once")
			}
			return nil
		}
		fataled := ft.call(func() {
			startReady(ft, context.Background(), shortPolicy(10*time.Second), fs.start, func(*mysqlHandle) {})
		})
		if fataled || len(ft.logs) != 0 {
			t.Errorf("fataled=%v logs=%q, 起こし直さぬ時は何も書かぬはず", fataled, ft.logs)
		}
	})
}

func TestRestart_StopsAtTheDeadline(t *testing.T) {
	const (
		grace    = 200 * time.Millisecond
		deadline = 300 * time.Millisecond // grace の 2 つ分より短い
	)
	ft := &fakeT{}
	fs := newFakeStarts() // どの container も拒み続ける
	begin := time.Now()
	ctx, cancel := context.WithDeadline(context.Background(), begin.Add(deadline))
	defer cancel()

	fataled := ft.call(func() {
		startReady(ft, ctx, shortPolicy(grace), fs.start, func(*mysqlHandle) {})
	})
	if !fataled {
		t.Fatal("期限が来たのに呼びが成功した")
	}
	if !strings.HasPrefix(ft.fatal, "repotest: MySQL に接続できない: context deadline exceeded") {
		t.Errorf("失敗の文面 = %q, 期限の切れの今までの形のはず", ft.fatal)
	}
	if elapsed := time.Since(begin); elapsed < deadline {
		t.Errorf("期限の前に落ちた: %v < %v", elapsed, deadline)
	}
	// grace の 2 つ分が期限を超えるので、3 つ目は起こさぬ。期限の後に起こした container は 0。
	if fs.starts < 1 || fs.starts > 2 {
		t.Errorf("起こした数 = %d, 1 か 2 のはず(3 つ目は期限の後)", fs.starts)
	}
	for i, at := range fs.startAt {
		if !at.Before(begin.Add(deadline)) {
			t.Errorf("%d 番目の container を期限の後に起こした: %v", i+1, at.Sub(begin))
		}
	}
	ft.runCleanups()
	for n := 1; n <= fs.starts; n++ {
		if fs.stops[n] != 1 {
			t.Errorf("container %d を止めた回数 = %d, 丁度 1 のはず", n, fs.stops[n])
		}
	}
}
