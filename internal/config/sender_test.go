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
		envKeycloakRealmURL: "http://keycloak:8080/realms/slotres", envKeycloakClientID: "slotres-sender",
		envKeycloakClientSecret: "cl1ent-s3cret",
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

func TestLoadSender_HidesTheClientSecret(t *testing.T) {
	env := senderEnv()
	c, err := LoadSender(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if c.KeycloakClientSecret != "cl1ent-s3cret" || c.KeycloakClientID != "slotres-sender" {
		t.Errorf("読み違い: %s", c.KeycloakClientID)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("cfg", "config", c, "pointer", &c)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("cfg", "config", c, "pointer", &c)
	for _, out := range []string{
		fmt.Sprint(c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c), fmt.Sprintf("%s", c),
		fmt.Sprint(&c), fmt.Sprintf("%+v", &c), fmt.Sprintf("%#v", &c), buf.String(),
	} {
		if strings.Contains(out, "cl1ent-s3cret") {
			t.Errorf("client の秘密が出た: %s", out)
		}
	}
	// 欠けた鍵を名指す誤りにも、他の鍵の値は出ない。
	delete(env, envKeycloakRealmURL)
	if _, err := LoadSender(func(k string) string { return env[k] }); err == nil || strings.Contains(err.Error(), "cl1ent-s3cret") {
		t.Errorf("err = %v", err)
	}
}

func TestLoadSender_SplitsTheRealmURL(t *testing.T) {
	for url, want := range map[string][2]string{
		"http://keycloak:8080/realms/slotres":      {"http://keycloak:8080", "slotres"},
		"https://id.example.com/auth/realms/other": {"https://id.example.com/auth", "other"},
	} {
		env := senderEnv()
		env[envKeycloakRealmURL] = url
		c, err := LoadSender(func(k string) string { return env[k] })
		if err != nil || c.KeycloakBaseURL != want[0] || c.KeycloakRealm != want[1] {
			t.Errorf("%q = %q, %q, %v", url, c.KeycloakBaseURL, c.KeycloakRealm, err)
		}
	}
}

func TestLoadSender_BadRealmURLIsNamed(t *testing.T) {
	for _, url := range []string{
		"keycloak:8080/realms/slotres", "ftp://keycloak/realms/slotres", "http:///realms/slotres", "http://:8080/realms/slotres",
		"http://user:pw@keycloak/realms/slotres", "http://keycloak/realms/slotres?x=1", "http://keycloak/realms/slotres?",
		"http://keycloak/realms/slotres#x", "http://keycloak", "http://keycloak/realms", "http://keycloak/realms/",
		"http://keycloak/realms/slotres/", "http://keycloak/admin/realms/slotres/users", "http://keycloak/realms/..",
		"http://keycloak/realms/a%2Fb", "http://keycloak/realms/slotres/protocol/openid-connect/certs", "http://[::1/realms/slotres",
	} {
		env := senderEnv()
		env[envKeycloakRealmURL] = url
		_, err := LoadSender(func(k string) string { return env[k] })
		if err == nil || !strings.Contains(err.Error(), envKeycloakRealmURL) {
			t.Errorf("%q の err = %v", url, err)
		}
		if err != nil && (strings.Contains(err.Error(), "keycloak:8080") || strings.Contains(err.Error(), "user:pw") || strings.Contains(err.Error(), "cl1ent-s3cret")) {
			t.Errorf("値が出た: %v", err)
		}
	}
}
