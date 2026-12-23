package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/config"
	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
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
		"APP_KEYCLOAK_REALM_URL": "http://127.0.0.1:1/realms/slotres", "APP_KEYCLOAK_CLIENT_ID": "c", "APP_KEYCLOAK_CLIENT_SECRET": "s",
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

// 宛先を得る口か送信の口に要る設定が欠ければ、回を始めずに起動の失敗になる。誤りは鍵の名だけを言う。
func TestRun_MissingKeycloakSettingsStopTheStart(t *testing.T) {
	for _, key := range []string{"APP_KEYCLOAK_REALM_URL", "APP_KEYCLOAK_CLIENT_ID", "APP_KEYCLOAK_CLIENT_SECRET"} {
		env := map[string]string{
			"APP_DB_HOST": "127.0.0.1", "APP_DB_PORT": "1", "APP_DB_USER": "u", "APP_DB_PASSWORD": "p4ssword-value", "APP_DB_NAME": "n",
			"APP_SMTP_HOST": "127.0.0.1", "APP_SMTP_PORT": "1", "APP_MAIL_FROM": "noreply@example.com",
			"APP_KEYCLOAK_REALM_URL": "http://127.0.0.1:1/realms/slotres", "APP_KEYCLOAK_CLIENT_ID": "c", "APP_KEYCLOAK_CLIENT_SECRET": "cl1ent-s3cret",
		}
		delete(env, key)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		var buf bytes.Buffer
		err := run(ctx, func(k string) string { return env[k] }, slog.New(slog.NewJSONHandler(&buf, nil)))
		cancel()
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s を欠いた時の err = %v", key, err)
			continue
		}
		if out := err.Error() + buf.String(); strings.Contains(out, "cl1ent-s3cret") || strings.Contains(out, "p4ssword-value") || buf.Len() != 0 {
			t.Errorf("値が出たか、起動のログが出た: %s", out)
		}
	}
}

// oneClaimStore は、1 件だけを持つ通知待ちの代わり。
type oneClaimStore struct {
	claimed      bool
	sent, failed []int64
}

func (s *oneClaimStore) Claim(context.Context, time.Time, usecase.NotificationCursor) (usecase.NotificationClaim, bool, error) {
	if s.claimed {
		return usecase.NotificationClaim{}, false, nil
	}
	s.claimed = true
	c := usecase.NotificationClaim{Source: usecase.NotificationSource{
		RecipientSub: "sub-1", SlotTitle: "room", StartAt: time.Unix(0, 0), EndAt: time.Unix(3600, 0),
	}}
	c.Notification.ID = 7
	return c, true, nil
}

func (s *oneClaimStore) MarkSent(_ context.Context, id int64, _ time.Time) error {
	s.sent = append(s.sent, id)
	return nil
}

func (s *oneClaimStore) MarkRetry(_ context.Context, id int64, _ entity.NotificationErrorKind, _, _ time.Time) error {
	s.failed = append(s.failed, id)
	return nil
}

func (s *oneClaimStore) MarkFailed(_ context.Context, id int64, _ entity.NotificationErrorKind, _ time.Time) error {
	s.failed = append(s.failed, id)
	return nil
}

func (s *oneClaimStore) FailStalled(context.Context, time.Time, time.Time) ([]entity.Notification, error) {
	return nil, nil
}

// smtpSink は 127.0.0.1 の偽のメールサーバー。1 回の接続を受け、RCPT の行を控える。
func smtpSink(t *testing.T) (addr string, rcpt <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	got := make(chan string, 8)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		r := bufio.NewReader(conn)
		say := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
		say("220 sink")
		data := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case data:
				if line == "." {
					data = false
					say("250 ok")
				}
			case strings.HasPrefix(line, "DATA"):
				data = true
				say("354 go")
			case strings.HasPrefix(line, "QUIT"):
				say("221 bye")
				return
			default:
				if strings.HasPrefix(line, "RCPT") {
					got <- line
				}
				say("250 ok")
			}
		}
	}()
	return ln.Addr().String(), got
}

// 起動の時に組む送信処理は、設定の Keycloak から宛先を取り、その宛先へ送る。
func TestNewSender_SendsToTheAddressKeycloakGives(t *testing.T) {
	kc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method + " " + req.URL.Path {
		case "POST /realms/slotres/protocol/openid-connect/token":
			_, _ = w.Write([]byte(`{"access_token":"t"}`))
		case "GET /admin/realms/slotres/users/sub-1":
			_, _ = w.Write([]byte(`{"id":"sub-1","email":"user1@example.test"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer kc.Close()
	smtpAddr, rcpt := smtpSink(t)
	host, port, err := net.SplitHostPort(smtpAddr)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"APP_DB_HOST": "127.0.0.1", "APP_DB_PORT": "1", "APP_DB_USER": "u", "APP_DB_PASSWORD": "p", "APP_DB_NAME": "n",
		"APP_SMTP_HOST": host, "APP_SMTP_PORT": port, "APP_MAIL_FROM": "noreply@example.com",
		"APP_KEYCLOAK_REALM_URL": kc.URL + "/realms/slotres", "APP_KEYCLOAK_CLIENT_ID": "c", "APP_KEYCLOAK_CLIENT_SECRET": "s",
	}
	cfg, err := config.LoadSender(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	store := &oneClaimStore{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := newSender(cfg, store, slog.New(slog.DiscardHandler)).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(store.sent) != 1 || store.sent[0] != 7 || len(store.failed) != 0 {
		t.Fatalf("sent=%v failed=%v", store.sent, store.failed)
	}
	select {
	case line := <-rcpt:
		if line != "RCPT TO:<user1@example.test>" {
			t.Errorf("RCPT = %q", line)
		}
	default:
		t.Error("RCPT が届いていない")
	}
}
