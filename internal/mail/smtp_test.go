package mail

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// fakeSMTP は試験の中の SMTP サーバー(127.0.0.1)。reply で命令ごとの返事を差し替えられる。
// 鍵は命令の頭(RCPT など)・"greeting"・"."(本文の終わり)。返事が "silent" なら黙り、"cut" なら切る。
type fakeSMTP struct {
	reply map[string]string

	mu       sync.Mutex
	commands []string
	data     strings.Builder
}

func (f *fakeSMTP) start(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn, done)
		}
	}()
	return ln.Addr().String()
}

func (f *fakeSMTP) serve(conn net.Conn, done chan struct{}) {
	defer func() { _ = conn.Close() }()
	// say は鍵の返事を書く。続けられない時は false。
	say := func(key, def string) bool {
		s, ok := f.reply[key]
		if !ok {
			s = def
		}
		switch s {
		case "silent":
			<-done
			return false
		case "cut":
			return false
		}
		_, err := conn.Write([]byte(s + "\r\n"))
		return err == nil
	}
	if !say("greeting", "220 fake") {
		return
	}
	r := bufio.NewReader(conn)
	inData := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if inData {
			if line == "." {
				inData = false
				if !say(".", "250 ok") {
					return
				}
			} else {
				f.mu.Lock()
				f.data.WriteString(line + "\n")
				f.mu.Unlock()
			}
			continue
		}
		f.mu.Lock()
		f.commands = append(f.commands, line)
		f.mu.Unlock()
		verb, _, _ := strings.Cut(line, " ")
		ok := true
		switch verb {
		case "EHLO", "HELO":
			ok = say(verb, "250-fake\r\n250-STARTTLS\r\n250 AUTH PLAIN LOGIN")
		case "DATA":
			inData = true
			ok = say("DATA", "354 send")
		case "QUIT":
			say("QUIT", "221 bye")
			return
		default:
			ok = say(verb, "250 ok")
		}
		if !ok {
			return
		}
	}
}

var testMail = usecase.Mail{To: "taro@example.com", Subject: "予約が取り消されました", Body: "枠: 午前の枠\n.\n終わり\n"}

// send は、試験の中のサーバーへ 1 通送る。
func send(t *testing.T, addr string, msg usecase.Mail, limit time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	return NewSMTPMailer(addr, "noreply@example.com").Send(ctx, msg)
}

// wantFailure は、err の種類と応答コードを確かめる。
func wantFailure(t *testing.T, name string, err error, kind entity.NotificationErrorKind, code int) {
	t.Helper()
	var failure *usecase.SendError
	if !errors.As(err, &failure) {
		t.Errorf("%s: err = %v, want SendError %s", name, err, kind)
		return
	}
	if failure.Kind != kind || failure.Code != code {
		t.Errorf("%s: 種類 = %s コード = %d, want %s %d", name, failure.Kind, failure.Code, kind, code)
	}
}

func TestSMTPMailer_SendsOneMessage(t *testing.T) {
	f := &fakeSMTP{reply: map[string]string{"QUIT": "421 closing"}} // 受け付けた後の失敗は失敗にしない
	if err := send(t, f.start(t), testMail, 5*time.Second); err != nil {
		t.Fatalf("Send: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	all := strings.Join(f.commands, "\n")
	for _, want := range []string{"MAIL FROM:<noreply@example.com>", "RCPT TO:<taro@example.com>"} {
		if !strings.Contains(all, want) {
			t.Errorf("命令に %q が無い: %s", want, all)
		}
	}
	if strings.Count(all, "RCPT TO:") != 1 {
		t.Errorf("宛先が 1 つでない: %s", all)
	}
	// サーバーが STARTTLS と AUTH を示しても使わない。
	if strings.Contains(all, "STARTTLS") || strings.Contains(all, "AUTH ") {
		t.Errorf("暗号化か認証を使った: %s", all)
	}
	head, body, ok := strings.Cut(f.data.String(), "\n\n")
	if !ok || !strings.Contains(head, "Subject: =?utf-8?b?") || !strings.Contains(head, "charset=utf-8") {
		t.Errorf("ヘッダー = %q", head)
	}
	got, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(body, "\n", ""))
	if err != nil || string(got) != testMail.Body {
		t.Errorf("本文 = %q, %v", got, err)
	}
}

func TestSMTPMailer_CannotConnect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // 聞く者の無い口
	wantFailure(t, "閉じた口", send(t, addr, testMail, 5*time.Second), entity.ErrorSMTPConnect, 0)
}

func TestSMTPMailer_RefusalsAreClassified(t *testing.T) {
	for _, step := range [][]string{{"greeting"}, {"EHLO", "HELO"}, {"MAIL"}, {"RCPT"}, {"DATA"}, {"."}} {
		for _, c := range []struct {
			reply string
			kind  entity.NotificationErrorKind
			code  int
		}{
			{"451 4.3.0 later", entity.ErrorSMTPTemporary, 451},
			{"550 5.1.1 <taro@example.com> unknown", entity.ErrorSMTPPermanent, 550},
		} {
			replies := map[string]string{}
			for _, key := range step {
				replies[key] = c.reply
			}
			f := &fakeSMTP{reply: replies}
			wantFailure(t, step[0]+" "+c.reply, send(t, f.start(t), testMail, 5*time.Second), c.kind, c.code)
		}
	}
}

func TestSMTPMailer_UnexpectedAnswerBeforeTheBodyIsATimeout(t *testing.T) {
	for _, c := range []struct {
		step, reply string
		code        int
	}{
		{"greeting", "garbage", 0},
		{"greeting", "250 not a greeting", 250},
		{"MAIL", "garbage", 0},
		{"RCPT", "354 what", 354},
		{"DATA", "250 ok", 250},
		{"DATA", "garbage", 0},
		{"greeting", "cut", 0},
		{"RCPT", "cut", 0},
		{"DATA", "cut", 0},
	} {
		f := &fakeSMTP{reply: map[string]string{c.step: c.reply}}
		wantFailure(t, c.step+" "+c.reply, send(t, f.start(t), testMail, 5*time.Second), entity.ErrorTimeout, c.code)
	}
}

func TestSMTPMailer_StopsAtTheDeadline(t *testing.T) {
	for _, step := range []string{"greeting", "RCPT"} {
		f := &fakeSMTP{reply: map[string]string{step: "silent"}}
		start := time.Now()
		wantFailure(t, step+" で黙る", send(t, f.start(t), testMail, 300*time.Millisecond), entity.ErrorTimeout, 0)
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("打ち切りが遅い: %v", d)
		}
	}
}

// afterBody は、本文の終わりの後に reply を返す(または黙る・切る)サーバーへ送る。
func afterBody(t *testing.T, reply string, limit time.Duration) error {
	t.Helper()
	f := &fakeSMTP{reply: map[string]string{".": reply}}
	err := send(t, f.start(t), testMail, limit)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.data.Len() == 0 {
		t.Fatal("本文がサーバーに届いていない")
	}
	return err
}

func TestSMTPMailer_SilenceAfterTheBodyIsDeliveryUnknown(t *testing.T) {
	wantFailure(t, "黙る", afterBody(t, "silent", 500*time.Millisecond), entity.ErrorDeliveryUnknown, 0)
}

func TestSMTPMailer_CutAfterTheBodyIsDeliveryUnknown(t *testing.T) {
	wantFailure(t, "切る", afterBody(t, "cut", 5*time.Second), entity.ErrorDeliveryUnknown, 0)
}

func TestSMTPMailer_UnreadableAnswerAfterTheBodyIsDeliveryUnknown(t *testing.T) {
	wantFailure(t, "読めない応答", afterBody(t, "garbage", 5*time.Second), entity.ErrorDeliveryUnknown, 0)
	wantFailure(t, "場違いの番号", afterBody(t, "251 elsewhere", 5*time.Second), entity.ErrorDeliveryUnknown, 251)
}

func TestSMTPMailer_RefusesABadAddress(t *testing.T) {
	f := &fakeSMTP{}
	addr := f.start(t)
	for _, to := range []string{"a@example.com\r\nBcc: b@example.com", "a@example.com\nRCPT TO:<b@example.com>", "A <a@example.com>", "", "a@example.com, b@example.com"} {
		msg := testMail
		msg.To = to
		wantFailure(t, to, send(t, addr, msg, time.Second), entity.ErrorRecipientNotFound, 0)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.commands) != 0 {
		t.Errorf("サーバーへ届いた: %v", f.commands)
	}
}
