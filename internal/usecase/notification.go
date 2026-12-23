package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
)

// 通知の送信の決まり(仕様「通知(メール)」)。
const (
	notificationMaxAttempts = 4                // 初回 + 再送 3 回
	notificationStallAfter  = 10 * time.Minute // この時間以上「送信中」の行は止まったと見なす
	notificationSendTimeout = 30 * time.Second // 宛先の取得から送信の終わりまでの 1 通の上限
)

// notificationBackoff は、n 回目の失敗の後、次に送るまでの間隔(n は 1 始まり)。
var notificationBackoff = [notificationMaxAttempts - 1]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

// ログの「どの段階で失敗したか」のうち、送信の部品の外の値。
const (
	stageRead      = "read"      // 宛先の利用者と本文に要る値の読み
	stageRecipient = "recipient" // 宛先の取得
	stageSend      = "send"      // 送信の部品が段階を言わない失敗
	stageStalled   = "stalled"   // 停止の検知
)

// retryable は、後で送り直す種類かを返す。ここに無い種類は、すぐ「失敗」にする。
func retryable(k entity.NotificationErrorKind) bool {
	switch k {
	case entity.ErrorRecipientUnavailable, entity.ErrorSMTPConnect, entity.ErrorSMTPTemporary, entity.ErrorTimeout:
		return true
	default:
		return false
	}
}

// NotificationClaim は、確保した 1 件と、確保と同じトランザクションで読んだ本文と宛先の元。
type NotificationClaim struct {
	Notification entity.Notification
	Source       NotificationSource
}

// NotificationSource は、通知の本文と宛先の元。
type NotificationSource struct {
	RecipientSub string // Keycloak の利用者 ID
	SlotTitle    string
	StartAt      time.Time
	EndAt        time.Time
}

// NotificationCursor は、確保の順(次に送る時刻、id)の中の位置。ゼロ値は先頭。
type NotificationCursor struct {
	NextAttemptAt time.Time
	ID            int64
}

// UnreadableNotificationError は、行の本文と宛先の元を読めず、確保しなかったことを表す。行は「待ち」のまま。
// エラー文に読みの誤りの文は載せない。
type UnreadableNotificationError struct {
	Cursor NotificationCursor // 読めなかった行の位置。ID は通知待ちの ID
}

func (e *UnreadableNotificationError) Error() string {
	return fmt.Sprintf("通知 %d の内容を読めない", e.Cursor.ID)
}

// NotificationStore は通知待ちの保存先。repository.NotificationRepository が満たす。
// どのメソッドも、それぞれ 1 つの短いトランザクションで終わる(送信の間は行のロックを持たない)。
type NotificationStore interface {
	// Claim は、after より後で、次に送る時刻が now 以前の「待ち」の行を 1 つ「送信中」にし、同じトランザクションで
	// 読んだ本文と宛先の元と一緒に返す。行のロックは通知待ちの行だけに掛ける。他の送信処理がロックした行は飛ばす。
	// 無ければ ok=false。元を読めない時は確保せず *UnreadableNotificationError を返す。
	Claim(ctx context.Context, now time.Time, after NotificationCursor) (c NotificationClaim, ok bool, err error)
	// MarkSent・MarkRetry・MarkFailed は、「送信中」の行にだけ結果を書き、試行回数を 1 増やす。
	// 「送信中」でなくなった行(停止の検知が「失敗」にした行)は変えない。
	MarkSent(ctx context.Context, id int64, now time.Time) error
	MarkRetry(ctx context.Context, id int64, kind entity.NotificationErrorKind, nextAttemptAt, now time.Time) error
	MarkFailed(ctx context.Context, id int64, kind entity.NotificationErrorKind, now time.Time) error
	// FailStalled は、cutoff 以前に「送信中」にした行を「失敗」にして返す。
	FailStalled(ctx context.Context, cutoff, now time.Time) ([]entity.Notification, error)
}

// ErrRecipientNotFound は、宛先が無いことを表す。RecipientResolver はこれを(包んで)返す。
// これ以外の誤りは「宛先を取得できない」と扱う。
var ErrRecipientNotFound = errors.New("recipient not found")

// RecipientResolver は、利用者のメールアドレスを得る口。実装が無い(nil)間、送信処理は行を確保しない。
// ctx の期限を守ること。
type RecipientResolver interface {
	EmailOf(ctx context.Context, keycloakSub string) (string, error)
}

// Mail は送る 1 通。
type Mail struct {
	To      string
	Subject string
	Body    string
}

// Mailer は 1 通を送る口。ctx の期限を守ること。失敗は *SendError で返す。
type Mailer interface {
	Send(ctx context.Context, m Mail) error
}

// SendError は送信の失敗。Err は相手が返した文を含み得るので、ログにも行にも出さない。
type SendError struct {
	Kind  entity.NotificationErrorKind
	Stage string // どの段階で失敗したか
	Code  int    // メールサーバーの応答コード。無ければ 0
	Err   error
}

func (e *SendError) Error() string { return "mail: " + e.Stage + ": " + string(e.Kind) }

// Unwrap は元の誤りを返す。
func (e *SendError) Unwrap() error { return e.Err }

// NotificationSender は通知待ちを送る。
type NotificationSender struct {
	store      NotificationStore
	recipients RecipientResolver
	mailer     Mailer
	clock      Clock
	logger     *slog.Logger
}

// NewNotificationSender は NotificationSender を作る。
func NewNotificationSender(store NotificationStore, recipients RecipientResolver, mailer Mailer, clock Clock, logger *slog.Logger) *NotificationSender {
	return &NotificationSender{store: store, recipients: recipients, mailer: mailer, clock: clock, logger: logger}
}

// now は秒に切り捨てた現在時刻(DATETIME は秒まで。丸めで時刻が先へずれないように切り捨てる)。
func (s *NotificationSender) now() time.Time { return s.clock.Now().Truncate(time.Second) }

// RunOnce は、止まった行を「失敗」にしてから、送れる行を 1 件ずつ確保して送る。送れる行が無くなるか、
// ctx が終わるか、保存先が誤りを返したら戻る。内容を読めない行は WARN を 1 行出して飛ばし、この回は取り直さない。
func (s *NotificationSender) RunOnce(ctx context.Context) error {
	now := s.now()
	stalled, err := s.store.FailStalled(ctx, now.Add(-notificationStallAfter), now)
	if err != nil {
		return fmt.Errorf("止まった通知の検知に失敗: %w", err)
	}
	for _, n := range stalled {
		s.log(ctx, slog.LevelError, "通知が送信中のまま止まった。失敗にした(再送しない)", n, n.AttemptCount,
			&SendError{Kind: entity.ErrorStalled, Stage: stageStalled})
	}
	if s.recipients == nil {
		return nil // 宛先を得る口が無い。行は「待ち」のまま残す
	}
	var after NotificationCursor
	for ctx.Err() == nil {
		c, ok, err := s.store.Claim(ctx, s.now(), after)
		var unreadable *UnreadableNotificationError
		if errors.As(err, &unreadable) {
			s.logger.LogAttrs(ctx, slog.LevelWarn, "通知の内容を読めない。次の行へ進む",
				slog.Int64("notification_id", unreadable.Cursor.ID), slog.String("stage", stageRead))
			after = unreadable.Cursor
			continue
		}
		if err != nil {
			return fmt.Errorf("通知の確保に失敗: %w", err)
		}
		if !ok {
			return nil
		}
		if err := s.deliver(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

// deliver は、確保した 1 件を送り、結果を記す。確保した後は、停止の合図が来ても送信と記録を最後まで行う
// (途中でやめると行が「送信中」に残り、再送できなくなる)。
func (s *NotificationSender) deliver(ctx context.Context, c NotificationClaim) error {
	ctx = context.WithoutCancel(ctx)
	n := c.Notification
	failure := s.send(ctx, c.Source)
	now := s.now()
	attempt := n.AttemptCount + 1
	var err error
	switch {
	case failure == nil:
		err = s.store.MarkSent(ctx, n.ID, now)
	case retryable(failure.Kind) && attempt < notificationMaxAttempts:
		s.log(ctx, slog.LevelWarn, "通知の送信に失敗した。後で再送する", n, attempt, failure)
		err = s.store.MarkRetry(ctx, n.ID, failure.Kind, now.Add(notificationBackoff[attempt-1]), now)
	default:
		s.log(ctx, slog.LevelError, "通知の送信に失敗した。失敗にした(再送しない)", n, attempt, failure)
		err = s.store.MarkFailed(ctx, n.ID, failure.Kind, now)
	}
	if err != nil {
		return fmt.Errorf("通知 %d の結果の記録に失敗: %w", n.ID, err)
	}
	return nil
}

// send は、宛先を得て 1 通を組み立てて送る。宛先の取得から送信の終わりまでを 1 つの期限で打ち切る。
func (s *NotificationSender) send(ctx context.Context, src NotificationSource) *SendError {
	ctx, cancel := context.WithTimeout(ctx, notificationSendTimeout)
	defer cancel()
	address, err := s.recipients.EmailOf(ctx, src.RecipientSub)
	if errors.Is(err, ErrRecipientNotFound) {
		return &SendError{Kind: entity.ErrorRecipientNotFound, Stage: stageRecipient, Err: err}
	}
	if err != nil {
		return &SendError{Kind: entity.ErrorRecipientUnavailable, Stage: stageRecipient, Err: err}
	}
	err = s.mailer.Send(ctx, composeMail(address, src))
	if err == nil {
		return nil
	}
	var failure *SendError
	if errors.As(err, &failure) {
		return failure
	}
	// 段階の分からない失敗は、届いたかもしれないので送り直さない。
	return &SendError{Kind: entity.ErrorDeliveryUnknown, Stage: stageSend, Err: err}
}

// composeMail は代理取消の通知を組み立てる。
func composeMail(to string, src NotificationSource) Mail {
	const layout = "2006-01-02 15:04"
	return Mail{
		To:      to,
		Subject: "予約が取り消されました",
		Body: fmt.Sprintf("管理者があなたの予約を取り消しました。\n\n枠: %s\n開始: %s\n終了: %s\n",
			src.SlotTitle, src.StartAt.In(entity.JST).Format(layout), src.EndAt.In(entity.JST).Format(layout)),
	}
}

// log は失敗のログを 1 行出す。宛先のアドレスも、相手が返した文も出さない。
func (s *NotificationSender) log(ctx context.Context, level slog.Level, msg string, n entity.Notification, attempts int, failure *SendError) {
	s.logger.LogAttrs(ctx, level, msg,
		slog.Int64("notification_id", n.ID),
		slog.String("kind", string(n.Kind)),
		slog.Int("attempt_count", attempts),
		slog.String("error_kind", string(failure.Kind)),
		slog.String("stage", failure.Stage),
		slog.Int("smtp_code", failure.Code),
	)
}
