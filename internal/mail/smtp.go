// Package mail は、SMTP で 1 通を送る。暗号化と認証は使わない(送り先は開発用の Mailpit)。
package mail

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"net/textproto"
	"strings"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// SMTPMailer は、設定の SMTP サーバーへ 1 通ずつ送る。時間の上限は呼び手の ctx の期限。
type SMTPMailer struct {
	addr, from string
}

// NewSMTPMailer は SMTPMailer を作る。from は起動の時に確かめた差出人。
func NewSMTPMailer(addr, from string) *SMTPMailer {
	return &SMTPMailer{addr: addr, from: from}
}

// 失敗の段階。
const (
	stageAddress = "address"
	stageConnect = "connect"
	stageHello   = "greeting"
	stageMail    = "mail"
	stageRcpt    = "rcpt"
	stageData    = "data"
	stageBody    = "body"
	stageBodyEnd = "body_end"
)

var errAddress = errors.New("mail: 宛先の形が正しくない")

// replyCode は、応答が読めて 4xx か 5xx の時の種類と番号を返す。それ以外は other。
func replyCode(err error, other entity.NotificationErrorKind) (entity.NotificationErrorKind, int) {
	var reply *textproto.Error
	if !errors.As(err, &reply) {
		return other, 0
	}
	switch reply.Code / 100 {
	case 4:
		return entity.ErrorSMTPTemporary, reply.Code
	case 5:
		return entity.ErrorSMTPPermanent, reply.Code
	default:
		return other, reply.Code
	}
}

// failed は、接続の後の失敗を種類に分ける。other は、4xx でも 5xx でもない失敗の種類。
func failed(stage string, err error, other entity.NotificationErrorKind) error {
	kind, code := replyCode(err, other)
	return &usecase.SendError{Kind: kind, Stage: stage, Code: code, Err: err}
}

// Send は 1 通を送る。本文の終わりを書き始めた後の失敗は、応答コードが 4xx か 5xx の時だけその種類にし、
// それ以外は「送れたかどうか不明」にする。サーバーが本文を受け付けた後の失敗(QUIT)は、失敗としない。
func (m *SMTPMailer) Send(ctx context.Context, msg usecase.Mail) error {
	if !entity.IsBareAddress(msg.To) {
		return &usecase.SendError{Kind: entity.ErrorRecipientNotFound, Stage: stageAddress, Err: errAddress}
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", m.addr)
	if err != nil {
		return &usecase.SendError{Kind: entity.ErrorSMTPConnect, Stage: stageConnect, Err: err}
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return failed(stageConnect, err, entity.ErrorTimeout)
		}
	}
	host, _, err := net.SplitHostPort(m.addr)
	if err != nil {
		return &usecase.SendError{Kind: entity.ErrorSMTPConnect, Stage: stageConnect, Err: err}
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return failed(stageHello, err, entity.ErrorTimeout)
	}
	defer c.Close()
	if err := c.Mail(m.from); err != nil { // EHLO(または HELO)もここで送る
		return failed(stageMail, err, entity.ErrorTimeout)
	}
	if err := c.Rcpt(msg.To); err != nil {
		return failed(stageRcpt, err, entity.ErrorTimeout)
	}
	w, err := c.Data()
	if err != nil {
		return failed(stageData, err, entity.ErrorTimeout)
	}
	if _, err := w.Write(compose(m.from, msg)); err != nil {
		return failed(stageBody, err, entity.ErrorTimeout)
	}
	// Close は本文の終わりを書き出して応答を読む。書き出しの誤りは捨てられるので、ここから先の
	// 応答コードの無い失敗は、届いたかどうか分からない。
	if err := w.Close(); err != nil {
		return failed(stageBodyEnd, err, entity.ErrorDeliveryUnknown)
	}
	_ = c.Quit() // 受け付けられた後の失敗は、送れたものとする
	return nil
}

// compose は UTF-8 の 1 通を組み立てる。
func compose(from string, msg usecase.Mail) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nSubject: %s\r\n", from, msg.To, mime.BEncoding.Encode("utf-8", msg.Subject))
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
	enc := base64.StdEncoding.EncodeToString([]byte(msg.Body))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	return []byte(b.String())
}

var _ usecase.Mailer = (*SMTPMailer)(nil)
