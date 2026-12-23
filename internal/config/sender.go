package config

import (
	"fmt"
	"log/slog"
	"net"
	"strings"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
)

// 送信処理だけが読む環境変数。必須で、既定値は持たない。
const (
	envSMTPHost = "APP_SMTP_HOST"
	envSMTPPort = "APP_SMTP_PORT"
	envMailFrom = "APP_MAIL_FROM"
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
}

// Sender は送信処理(cmd/sender)の設定である。DBDSN にパスワードが含まれるため、値が出ないよう秘匿する。
type Sender struct {
	DBDSN    string
	SMTPAddr string // host:port
	MailFrom string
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
	return Sender{
		DBDSN: fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?parseTime=true&loc=Asia%%2FTokyo&charset=utf8mb4",
			values[envDBUser], values[envDBPassword], values[envDBHost], values[envDBPort], values[envDBName]),
		SMTPAddr: net.JoinHostPort(values[envSMTPHost], values[envSMTPPort]),
		MailFrom: values[envMailFrom],
	}, nil
}

// String は %v / %+v / %s 用。DBDSN は伏せる。
func (c Sender) String() string {
	return fmt.Sprintf("Sender{DBDSN:%s SMTPAddr:%s MailFrom:%s}", redacted, c.SMTPAddr, c.MailFrom)
}

// GoString は %#v 用。
func (c Sender) GoString() string {
	return fmt.Sprintf("config.Sender{DBDSN:%q, SMTPAddr:%q, MailFrom:%q}", redacted, c.SMTPAddr, c.MailFrom)
}

// LogValue は slog 用。DBDSN は伏せる。
func (c Sender) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("db_dsn", redacted),
		slog.String("smtp_addr", c.SMTPAddr),
		slog.String("mail_from", c.MailFrom),
	)
}
