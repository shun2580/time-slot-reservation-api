package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func senderEnv() map[string]string {
	return map[string]string{
		envDBHost: "db", envDBPort: "3306", envDBUser: "u", envDBPassword: "s3cret-value", envDBName: "n",
		envSMTPHost: "mail.example", envSMTPPort: "1025", envMailFrom: "noreply@example.com",
	}
}

func TestLoadSender_MissingKeysAreNamed(t *testing.T) {
	for _, key := range senderRequired {
		env := senderEnv()
		delete(env, key)
		_, err := LoadSender(func(k string) string { return env[k] })
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s を欠いた時の err = %v", key, err)
		}
		if err != nil && strings.Contains(err.Error(), "s3cret-value") {
			t.Errorf("値が出た: %v", err)
		}
	}
}

func TestLoadSender_HidesThePassword(t *testing.T) {
	env := senderEnv()
	c, err := LoadSender(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if c.SMTPAddr != "mail.example:1025" || !strings.Contains(c.DBDSN, "s3cret-value") {
		t.Errorf("読み違い: %s", c.SMTPAddr)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("cfg", "config", c)
	for _, out := range []string{fmt.Sprint(c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c), buf.String()} {
		if strings.Contains(out, "s3cret-value") {
			t.Errorf("パスワードが出た: %s", out)
		}
	}
}

func TestLoadSender_BadMailFromIsNamed(t *testing.T) {
	for _, from := range []string{"not-an-address", "A <a@example.com>", "a@example.com, b@example.com", "a@example.com\r\nBcc: b@example.com"} {
		env := senderEnv()
		env[envMailFrom] = from
		_, err := LoadSender(func(k string) string { return env[k] })
		if err == nil || !strings.Contains(err.Error(), envMailFrom) {
			t.Errorf("%q の err = %v", from, err)
		}
		if err != nil && strings.Contains(err.Error(), "example.com") {
			t.Errorf("値が出た: %v", err)
		}
	}
}
