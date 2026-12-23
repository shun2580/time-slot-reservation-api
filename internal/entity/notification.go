package entity

import (
	"net/mail"
	"strings"
)

// NotificationKind は通知の種類。DB の notification_outbox.kind の値と同じ文字列。
type NotificationKind string

// NotificationCancelledByAdmin は代理取消の通知。
const NotificationCancelledByAdmin NotificationKind = "cancelled_by_admin"

// NotificationStatus は通知待ちの状態。DB の notification_outbox.status の値と同じ文字列。
type NotificationStatus string

const (
	NotificationPending NotificationStatus = "pending" // 待ち(送信前、または再送待ち)
	NotificationSending NotificationStatus = "sending" // 送信中(送信処理が確保した)
	NotificationSent    NotificationStatus = "sent"    // 済み
	NotificationFailed  NotificationStatus = "failed"  // 失敗(再送しない)
)

// NotificationErrorKind は失敗の種類。DB の notification_outbox.last_error_kind の値と同じ文字列。
type NotificationErrorKind string

const (
	ErrorRecipientUnavailable NotificationErrorKind = "recipient_unavailable" // 宛先を取得できない
	ErrorRecipientNotFound    NotificationErrorKind = "recipient_not_found"   // 宛先が無い(形の正しくない宛先を含む)
	ErrorSMTPConnect          NotificationErrorKind = "smtp_connect"          // メールサーバーに TCP で接続できない
	ErrorSMTPTemporary        NotificationErrorKind = "smtp_temporary"        // 一時エラーの応答
	ErrorSMTPPermanent        NotificationErrorKind = "smtp_permanent"        // 恒久エラーの応答
	ErrorTimeout              NotificationErrorKind = "timeout"               // 本文を送り終える前の時間切れ・切断・読めない応答
	ErrorDeliveryUnknown      NotificationErrorKind = "delivery_unknown"      // 本文を送り終えた後、応答を得られなかった
	ErrorStalled              NotificationErrorKind = "stalled"               // 「送信中」のまま止まった
)

// Notification は通知待ちの 1 行のうち、送信処理が使う項目。
type Notification struct {
	ID              int64
	Kind            NotificationKind
	RecipientUserID int64
	ReservationID   int64
	AttemptCount    int // 送信の結果を記した回数(初回を含む)
}

// IsBareAddress は、表示名などの無い 1 つのメールアドレスかを確かめる(改行を含むものは通らない)。
func IsBareAddress(s string) bool {
	a, err := mail.ParseAddress(s)
	return err == nil && a.Address == s && !strings.ContainsAny(s, "\r\n")
}
