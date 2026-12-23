package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRun_KeepsGoingAfterAFailedRound(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var buf bytes.Buffer
	rounds := 0
	loop(ctx, func(context.Context) error {
		if rounds++; rounds == 3 {
			cancel()
		}
		return errors.New("dial tcp: secret-host refused")
	}, time.Millisecond, slog.New(slog.NewJSONHandler(&buf, nil)))
	if rounds != 3 {
		t.Errorf("rounds = %d, want 3(失敗の後も続け、停止で終わる)", rounds)
	}
	if strings.Contains(buf.String(), "secret-host") || strings.Count(buf.String(), `"level":"ERROR"`) != 2 {
		t.Errorf("ログ = %s", buf.String())
	}
}

func TestRun_MissingSettingsStopTheStart(t *testing.T) {
	err := run(context.Background(), func(string) string { return "" }, slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "APP_SMTP_HOST") {
		t.Errorf("err = %v", err)
	}
}

// roundTimes は、回の失敗のログ 1 行ごとの時刻を集める。
type roundTimes struct {
	mu sync.Mutex
	at []time.Time
}

func (r *roundTimes) Write(p []byte) (int, error) {
	if strings.Contains(string(p), `"level":"ERROR"`) {
		r.mu.Lock()
		r.at = append(r.at, time.Now())
		r.mu.Unlock()
	}
	return len(p), nil
}

// 起動した送信処理は、5秒ごとに回を始める。DB の代わりは、接続をすぐ閉じる試験の中の口(127.0.0.1)なので、
// どの回も失敗してログを 1 行出す。
func TestRun_StartsARoundEveryFiveSeconds(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"APP_DB_HOST": host, "APP_DB_PORT": port, "APP_DB_USER": "u", "APP_DB_PASSWORD": "p", "APP_DB_NAME": "n",
		"APP_SMTP_HOST": "127.0.0.1", "APP_SMTP_PORT": "1", "APP_MAIL_FROM": "noreply@example.com",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	rounds := &roundTimes{}
	if err := run(ctx, func(k string) string { return env[k] }, slog.New(slog.NewJSONHandler(rounds, nil))); err != nil {
		t.Fatal(err)
	}
	rounds.mu.Lock()
	defer rounds.mu.Unlock()
	if len(rounds.at) != 2 {
		t.Fatalf("8秒の間の回 = %d, want 2(すぐと5秒の後)", len(rounds.at))
	}
	if gap := rounds.at[1].Sub(rounds.at[0]); gap < 4*time.Second || gap > 6*time.Second {
		t.Errorf("回の間隔 = %v, want 5s", gap)
	}
}
