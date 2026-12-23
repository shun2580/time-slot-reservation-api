package keycloak

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

const (
	testSecret  = "s3cret-value"
	testToken   = "tok3n-value"
	testSub     = "0b6c1f2e-1111-2222-3333-444455556666"
	testAddress = "user1@example.test"
)

// fakeKeycloak は試験の中の偽の Keycloak(127.0.0.1)。届いた要求を控え、決めた応答を返す。
type fakeKeycloak struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []string // "METHOD 生の路"
	forms    []string // トークンの要求の本文
	auths    []string // 利用者の要求の Authorization

	token http.HandlerFunc
	user  http.HandlerFunc
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.Copy(w, strings.NewReader(body))
	}
}

func userBody(sub, email string) string {
	return fmt.Sprintf(`{"id":%q,"username":"u","email":%q}`, sub, email)
}

func newFake(t *testing.T) *fakeKeycloak {
	t.Helper()
	f := &fakeKeycloak{
		token: reply(200, `{"access_token":"`+testToken+`","expires_in":60,"token_type":"Bearer"}`),
		user:  reply(200, userBody(testSub, testAddress)),
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, req.Method+" "+req.URL.EscapedPath())
		h := f.user
		if req.Method == http.MethodPost {
			_ = req.ParseForm()
			f.forms = append(f.forms, req.PostForm.Encode())
			h = f.token
		} else {
			f.auths = append(f.auths, req.Header.Get("Authorization"))
		}
		f.mu.Unlock()
		h(w, req)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeKeycloak) resolver() *RecipientResolver {
	return NewRecipientResolver(f.srv.URL, "slotres", "slotres-sender", testSecret)
}

func (f *fakeKeycloak) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// assertClean は、誤りの文に秘密・トークン・アドレス・相手の文・URL が出ていないことを確かめる。
func assertClean(t *testing.T, f *fakeKeycloak, err error) {
	t.Helper()
	for _, bad := range []string{testSecret, testToken, testAddress, "example.test", "server-text", f.srv.URL, "127.0.0.1"} {
		if strings.Contains(err.Error(), bad) {
			t.Errorf("誤りの文に %q が出た: %v", bad, err)
		}
	}
}

func TestRecipientResolver_ReadsTheAddressOfTheUser(t *testing.T) {
	f := newFake(t)
	got, err := f.resolver().EmailOf(context.Background(), testSub)
	if err != nil || got != testAddress {
		t.Fatalf("got %q, %v", got, err)
	}
	want := []string{"POST /realms/slotres/protocol/openid-connect/token", "GET /admin/realms/slotres/users/" + testSub}
	if seen := f.seen(); fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Errorf("要求 = %v, want %v", seen, want)
	}
	if f.forms[0] != "client_id=slotres-sender&client_secret="+testSecret+"&grant_type=client_credentials" {
		t.Errorf("トークンの要求 = %q", f.forms[0])
	}
	if f.auths[0] != "Bearer "+testToken {
		t.Errorf("Authorization = %q", f.auths[0])
	}
}

// 利用者の ID は路の 1 節にする。/ や ? を含んでも、別の路や問いにならない。
func TestRecipientResolver_EscapesTheUserID(t *testing.T) {
	f := newFake(t)
	sub := "a/../b?x=1#y"
	f.user = reply(200, userBody(sub, testAddress))
	if _, err := f.resolver().EmailOf(context.Background(), sub); err != nil {
		t.Fatal(err)
	}
	if got, want := f.seen()[1], "GET /admin/realms/slotres/users/a%2F..%2Fb%3Fx=1%23y"; got != want {
		t.Errorf("利用者の要求 = %q, want %q", got, want)
	}
}

func TestRecipientResolver_AUserIDThatIsNoPathSegmentIsNotAsked(t *testing.T) {
	for _, sub := range []string{"", ".", ".."} {
		f := newFake(t)
		_, err := f.resolver().EmailOf(context.Background(), sub)
		if err == nil || errors.Is(err, usecase.ErrRecipientNotFound) {
			t.Errorf("%q の err = %v", sub, err)
		}
		if seen := f.seen(); len(seen) != 0 {
			t.Errorf("%q で要求が出た: %v", sub, seen)
		}
	}
}

func TestRecipientResolver_UserNotFoundIsNoRecipient(t *testing.T) {
	f := newFake(t)
	f.user = reply(404, `{"error":"server-text User not found"}`)
	_, err := f.resolver().EmailOf(context.Background(), testSub)
	if !errors.Is(err, usecase.ErrRecipientNotFound) {
		t.Fatalf("err = %v", err)
	}
	assertClean(t, f, err)
}

func TestRecipientResolver_NoUsableAddressIsNoRecipient(t *testing.T) {
	bodies := map[string]string{
		"属性が無い":   `{"id":"` + testSub + `","username":"u"}`,
		"null":    `{"id":"` + testSub + `","email":null}`,
		"空":       userBody(testSub, ""),
		"@ が無い":   userBody(testSub, "server-text"),
		"表示名付き":   userBody(testSub, "A <user1@example.test>"),
		"2 つ":     userBody(testSub, "user1@example.test, user2@example.test"),
		"改行":      userBody(testSub, "user1@example.test\r\nBcc: user2@example.test"),
		"前後の空白":   userBody(testSub, " user1@example.test "),
		"宛先が空の括弧": userBody(testSub, "<>"),
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.user = reply(200, body)
			got, err := f.resolver().EmailOf(context.Background(), testSub)
			if got != "" || !errors.Is(err, usecase.ErrRecipientNotFound) {
				t.Fatalf("got %q, %v", got, err)
			}
			assertClean(t, f, err)
		})
	}
}

// 利用者の 404 とアドレスの無い利用者の他は、全て「宛先を取得できない」。
func TestRecipientResolver_OtherFailuresAreNotNoRecipient(t *testing.T) {
	okUser := userBody(testSub, testAddress)
	cases := map[string]struct{ token, user http.HandlerFunc }{
		"token 400":          {token: reply(400, `{"error":"server-text"}`)},
		"token 401":          {token: reply(401, `{"error":"server-text"}`)},
		"token 404":          {token: reply(404, `{"error":"server-text Realm does not exist"}`)},
		"token 500":          {token: reply(500, "server-text")},
		"token が JSON でない":   {token: reply(200, "server-text")},
		"token が空":           {token: reply(200, `{}`)},
		"token の型が違う":        {token: reply(200, `{"access_token":1}`)},
		"user 401":           {user: reply(401, `{"error":"server-text"}`)},
		"user 403":           {user: reply(403, `{"error":"server-text"}`)},
		"user 500":           {user: reply(500, okUser)},
		"user 204":           {user: reply(204, "")},
		"user が JSON でない":    {user: reply(200, "server-text")},
		"user の後に余り":         {user: reply(200, okUser+"server-text")},
		"user が配列":           {user: reply(200, `[`+okUser+`]`)},
		"user が null":        {user: reply(200, `null`)},
		"user に id が無い":      {user: reply(200, `{"realm":"server-text"}`)},
		"user の id が違う":      {user: reply(200, userBody("someone-else", testAddress))},
		"user の email の型が違う": {user: reply(200, `{"id":"`+testSub+`","email":1}`)},
		"user が途中で切れる": {user: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = io.Copy(w, strings.NewReader(okUser))
		}},
		"user の返事の前に切れる": {user: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			if c.token != nil {
				f.token = c.token
			}
			if c.user != nil {
				f.user = c.user
			}
			got, err := f.resolver().EmailOf(context.Background(), testSub)
			if got != "" || err == nil || errors.Is(err, usecase.ErrRecipientNotFound) {
				t.Fatalf("got %q, %v", got, err)
			}
			assertClean(t, f, err)
		})
	}
}

func TestRecipientResolver_CannotConnect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	_, err = NewRecipientResolver("http://"+addr, "slotres", "slotres-sender", testSecret).EmailOf(context.Background(), testSub)
	if err == nil || errors.Is(err, usecase.ErrRecipientNotFound) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), addr) || strings.Contains(err.Error(), testSecret) {
		t.Errorf("接続先か秘密が出た: %v", err)
	}
}

// 本文は 1 MiB まで。丁度の大きさは読み、1 バイト超える応答は読めない応答。
func TestRecipientResolver_LimitsTheResponseBody(t *testing.T) {
	pad := func(body string, size int) string { return body + strings.Repeat(" ", size-len(body)) }
	user := userBody(testSub, testAddress)
	token := `{"access_token":"` + testToken + `"}`

	f := newFake(t)
	f.token = reply(200, pad(token, 1<<20))
	f.user = reply(200, pad(user, 1<<20))
	if got, err := f.resolver().EmailOf(context.Background(), testSub); err != nil || got != testAddress {
		t.Fatalf("丁度 1 MiB: %q, %v", got, err)
	}

	for name, set := range map[string]func(*fakeKeycloak){
		"token": func(f *fakeKeycloak) { f.token = reply(200, pad(token, 1<<20+1)) },
		"user":  func(f *fakeKeycloak) { f.user = reply(200, pad(user, 1<<20+1)) },
	} {
		f := newFake(t)
		set(f)
		got, err := f.resolver().EmailOf(context.Background(), testSub)
		if got != "" || err == nil || errors.Is(err, usecase.ErrRecipientNotFound) {
			t.Errorf("%s が 1 MiB を超える: %q, %v", name, got, err)
		}
	}
}

// 終わらない本文は、上限まで読んだ所で打ち切る(期限を待たない)。
func TestRecipientResolver_StopsReadingAnEndlessBody(t *testing.T) {
	f := newFake(t)
	release := make(chan struct{})
	// Cleanup は後に足した物から走る。偽の server の Close が待たないように、先に応答の手を放す。
	t.Cleanup(func() { close(release) })
	f.user = func(w http.ResponseWriter, _ *http.Request) {
		// 上限の先(4 MiB)まで流して、本文を閉じずに待つ。上限が無ければ期限まで戻らない。
		chunk := bytes.Repeat([]byte(" "), 64<<10)
		for range 64 {
			if _, err := io.Copy(w, bytes.NewReader(chunk)); err != nil {
				return
			}
		}
		w.(http.Flusher).Flush()
		<-release
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := f.resolver().EmailOf(ctx, testSub)
	if err == nil || !strings.Contains(err.Error(), "larger than 1048576 bytes") {
		t.Fatalf("err = %v", err)
	}
}

// ctx の期限が来たら、応答を待たず、本文の途中でも戻る。
func TestRecipientResolver_StopsAtTheDeadline(t *testing.T) {
	for _, name := range []string{"token の応答が来ない", "user の応答が来ない", "user の本文が途中で止まる"} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			release := make(chan struct{})
			// Cleanup は後に足した物から走る。偽の server の Close が待たないように、先に応答の手を放す。
			t.Cleanup(func() { close(release) })
			silent := func(http.ResponseWriter, *http.Request) { <-release }
			switch name {
			case "token の応答が来ない":
				f.token = silent
			case "user の応答が来ない":
				f.user = silent
			default:
				f.user = func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{"id":"`))
					w.(http.Flusher).Flush()
					<-release
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := f.resolver().EmailOf(ctx, testSub)
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil || errors.Is(err, usecase.ErrRecipientNotFound) {
					t.Errorf("err = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("期限を過ぎても戻らない")
			}
		})
	}
}

// 転送には付いて行かない。転送先には何も届かない(秘密もトークンも渡らない)。
func TestRecipientResolver_DoesNotFollowRedirects(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, at := range []string{"token", "user"} {
			other := newFake(t)
			f := newFake(t)
			to := func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Location", other.srv.URL+req.URL.Path)
				w.WriteHeader(status)
			}
			if at == "token" {
				f.token = to
			} else {
				f.user = to
			}
			got, err := f.resolver().EmailOf(context.Background(), testSub)
			if got != "" || err == nil || errors.Is(err, usecase.ErrRecipientNotFound) {
				t.Errorf("%s の %d: %q, %v", at, status, got, err)
			}
			if seen := other.seen(); len(seen) != 0 {
				t.Errorf("%s の %d: 転送先に届いた %v", at, status, seen)
			}
		}
	}
}

func TestRecipientResolver_UsesNoProxy(t *testing.T) {
	r := NewRecipientResolver("http://keycloak.invalid", "slotres", "slotres-sender", testSecret)
	if tr, ok := r.client.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Errorf("transport = %#v", r.client.Transport)
	}
}

func TestRecipientResolver_HidesTheClientSecret(t *testing.T) {
	r := NewRecipientResolver("http://keycloak.invalid", "slotres", "slotres-sender", testSecret)
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("r", "resolver", r, "value", *r)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("r", "resolver", r, "value", *r)
	for _, out := range []string{
		fmt.Sprint(r), fmt.Sprintf("%+v", r), fmt.Sprintf("%#v", r), fmt.Sprintf("%s", r),
		fmt.Sprint(*r), fmt.Sprintf("%+v", *r), fmt.Sprintf("%#v", *r), buf.String(),
	} {
		if strings.Contains(out, testSecret) {
			t.Errorf("秘密が出た: %s", out)
		}
	}
}
