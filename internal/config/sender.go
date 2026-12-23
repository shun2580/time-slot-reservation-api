package config

import (
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
)

// 送信処理だけが読む環境変数。必須で、既定値は持たない。
const (
	envSMTPHost = "APP_SMTP_HOST"
	envSMTPPort = "APP_SMTP_PORT"
	envMailFrom = "APP_MAIL_FROM"

	// 宛先を取る Keycloak。realm の URL(送信処理から見える物)と、サービス用クライアント。
	envKeycloakRealmURL     = "APP_KEYCLOAK_REALM_URL"
	envKeycloakClientID     = "APP_KEYCLOAK_CLIENT_ID"
	envKeycloakClientSecret = "APP_KEYCLOAK_CLIENT_SECRET"
)

var senderRequired = []string{
	envDBHost,
	envDBPort,
	envDBUser,
	envDBPassword,
	envDBName,
	envSMTPHost,
	envSMTPPort,
	envMailFrom,
	envKeycloakRealmURL,
	envKeycloakClientID,
	envKeycloakClientSecret,
}

// Sender は送信処理(cmd/sender)の設定である。DBDSN にパスワードが含まれ、KeycloakClientSecret は秘密なので、
// 値が出ないよう秘匿する。
type Sender struct {
	DBDSN    string
	SMTPAddr string // host:port
	MailFrom string

	KeycloakBaseURL      string // realm の URL の /realms/ より前
	KeycloakRealm        string
	KeycloakClientID     string
	KeycloakClientSecret string
}

// LoadSender は getenv から送信処理の設定を読む。欠けた鍵の名を全て挙げる(値は含めない)。
func LoadSender(getenv func(string) string) (Sender, error) {
	values := make(map[string]string, len(senderRequired))
	var missing []string
	for _, key := range senderRequired {
		v := getenv(key)
		if v == "" {
			missing = append(missing, key)
			continue
		}
		values[key] = v
	}
	if len(missing) > 0 {
		return Sender{}, fmt.Errorf("config: missing required environment variables: %s", strings.Join(missing, ", "))
	}
	// 差出人の形が悪いと全ての送信が失敗するので、起動の時に確かめる(値は含めない)。
	if !entity.IsBareAddress(values[envMailFrom]) {
		return Sender{}, fmt.Errorf("config: %s is not a single email address", envMailFrom)
	}
	// URL の形の誤りは全ての宛先の取得を失敗させる(利用者の 404 に化けると再送もされない)ので、
	// 起動の時に確かめる(値は含めない)。
	baseURL, realm, ok := splitRealmURL(values[envKeycloakRealmURL])
	if !ok {
		return Sender{}, fmt.Errorf("config: %s is not a realm URL (http(s)://host[/path]/realms/name)", envKeycloakRealmURL)
	}
	return Sender{
		KeycloakBaseURL:      baseURL,
		KeycloakRealm:        realm,
		KeycloakClientID:     values[envKeycloakClientID],
		KeycloakClientSecret: values[envKeycloakClientSecret],
		DBDSN: fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?parseTime=true&loc=Asia%%2FTokyo&charset=utf8mb4",
			values[envDBUser], values[envDBPassword], values[envDBHost], values[envDBPort], values[envDBName]),
		SMTPAddr: net.JoinHostPort(values[envSMTPHost], values[envSMTPPort]),
		MailFrom: values[envMailFrom],
	}, nil
}

// splitRealmURL は realm の URL を、根と realm の名に分ける。利用者情報・問い・断片・末尾の / は受けない。
func splitRealmURL(s string) (base, realm string, ok bool) {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(s, "#") {
		return "", "", false
	}
	i := strings.LastIndex(s, "/realms/")
	if i < 0 || !strings.HasSuffix(u.Path, "/realms/"+s[i+len("/realms/"):]) {
		return "", "", false
	}
	realm = s[i+len("/realms/"):]
	if realm == "" || realm == "." || realm == ".." || strings.ContainsAny(realm, "/%") {
		return "", "", false
	}
	return s[:i], realm, true
}

// String は %v / %+v / %s 用。DBDSN と client の秘密は伏せる。
func (c Sender) String() string {
	return fmt.Sprintf("Sender{DBDSN:%s SMTPAddr:%s MailFrom:%s KeycloakBaseURL:%s KeycloakRealm:%s KeycloakClientID:%s KeycloakClientSecret:%s}",
		redacted, c.SMTPAddr, c.MailFrom, c.KeycloakBaseURL, c.KeycloakRealm, c.KeycloakClientID, redacted)
}

// GoString は %#v 用。
func (c Sender) GoString() string {
	return fmt.Sprintf("config.Sender{DBDSN:%q, SMTPAddr:%q, MailFrom:%q, KeycloakBaseURL:%q, KeycloakRealm:%q, KeycloakClientID:%q, KeycloakClientSecret:%q}",
		redacted, c.SMTPAddr, c.MailFrom, c.KeycloakBaseURL, c.KeycloakRealm, c.KeycloakClientID, redacted)
}

// LogValue は slog 用。DBDSN は伏せる。
func (c Sender) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("db_dsn", redacted),
		slog.String("smtp_addr", c.SMTPAddr),
		slog.String("mail_from", c.MailFrom),
		slog.String("keycloak_base_url", c.KeycloakBaseURL),
		slog.String("keycloak_realm", c.KeycloakRealm),
		slog.String("keycloak_client_id", c.KeycloakClientID),
		slog.String("keycloak_client_secret", redacted),
	)
}
