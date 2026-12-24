package main

// 利用者の用意(認証の段)が DB で失敗した時の応答とログを、製品と同じ組み立て(buildRoutes・buildHandler・
// loggingProvisioner・本物の Auth と repository)で、本物の MySQL を相手に確かめる。
// DB・JWKS・token は、同じ package の newAPIEnv(使い捨ての鍵)を使う。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/shun2580/time-slot-reservation-api/internal/config"
	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/handler"
	"github.com/shun2580/time-slot-reservation-api/internal/middleware"
	"github.com/shun2580/time-slot-reservation-api/internal/repository"
	"github.com/shun2580/time-slot-reservation-api/internal/repository/repotest"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// holdUserRow は sub の利用者の行を作り、別の接続の取引で FOR UPDATE を握る。
// 戻る前に、ほかの接続から NOWAIT で取れないこと(行が実際に握られていること)を DB に確かめる。
func holdUserRow(t *testing.T, ctx context.Context, db *sql.DB, sub string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `INSERT INTO users (keycloak_sub, created_at, updated_at) VALUES (?, NOW(), NOW())`, sub); err != nil {
		t.Fatal(err)
	}
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Rollback() })
	var id int64
	if err := holder.QueryRowContext(ctx, `SELECT id FROM users WHERE keycloak_sub = ? FOR UPDATE`, sub).Scan(&id); err != nil {
		t.Fatal(err)
	}
	err = db.QueryRowContext(ctx, `SELECT id FROM users WHERE keycloak_sub = ? FOR UPDATE NOWAIT`, sub).Scan(&id)
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me.Number != 3572 { // 3572 = ロックを待たずに取れなかった
		t.Fatalf("利用者の行が握られていない: %v", err)
	}
}

func TestAuthProvisionFailure(t *testing.T) {
	e := newAPIEnv(t) // Docker が使えぬときは t.Fatal(Skip しない)
	db := e.db
	cfg, err := config.Load(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)

	// get は、sub の token で GET /slots を 1 回送り、応答とログを返す。
	get := func(t *testing.T, sub string) (*httptest.ResponseRecorder, string) {
		t.Helper()
		logger, buf := testLogger()
		userSvc := usecase.NewUserService(repository.NewUserRepository(db, nil))
		auth := middleware.NewAuth(middleware.AuthConfig{Issuer: cfg.KeycloakIssuer, JWKSURL: cfg.KeycloakJWKSURL, Audience: cfg.JWTAudience},
			loggingProvisioner{next: userSvc}, handler.WriteStatusProblem, logger)
		slotSvc := usecase.NewSlotService(repository.NewSlotRepository(db), repository.NewTxManager(db), usecase.SystemClock{}, entity.NewPublicID)
		routes, err := buildRoutes(routeDeps{slots: slotSvc, auth: auth.Middleware})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/slots", nil).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+e.token(t, sub))
		rr := httptest.NewRecorder()
		buildHandler(routes, logger).ServeHTTP(rr, req)
		return rr, buf.String()
	}

	check := func(t *testing.T, rr *httptest.ResponseRecorder, logs, sub string, status int, cause string) {
		t.Helper()
		if rr.Code != status || rr.Header().Get("Content-Type") != "application/problem+json" {
			t.Errorf("status = %d(%s), want %d の Problem Details", rr.Code, rr.Header().Get("Content-Type"), status)
		}
		var p map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &p); err != nil || p["status"] != float64(status) || p["type"] != "about:blank" {
			t.Errorf("本文が違う: %s", rr.Body.String())
		}
		if strings.Contains(logs, sub) {
			t.Errorf("ログに sub(%d 文字)が出ている:\n%s", len(sub), strings.ReplaceAll(logs, sub, "<sub>"))
		}
		for _, want := range []string{`"msg":"ensure user failed"`, fmt.Sprintf(`"cause":%q`, cause), fmt.Sprintf(`"status":%d`, status), `"request_id":`} {
			if !strings.Contains(logs, want) {
				t.Errorf("ログに %s が無い:\n%s", want, strings.ReplaceAll(logs, sub, "<sub>"))
			}
		}
	}

	t.Run("利用者の行のロックの待ちが時間切れなら 503", func(t *testing.T) {
		repotest.Reset(t, db)
		const sub = "fake-sub-locked-row"
		// 接続を 2 本に絞る: 1 本は握る側、残る 1 本が API の側。待ちの長さは、その 1 本でだけ短くする。
		db.SetMaxOpenConns(2)
		db.SetMaxIdleConns(2)
		holdUserRow(t, ctx, db, sub)
		if _, err := db.ExecContext(ctx, `SET SESSION innodb_lock_wait_timeout = 1`); err != nil {
			t.Fatal(err)
		}
		var wait int
		if err := db.QueryRowContext(ctx, `SELECT @@SESSION.innodb_lock_wait_timeout`).Scan(&wait); err != nil || wait != 1 {
			t.Fatalf("API の接続の待ちの長さ = %d, err = %v, want 1", wait, err)
		}
		rr, logs := get(t, sub)
		check(t, rr, logs, sub, http.StatusServiceUnavailable, "mysql_error_1205")
	})

	t.Run("ロックでない失敗は 500 のまま", func(t *testing.T) {
		repotest.Reset(t, db)
		sub := "fake-sub-too-long-" + strings.Repeat("x", 256) // users.keycloak_sub は VARCHAR(255)
		rr, logs := get(t, sub)
		check(t, rr, logs, sub, http.StatusInternalServerError, "mysql_error_1406")
	})
}
