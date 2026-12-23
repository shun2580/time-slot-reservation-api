package usecase_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// fakeOutbox は通知待ちの保存先の偽物。確保は queue の先頭から 1 件ずつ。
type fakeOutbox struct {
	queue      []entity.Notification
	unreadable map[int64]bool // この id は、元を読めない行
	stalled    []entity.Notification
	afters     []int64 // Claim に渡された位置の id
	calls      []string
	nextAt     time.Time
	kind       entity.NotificationErrorKind
	cutoff     time.Time
	ctxErr     error // 結果を記した時の ctx.Err()
}

func (f *fakeOutbox) Claim(_ context.Context, _ time.Time, after usecase.NotificationCursor) (usecase.NotificationClaim, bool, error) {
	f.afters = append(f.afters, after.ID)
	if len(f.queue) == 0 {
		return usecase.NotificationClaim{}, false, nil
	}
	n := f.queue[0]
	f.queue = f.queue[1:]
	if f.unreadable[n.ID] {
		return usecase.NotificationClaim{}, false, &usecase.UnreadableNotificationError{Cursor: usecase.NotificationCursor{ID: n.ID}}
	}
	start := time.Date(2026, 11, 10, 10, 0, 0, 0, entity.JST)
	return usecase.NotificationClaim{Notification: n, Source: usecase.NotificationSource{
		RecipientSub: "sub-1", SlotTitle: "午前の枠", StartAt: start, EndAt: start.Add(time.Hour)}}, true, nil
}

func (f *fakeOutbox) MarkSent(ctx context.Context, _ int64, _ time.Time) error {
	f.calls, f.ctxErr = append(f.calls, "sent"), ctx.Err()
	return nil
}

func (f *fakeOutbox) MarkRetry(ctx context.Context, _ int64, kind entity.NotificationErrorKind, next, _ time.Time) error {
	f.calls, f.kind, f.nextAt, f.ctxErr = append(f.calls, "retry"), kind, next, ctx.Err()
	return nil
}

func (f *fakeOutbox) MarkFailed(ctx context.Context, _ int64, kind entity.NotificationErrorKind, _ time.Time) error {
	f.calls, f.kind, f.ctxErr = append(f.calls, "failed"), kind, ctx.Err()
	return nil
}

func (f *fakeOutbox) FailStalled(_ context.Context, cutoff, _ time.Time) ([]entity.Notification, error) {
	f.cutoff = cutoff
	return f.stalled, nil
}

type resolverFunc func(ctx context.Context, sub string) (string, error)

func (r resolverFunc) EmailOf(ctx context.Context, sub string) (string, error) { return r(ctx, sub) }

type mailerFunc func(ctx context.Context, m usecase.Mail) error

func (m mailerFunc) Send(ctx context.Context, mail usecase.Mail) error { return m(ctx, mail) }

const testAddress = "Taro.Yamada@example.com"

var notificationNow = time.Date(2026, 11, 1, 9, 0, 0, 500_000_000, entity.JST)

func runSender(t *testing.T, store *fakeOutbox, resolveErr, sendErr error) (logs string, sent []usecase.Mail) {
	t.Helper()
	var buf bytes.Buffer
	sender := usecase.NewNotificationSender(store,
		resolverFunc(func(context.Context, string) (string, error) { return testAddress, resolveErr }),
		mailerFunc(func(_ context.Context, m usecase.Mail) error {
			sent = append(sent, m)
			return sendErr
		}),
		fixedClock{t: notificationNow}, slog.New(slog.NewJSONHandler(&buf, nil)))
	if err := sender.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	return buf.String(), sent
}

func pending(attempts int) []entity.Notification {
	return []entity.Notification{{ID: 7, Kind: entity.NotificationCancelledByAdmin, RecipientUserID: 1, ReservationID: 2, AttemptCount: attempts}}
}

// logLines は JSON のログを 1 行ずつ読む。
func logLines(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("ログを読めない: %v: %s", err, line)
		}
		out = append(out, m)
	}
	return out
}

func keysOf(m map[string]any) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

var failureLogKeys = []string{"attempt_count", "error_kind", "kind", "level", "msg", "notification_id", "smtp_code", "stage", "time"}

func TestNotificationSender_SuccessMarksSent(t *testing.T) {
	store := &fakeOutbox{queue: pending(0)}
	logs, sent := runSender(t, store, nil, nil)
	if len(store.calls) != 1 || store.calls[0] != "sent" {
		t.Errorf("calls = %v, want [sent]", store.calls)
	}
	want := usecase.Mail{
		To:      testAddress,
		Subject: "予約が取り消されました",
		Body:    "管理者があなたの予約を取り消しました。\n\n枠: 午前の枠\n開始: 2026-11-10 10:00\n終了: 2026-11-10 11:00\n",
	}
	if len(sent) != 1 || sent[0] != want {
		t.Errorf("sent = %q, want %q", sent, want)
	}
	if logs != "" {
		t.Errorf("成功でログが出た: %s", logs)
	}
}

func temporary() error {
	return &usecase.SendError{Kind: entity.ErrorSMTPTemporary, Stage: "rcpt", Code: 451, Err: errors.New("451 try later")}
}

func TestNotificationSender_FailuresBackOffThenFail(t *testing.T) {
	now := notificationNow.Truncate(time.Second)
	for _, c := range []struct {
		attempts int
		call     string
		wait     time.Duration
		level    string
	}{
		{0, "retry", time.Minute, "WARN"},
		{1, "retry", 5 * time.Minute, "WARN"},
		{2, "retry", 15 * time.Minute, "WARN"},
		{3, "failed", 0, "ERROR"},
	} {
		store := &fakeOutbox{queue: pending(c.attempts)}
		logs, _ := runSender(t, store, nil, temporary())
		if len(store.calls) != 1 || store.calls[0] != c.call || store.kind != entity.ErrorSMTPTemporary {
			t.Errorf("attempts=%d: calls = %v kind = %q, want %s smtp_temporary", c.attempts, store.calls, store.kind, c.call)
		}
		if c.wait != 0 && !store.nextAt.Equal(now.Add(c.wait)) {
			t.Errorf("attempts=%d: next = %v, want %v", c.attempts, store.nextAt, now.Add(c.wait))
		}
		lines := logLines(t, logs)
		if len(lines) != 1 || lines[0]["level"] != c.level {
			t.Errorf("attempts=%d: ログが %s の 1 行でない: %s", c.attempts, c.level, logs)
		}
	}
}

// steppingClock は、呼ぶ度ではなく advance で進む時計。
type steppingClock struct{ t time.Time }

func (c *steppingClock) Now() time.Time { return c.t }

func TestNotificationSender_BackoffCountsFromTheRecordedFailure(t *testing.T) {
	store := &fakeOutbox{queue: pending(0)}
	clock := &steppingClock{t: notificationNow}
	sender := usecase.NewNotificationSender(store,
		resolverFunc(func(context.Context, string) (string, error) { return testAddress, nil }),
		mailerFunc(func(context.Context, usecase.Mail) error {
			clock.t = clock.t.Add(20 * time.Second) // 送信に 20秒かかって失敗する
			return temporary()
		}),
		clock, slog.New(slog.DiscardHandler))
	if err := sender.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := notificationNow.Truncate(time.Second).Add(20*time.Second + time.Minute); !store.nextAt.Equal(want) {
		t.Errorf("next = %v, want %v(失敗を記録した時刻の 1分後)", store.nextAt, want)
	}
}

// checkOneFailure は、1 件の失敗の記録とログを確かめる。
func checkOneFailure(t *testing.T, resolveErr, sendErr error, wantKind entity.NotificationErrorKind, wantCall, wantLevel string) {
	t.Helper()
	store := &fakeOutbox{queue: pending(0)}
	logs, sent := runSender(t, store, resolveErr, sendErr)
	if len(store.calls) != 1 || store.calls[0] != wantCall || store.kind != wantKind {
		t.Errorf("calls = %v kind = %q, want %s %s", store.calls, store.kind, wantCall, wantKind)
	}
	if resolveErr != nil && len(sent) != 0 {
		t.Errorf("宛先が無いのに送った: %v", sent)
	}
	lines := logLines(t, logs)
	if len(lines) != 1 || lines[0]["level"] != wantLevel || lines[0]["error_kind"] != string(wantKind) {
		t.Fatalf("ログが %s の %s の 1 行でない: %s", wantLevel, wantKind, logs)
	}
	if got := keysOf(lines[0]); !slices.Equal(got, failureLogKeys) {
		t.Errorf("ログの項 = %v, want %v", got, failureLogKeys)
	}
}

func sendError(kind entity.NotificationErrorKind) error {
	return &usecase.SendError{Kind: kind, Stage: "rcpt", Err: errors.New("x")}
}

func TestNotificationSender_RecipientUnavailableIsRetried(t *testing.T) {
	checkOneFailure(t, errors.New("keycloak unreachable"), nil, entity.ErrorRecipientUnavailable, "retry", "WARN")
}

func TestNotificationSender_RecipientNotFoundFailsAtOnce(t *testing.T) {
	checkOneFailure(t, errors.Join(usecase.ErrRecipientNotFound, errors.New("404")), nil, entity.ErrorRecipientNotFound, "failed", "ERROR")
	// 形の正しくない宛先は、送信の部品が「宛先が無い」として返す。
	checkOneFailure(t, nil, sendError(entity.ErrorRecipientNotFound), entity.ErrorRecipientNotFound, "failed", "ERROR")
}

func TestNotificationSender_SMTPConnectIsRetried(t *testing.T) {
	checkOneFailure(t, nil, sendError(entity.ErrorSMTPConnect), entity.ErrorSMTPConnect, "retry", "WARN")
}

func TestNotificationSender_SMTPTemporaryIsRetried(t *testing.T) {
	checkOneFailure(t, nil, temporary(), entity.ErrorSMTPTemporary, "retry", "WARN")
}

func TestNotificationSender_TimeoutIsRetried(t *testing.T) {
	checkOneFailure(t, nil, sendError(entity.ErrorTimeout), entity.ErrorTimeout, "retry", "WARN")
}

func TestNotificationSender_SMTPPermanentFailsAtOnce(t *testing.T) {
	checkOneFailure(t, nil, sendError(entity.ErrorSMTPPermanent), entity.ErrorSMTPPermanent, "failed", "ERROR")
}

func TestNotificationSender_DeliveryUnknownFailsAtOnce(t *testing.T) {
	checkOneFailure(t, nil, sendError(entity.ErrorDeliveryUnknown), entity.ErrorDeliveryUnknown, "failed", "ERROR")
	// 段階の分からない失敗も、届いたかもしれないので送り直さない。
	checkOneFailure(t, nil, errors.New("unexpected"), entity.ErrorDeliveryUnknown, "failed", "ERROR")
}

func TestNotificationSender_LogsNeverHoldTheAddressOrTheServerText(t *testing.T) {
	text := func(s string) error {
		return &usecase.SendError{Kind: entity.ErrorSMTPTemporary, Stage: "rcpt", Code: 450, Err: errors.New(s)}
	}
	for name, errs := range map[string]struct{ resolve, send error }{
		"送信の誤りに宛先と文": {nil, text("450 <" + testAddress + ">: Mailbox pineapple busy")},
		"大小を変えた宛先":   {nil, text("450 rcpt=" + strings.ToUpper(testAddress) + " pineapple")},
		"@ の無い名":     {nil, text("450 user taro.yamada pineapple")},
		"取得の誤りに宛先と文": {errors.New("lookup failed: pineapple user " + testAddress), nil},
		"宛先が無い誤りの文":  {errors.Join(usecase.ErrRecipientNotFound, errors.New("pineapple "+testAddress)), nil},
		"段階の分からない誤り": {nil, errors.New("pineapple " + testAddress)},
	} {
		for _, attempts := range []int{0, 3} {
			store := &fakeOutbox{queue: pending(attempts)}
			logs, _ := runSender(t, store, errs.resolve, errs.send)
			lower := strings.ToLower(logs)
			for _, leaked := range []string{"@", "taro", "yamada", "pineapple", "mailbox"} {
				if strings.Contains(lower, leaked) {
					t.Errorf("%s attempts=%d: ログに %q が出た: %s", name, attempts, leaked, logs)
				}
			}
			lines := logLines(t, logs)
			if len(lines) != 1 || !slices.Equal(keysOf(lines[0]), failureLogKeys) {
				t.Errorf("%s attempts=%d: ログの項が違う: %s", name, attempts, logs)
			}
		}
	}
}

func TestNotificationSender_StalledRowsAreLoggedNotResent(t *testing.T) {
	store := &fakeOutbox{stalled: pending(1)}
	logs, sent := runSender(t, store, nil, nil)
	if want := notificationNow.Truncate(time.Second).Add(-10 * time.Minute); !store.cutoff.Equal(want) {
		t.Errorf("cutoff = %v, want %v", store.cutoff, want)
	}
	if len(sent) != 0 || len(store.calls) != 0 {
		t.Errorf("止まった行を再送した: sent=%v calls=%v", sent, store.calls)
	}
	lines := logLines(t, logs)
	if len(lines) != 1 || lines[0]["level"] != "ERROR" || lines[0]["error_kind"] != "stalled" {
		t.Fatalf("停止の検知のログが無い: %s", logs)
	}
	if got := keysOf(lines[0]); !slices.Equal(got, failureLogKeys) {
		t.Errorf("ログの項 = %v, want %v", got, failureLogKeys)
	}
}

func TestNotificationSender_UnreadableRowIsSkipped(t *testing.T) {
	queue := []entity.Notification{{ID: 3}, {ID: 7, Kind: entity.NotificationCancelledByAdmin}}
	store := &fakeOutbox{queue: queue, unreadable: map[int64]bool{3: true}}
	logs, sent := runSender(t, store, nil, nil)
	if len(sent) != 1 || !slices.Equal(store.calls, []string{"sent"}) {
		t.Errorf("後ろの行が送られていない: sent=%v calls=%v", sent, store.calls)
	}
	if !slices.Equal(store.afters, []int64{0, 3, 3}) {
		t.Errorf("確保の位置 = %v, want [0 3 3](読めない行より後から取る)", store.afters)
	}
	lines := logLines(t, logs)
	if len(lines) != 1 || lines[0]["level"] != "WARN" || lines[0]["notification_id"] != float64(3) || lines[0]["stage"] != "read" {
		t.Fatalf("WARN の 1 行でない: %s", logs)
	}
	if want := []string{"level", "msg", "notification_id", "stage", "time"}; !slices.Equal(keysOf(lines[0]), want) {
		t.Errorf("ログの項 = %v, want %v", keysOf(lines[0]), want)
	}
}

func TestNotificationSender_OneExchangeEndsWithin30Seconds(t *testing.T) {
	var lookup, send time.Time
	var remaining time.Duration
	store := &fakeOutbox{queue: pending(0)}
	sender := usecase.NewNotificationSender(store,
		resolverFunc(func(ctx context.Context, _ string) (string, error) {
			d, ok := ctx.Deadline()
			if !ok {
				t.Fatal("宛先の取得の ctx に期限が無い")
			}
			lookup, remaining = d, time.Until(d)
			return testAddress, nil
		}),
		mailerFunc(func(ctx context.Context, _ usecase.Mail) error {
			send, _ = ctx.Deadline()
			return nil
		}),
		fixedClock{t: notificationNow}, slog.New(slog.DiscardHandler))
	if err := sender.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if remaining > 30*time.Second || remaining < 29*time.Second {
		t.Errorf("1 通の期限まで = %v, want 30s", remaining)
	}
	if !send.Equal(lookup) {
		t.Errorf("送信の期限 %v が宛先の取得の期限 %v と違う(1 つの期限で打ち切る)", send, lookup)
	}
}

func TestNotificationSender_StopSignalDoesNotAbandonAClaimedRow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store := &fakeOutbox{queue: append(pending(0), pending(0)...)}
	var sends int
	sender := usecase.NewNotificationSender(store,
		resolverFunc(func(context.Context, string) (string, error) { return testAddress, nil }),
		mailerFunc(func(sendCtx context.Context, _ usecase.Mail) error {
			sends++
			cancel() // 送信の最中に停止の合図が来る
			return sendCtx.Err()
		}),
		fixedClock{t: notificationNow}, slog.New(slog.DiscardHandler))
	if err := sender.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if sends != 1 || len(store.calls) != 1 || store.calls[0] != "sent" || store.ctxErr != nil {
		t.Errorf("sends=%d calls=%v ctxErr=%v, want 1 件を送って記し、次は確保しない", sends, store.calls, store.ctxErr)
	}
	if len(store.queue) != 1 {
		t.Errorf("停止の合図の後に確保した(残り %d)", len(store.queue))
	}
}

func TestNotificationSender_WithoutAResolverClaimsNothing(t *testing.T) {
	store := &fakeOutbox{queue: pending(0), stalled: pending(1)}
	var buf bytes.Buffer
	sender := usecase.NewNotificationSender(store, nil,
		mailerFunc(func(context.Context, usecase.Mail) error { t.Error("送った"); return nil }),
		fixedClock{t: notificationNow}, slog.New(slog.NewJSONHandler(&buf, nil)))
	if err := sender.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if len(store.queue) != 1 || len(store.calls) != 0 || len(store.afters) != 0 {
		t.Errorf("確保した: queue=%d calls=%v", len(store.queue), store.calls)
	}
	if !strings.Contains(buf.String(), `"error_kind":"stalled"`) {
		t.Errorf("停止の検知は動くはず: %s", buf.String())
	}
}
