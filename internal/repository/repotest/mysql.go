// Package repotest は repository の試験が共有する土台を置く。
// testcontainers-go で MySQL を立て、migrations/ を全て当てた *sql.DB を渡す。
//
// 設計:container は試験の package(試験の実行ファイル)ごとに 1 つ起こして使い回し、StartMySQL の
// 呼びごとに新しい database を作って migrations/ を当てる。試験どうしは表を共有しない。
// database は消さず、container ごと捨てる(Main)。閉じ残した取引があると DROP DATABASE は待ち続けるため。
// server 全体の値(SHOW GLOBAL STATUS 等)を読む試験は、StartOwnMySQL で専用の container を使う。
// 1つの試験の中で場面を分けたいときは Reset で表を空に戻して使い回す。
package repotest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/mysql" // mysql:// の database ソース
	_ "github.com/golang-migrate/migrate/v4/source/file"    // file:// の migration ソース
	"github.com/testcontainers/testcontainers-go"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"

	"github.com/go-sql-driver/mysql" // database/sql の "mysql" ドライバ
)

const (
	// mysqlImage は docker-compose.yml の mysql サービスと同じ版にそろえる。
	// 食い違いは TestMySQLImageMatchesCompose が検出する。
	mysqlImage = "mysql:8.4.13.1@sha256:2eefa37102820b382a2655dd5f0d3c237dc9e7101881cf8606f0552b134676ac"

	// 使い捨てコンテナ専用の値。秘密ではない。
	dbName     = "slotres_test"
	dbUser     = "test"
	dbPassword = "test"
	// rootUser は共有の container の中で、database を作って権を渡す時と、試験の終わりに接続の数 2 つを読む時に使う。mysql の module は
	// MYSQL_ROOT_PASSWORD に dbPassword と同じ値を入れる。
	rootUser = "root"

	startTimeout = 3 * time.Minute

	// refusedGrace は、一度も接続が通らず拒みだけが続く container を捨てるまでの時間。
	// 同じ container を待ち続けても、拒み続ける型は直らぬ(待ちは延ばさず、起こし直す)。
	refusedGrace = 30 * time.Second

	// maxRestarts は StartMySQL 1 回の呼びで container を起こし直せる回数の上限。
	// container は合わせて maxRestarts+1 個まで。
	maxRestarts = 2
)

// resetTables は Reset が空にする表。FK で参照される側(users・slots)が後になる順に並べる。
var resetTables = []string{"notification_outbox", "reservation_histories", "reservations", "slots", "users"}

// RepoRoot は REPO のルート(go.mod のある場所)を返す。
// この .go ファイルの位置から解決するので、試験の実行ディレクトリに依らない。
// (-trimpath でビルドした試験では runtime.Caller の位置が変わり、解決できなくなる。)
func RepoRoot() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		panic("repotest: runtime.Caller が失敗した")
	}
	// <root>/internal/repository/repotest/mysql.go
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

// MigrationsDir は migrations/ の絶対パスを返す。
func MigrationsDir() string {
	return filepath.Join(RepoRoot(), "migrations")
}

// StartMySQL は、package で 1 つの MySQL のコンテナに新しい database を作り、migrations/ を全て当てた
// *sql.DB を返す。時刻は JST にそろえる(コンテナ TZ=Asia/Tokyo、--default-time-zone=+09:00、
// 接続は parseTime=true&loc=Asia/Tokyo)。*sql.DB は t.Cleanup で閉じ、コンテナは Main が止める。
// Docker が使えぬときは Skip せず t.Fatal で失敗させる。
//
// 起こした container が一度も接続を受けず、拒まれ続けて refusedGrace たった時だけ、
// その container を止めて起こし直す(最大 maxRestarts 回)。接続が一度通った後の失敗や、
// 拒みでない失敗は起こし直さず、今までどおり落とす。起こせなかった時は、次の呼びがもう一度起こす。
// 起こした後に container が死んだ時は起こし直さず、後の呼びは database を作る所で落ちる。
func StartMySQL(t testing.TB) *sql.DB {
	t.Helper()
	db, _ := startMySQL(t)
	return db
}

// StartMySQLWithDSN は StartMySQL と同じ database を作り、その database を指す DSN も返す。
// 製品の設定(config.Load)から接続を組み立てる試験が、宛先と使い捨ての資格を読むためにある。
func StartMySQLWithDSN(t testing.TB) (*sql.DB, string) {
	t.Helper()
	return startMySQL(t)
}

// startMySQL は StartMySQL の本体。試験内で migrate を直接操る場合のために DSN も返す。
func startMySQL(t testing.TB) (*sql.DB, string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()

	dsn := newDatabase(t, ctx, sharedFor(t, ctx))
	db, err := openPool(dsn)
	if err != nil {
		t.Fatalf("repotest: sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	migrateUp(t, dsn)
	return db, dsn
}

// StartOwnMySQL は、この呼びだけの MySQL のコンテナを立て、migrations/ を全て当てた *sql.DB を返す。
// server 全体の値を読む試験のためにある。コンテナは t.Cleanup で止める。
func StartOwnMySQL(t testing.TB) *sql.DB {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()

	h := startReady(t, ctx, mysqlRestartPolicy(), containerStarter(t.Logf), func(h *mysqlHandle) {
		migrateUp(t, h.dsn)
	})
	return h.db
}

// sharedServer は package の試験が使い回す MySQL のコンテナ。
type sharedServer struct {
	dsn   string  // dbUser で dbName を指す DSN
	admin *sql.DB // rootUser の接続。database を作って dbUser に権を渡し、試験の終わりに接続の数 2 つを読む
	stop  func()
}

var shared struct {
	mu        sync.Mutex
	server    *sharedServer // 接続を受ける container が起きるまで nil
	databases int           // 作った database の数。名の重ならぬ番号にも使う
}

// serverT は共有の container を起こす間の t。container を止めるのは試験の終わりでなく
// package の終わりなので、Cleanup を預かる。
type serverT struct {
	testing.TB
	stops []func()
}

func (s *serverT) Cleanup(f func()) { s.stops = append(s.stops, f) }

func (s *serverT) stopAll() {
	for i := len(s.stops) - 1; i >= 0; i-- {
		s.stops[i]()
	}
}

// sharedFor は共有の container を返す。まだ無ければ起こす。起こせなければ t.Fatal で落ち、
// その呼びで起こした container は止める。
func sharedFor(t testing.TB, ctx context.Context) *sharedServer {
	t.Helper()
	shared.mu.Lock()
	defer shared.mu.Unlock()
	if shared.server != nil {
		return shared.server
	}

	st := &serverT{TB: t}
	kept := false
	defer func() {
		if !kept {
			st.stopAll()
		}
	}()
	// 止めの失敗は試験の後に起こるので、t でなく log へ書く。
	h := startReady(st, ctx, mysqlRestartPolicy(), containerStarter(log.Printf), func(*mysqlHandle) {})

	cfg, err := mysql.ParseDSN(h.dsn)
	if err != nil {
		t.Fatalf("repotest: 接続文字列を読めない: %v", err)
	}
	cfg.User = rootUser
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatalf("repotest: sql.Open: %v", err)
	}
	shared.server = &sharedServer{dsn: h.dsn, admin: admin, stop: func() {
		_ = admin.Close()
		st.stopAll()
	}}
	kept = true
	return shared.server
}

// newDatabase は共有の container に database を 1 つ作り、dbUser の権をその database にだけ渡して、
// それを指す DSN を返す。
func newDatabase(t testing.TB, ctx context.Context, s *sharedServer) string {
	t.Helper()
	shared.mu.Lock()
	shared.databases++
	n := shared.databases
	shared.mu.Unlock()

	name := fmt.Sprintf("%s_%d", dbName, n)
	// GRANT の database 名の _ は任意の 1 文字に当たるので、字として読ませる。
	grantName := strings.ReplaceAll(name, "_", `\_`)
	for _, q := range []string{
		"CREATE DATABASE `" + name + "`",
		"GRANT ALL PRIVILEGES ON `" + grantName + "`.* TO '" + dbUser + "'@'%'",
	} {
		if _, err := s.admin.ExecContext(ctx, q); err != nil {
			t.Fatalf("repotest: database %s を作れない: %v", name, err)
		}
	}

	cfg, err := mysql.ParseDSN(s.dsn)
	if err != nil {
		t.Fatalf("repotest: 接続文字列を読めない: %v", err)
	}
	cfg.DBName = name
	return cfg.FormatDSN()
}

// Main は試験を走らせてから共有の container を止め、終了の値を返す。StartMySQL を使う package の
// TestMain から呼ぶ。呼ばない package と、途中で落ちた実行の container は、testcontainers の reaper が消す。
func Main(m *testing.M) int {
	code := m.Run()
	stopShared()
	return code
}

// stopShared は共有の container があれば、database の数と接続の数の山を 1 行書いて止める。
func stopShared() {
	shared.mu.Lock()
	defer shared.mu.Unlock()
	s := shared.server
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var name string
	var used, limit int
	if err := s.admin.QueryRowContext(ctx, "SHOW GLOBAL STATUS LIKE 'Max_used_connections'").Scan(&name, &used); err != nil {
		log.Printf("repotest: Max_used_connections を読めない: %v", err)
	} else if err := s.admin.QueryRowContext(ctx, "SELECT @@GLOBAL.max_connections").Scan(&limit); err != nil {
		log.Printf("repotest: max_connections を読めない: %v", err)
	} else {
		log.Printf("repotest: shared MySQL: databases=%d Max_used_connections=%d max_connections=%d", shared.databases, used, limit)
	}
	s.stop()
	shared.server = nil
}

// openPool は試験用の MySQL への接続の池を開く。
func openPool(dsn string) (*sql.DB, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	// 使い終わった接続を閉じずに持ち、次の呼びで使い回す。閉じた接続はこの機械の port を TIME_WAIT で塞ぎ、
	// 手元の Docker Desktop が同じ port を次の container の公開に割り当てると、その container は接続を受けない。
	// 値は、並びの試験が開く接続の上限の最大(40)より大きくする。同時に開く本数の上限は各試験が決め、ここでは変わらない。
	db.SetMaxIdleConns(64)
	return db, nil
}

// restartPolicy は起こし直しの決まり。試験が短い時間を渡せるように値で持つ。
type restartPolicy struct {
	grace       time.Duration // 拒みだけが続いてよい時間(最初の Ping から数える)
	maxRestarts int           // 起こし直しの上限
	interval    time.Duration // Ping の間隔
}

// mysqlRestartPolicy は StartMySQL が使う決まり。
func mysqlRestartPolicy() restartPolicy {
	return restartPolicy{grace: refusedGrace, maxRestarts: maxRestarts, interval: 500 * time.Millisecond}
}

// startT は起こし直しの規則が t に求める面。testing.TB が満たす。
type startT interface {
	Helper()
	Logf(format string, args ...any)
	Fatalf(format string, args ...any)
	Cleanup(func())
}

// mysqlHandle は起こした container 1 つへの手。
type mysqlHandle struct {
	db   *sql.DB
	dsn  string
	ping func(ctx context.Context) error
	stop func() // container を止める。startReady が 1 度しか効かぬ形に包む。
}

// containerStarter は、MySQL の container を 1 つ起こして接続を開く(待ちは含まぬ)関数を返す。
// 失敗しても止める container があれば、手(stop 付き)を error と一緒に返す。
func containerStarter(logf func(string, ...any)) func(context.Context) (*mysqlHandle, error) {
	return func(ctx context.Context) (*mysqlHandle, error) {
		return startContainer(ctx, logf)
	}
}

func startContainer(ctx context.Context, logf func(string, ...any)) (*mysqlHandle, error) {
	ctr, err := tcmysql.Run(ctx, mysqlImage,
		tcmysql.WithDatabase(dbName),
		tcmysql.WithUsername(dbUser),
		tcmysql.WithPassword(dbPassword),
		testcontainers.WithEnv(map[string]string{"TZ": "Asia/Tokyo"}),
		testcontainers.CustomizeRequestOption(func(req *testcontainers.GenericContainerRequest) error {
			req.Cmd = []string{
				"--default-time-zone=+09:00",
				"--character-set-server=utf8mb4",
				"--collation-server=utf8mb4_0900_ai_ci",
			}
			return nil
		}),
	)
	// 失敗しても container が返ることがある。先に止める手配ができるよう、手を返す。
	var h *mysqlHandle
	if ctr != nil {
		h = &mysqlHandle{}
		h.stop = func() {
			if h.db != nil {
				_ = h.db.Close()
			}
			stopCtx, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			if err := testcontainers.TerminateContainer(ctr, testcontainers.StopContext(stopCtx)); err != nil {
				logf("repotest: コンテナの停止に失敗: %v", err)
			}
		}
	}
	if err != nil {
		return h, fmt.Errorf("repotest: MySQL コンテナを起動できない(Docker が使えるか確かめよ): %w", err)
	}

	dsn, err := ctr.ConnectionString(ctx, "parseTime=true", "loc=Asia%2FTokyo")
	if err != nil {
		return h, fmt.Errorf("repotest: 接続文字列を作れない: %w", err)
	}
	h.dsn = dsn

	db, err := openPool(dsn)
	if err != nil {
		return h, fmt.Errorf("repotest: sql.Open: %w", err)
	}
	h.db = db
	h.ping = db.PingContext
	return h, nil
}

// startReady は container を起こし、接続を受けるまで待つ。待ちの後の after は 1 度だけ呼ぶ。
//
// 起こし直すのは、その container で Ping が一度も通らず、最初の Ping から p.grace の間、
// Ping の error が全て拒まれた接続(isRefused)だった時だけ。1 つでも拒みでない error か 1 つの成功が
// あれば、その container は起こし直さぬ。after(migrateUp と試験本体の手前まで)は起こし直しの外で、
// そこでの失敗は起こし直さぬ。起こし直しは、拒まれた container を止めてから次を起こす。
// 起こし直しは p.maxRestarts 回まで。期限(ctx)は呼び全体で 1 つ。
func startReady(t startT, ctx context.Context, p restartPolicy, start func(context.Context) (*mysqlHandle, error), after func(*mysqlHandle)) *mysqlHandle {
	t.Helper()
	for n := 0; ; n++ {
		h, err := start(ctx)
		if h != nil {
			h.stop = sync.OnceFunc(h.stop) // 起こし直しと t.Cleanup の両方から呼んでも、止めるのは 1 度。
			t.Cleanup(h.stop)
		}
		if err != nil {
			t.Fatalf("%v", err)
			return nil
		}

		lastErr, ready := waitPing(t, ctx, h.ping, p)
		if ready {
			after(h)
			return h
		}

		// 拒まれ続けて p.grace たった。
		if ctx.Err() != nil || n >= p.maxRestarts {
			reason := ctx.Err()
			if reason == nil {
				reason = fmt.Errorf("拒まれ続けて %v たち、起こし直しの上限 %d 回も使い切った", p.grace, p.maxRestarts)
			}
			t.Fatalf("repotest: MySQL に接続できない: %v (最後のエラー: %v)", reason, lastErr)
			return nil
		}
		h.stop()
		t.Logf("repotest: MySQL container restart: attempt %d of %d: 接続が一度も通らず %v の間拒まれた。最後のエラー: %v",
			n+2, p.maxRestarts+1, p.grace, lastErr)
	}
}

// waitPing は DB が接続を受けるまで待つ。起動ログの検知と実際の受付開始の間に隙があり得るため。
// 接続が通れば ready=true で返る。一度も通らず、最初の Ping から p.grace の間 error が全て
// 拒まれた接続だった時は、最後の error と ready=false で返る(起こし直しの合図)。
// 期限(ctx)が来たら、今までどおり t.Fatalf で落とす。
func waitPing(t startT, ctx context.Context, ping func(context.Context) error, p restartPolicy) (lastErr error, ready bool) {
	t.Helper()
	var first time.Time
	onlyRefused := true
	for {
		err := ping(ctx)
		if first.IsZero() {
			first = time.Now()
		}
		if err == nil {
			return nil, true
		}
		lastErr = err
		if !isRefused(err) {
			onlyRefused = false
		}
		if onlyRefused && time.Since(first) >= p.grace {
			return lastErr, false
		}
		select {
		case <-ctx.Done():
			t.Fatalf("repotest: MySQL に接続できない: %v (最後のエラー: %v)", ctx.Err(), lastErr)
			return lastErr, false
		case <-time.After(p.interval):
		}
	}
}

// isRefused は err が、接続口が接続を拒んだ(ECONNREFUSED)ことを示すか。
// 受け付けた後に切れた・MySQL が返した error は拒みではない。
func isRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED)
}

// newMigrate は migrations/ を file ソースとする migrate を作る。呼び手が Close する。
// migrate は自前の接続を使うので、Close しても試験に渡す *sql.DB は巻き込まれない。
func newMigrate(t testing.TB, dsn string) *migrate.Migrate {
	t.Helper()
	// compose の migrate サービスと同じく multiStatements=true で当てる(dsn には既に ? 以降がある)。
	m, err := migrate.New("file://"+filepath.ToSlash(MigrationsDir()), "mysql://"+dsn+"&multiStatements=true")
	if err != nil {
		t.Fatalf("repotest: migrate.New: %v", err)
	}
	return m
}

func closeMigrate(t testing.TB, m *migrate.Migrate) {
	t.Helper()
	if srcErr, dbErr := m.Close(); srcErr != nil || dbErr != nil {
		t.Logf("repotest: migrate.Close: source=%v database=%v", srcErr, dbErr)
	}
}

// migrateUp は migrations/ を全て当てる。
func migrateUp(t testing.TB, dsn string) {
	t.Helper()
	m := newMigrate(t, dsn)
	defer closeMigrate(t, m)
	if err := m.Up(); err != nil {
		t.Fatalf("repotest: migrate up: %v", err)
	}
}

// Reset は5表を空にし、AUTO_INCREMENT も戻す。同じ database を使い回す試験の各場面の前に呼ぶ。
// schema_migrations には触れない。
func Reset(t testing.TB, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// FOREIGN_KEY_CHECKS はセッション変数。同じ接続で切り替えて戻すため、接続を1本固定する。
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("repotest: Reset: 接続を得られない: %v", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 0"); err != nil {
		t.Fatalf("repotest: Reset: FK 検査を止められない: %v", err)
	}
	for _, table := range resetTables {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("TRUNCATE TABLE %s", table)); err != nil {
			t.Fatalf("repotest: Reset: TRUNCATE %s: %v", table, err)
		}
	}
	if _, err := conn.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 1"); err != nil {
		t.Fatalf("repotest: Reset: FK 検査を戻せない: %v", err)
	}
}
