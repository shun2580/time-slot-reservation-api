// Command sender は、通知待ちを送る別プロセスを起動する。
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // コンテナに tzdata が無くても Asia/Tokyo を引けるようにする

	"github.com/go-sql-driver/mysql"

	"github.com/shun2580/time-slot-reservation-api/internal/config"
	"github.com/shun2580/time-slot-reservation-api/internal/keycloak"
	"github.com/shun2580/time-slot-reservation-api/internal/mail"
	"github.com/shun2580/time-slot-reservation-api/internal/repository"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

const roundInterval = 5 * time.Second // 送る行と止まった行を確かめる間隔

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Getenv, logger); err != nil {
		logger.Error("起動に失敗した", "error", err)
		stop()
		os.Exit(1)
	}
}

// run は、設定を読み、ctx が終わるまで一定の間隔で通知を送る。
func run(ctx context.Context, getenv func(string) string, logger *slog.Logger) error {
	cfg, err := config.LoadSender(getenv)
	if err != nil {
		return err // 欠けた鍵名だけを含む(値は含まない)
	}
	db, err := sql.Open("mysql", cfg.DBDSN)
	if err != nil {
		return err
	}
	defer db.Close()

	sender := newSender(cfg, repository.NewNotificationRepository(db), logger)

	logger.Info("送信処理を起動した", "config", cfg)
	loop(ctx, sender.RunOnce, roundInterval, logger)
	logger.Info("送信処理を停止した")
	return nil
}

// newSender は、設定どおりの宛先の口(Keycloak)と SMTP の口を持つ送信処理を組み立てる。
func newSender(cfg config.Sender, store usecase.NotificationStore, logger *slog.Logger) *usecase.NotificationSender {
	return usecase.NewNotificationSender(
		store,
		keycloak.NewRecipientResolver(cfg.KeycloakBaseURL, cfg.KeycloakRealm, cfg.KeycloakClientID, cfg.KeycloakClientSecret),
		mail.NewSMTPMailer(cfg.SMTPAddr, cfg.MailFrom),
		usecase.SystemClock{}, logger)
}

// loop は、round をすぐに 1 回、その後は interval ごとに呼ぶ。round が失敗しても続け、ctx が終わったら戻る。
func loop(ctx context.Context, round func(context.Context) error, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := round(ctx); err != nil && ctx.Err() == nil {
			logger.Error("通知の送信の回が失敗した。次の回で続ける", "cause", errorKind(err))
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

// errorKind は、ログに出してよい短い種別に分ける。エラー文そのものは接続先などを含み得るので出さない。
func errorKind(err error) string {
	var myErr *mysql.MySQLError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &myErr):
		return fmt.Sprintf("mysql_error_%d", myErr.Number)
	default:
		return "other"
	}
}
