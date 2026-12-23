// Package keycloak は、Keycloak の管理 API から通知の宛先のメールアドレスを得る。
package keycloak

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// maxResponseBytes は、応答の本文として読む上限。超える応答は読めない応答として扱う。
const maxResponseBytes = 1 << 20

const redacted = "<redacted>"

// RecipientResolver は、サービス用クライアントとして(client credentials で)トークンを取り、
// 管理 API で利用者 1 人を読んで、メールアドレスを返す。usecase.RecipientResolver を満たす。
//
// どの誤りの文も固定の文と HTTP の状態だけで、相手の応答・秘密・トークン・アドレス・URL を含まない。
type RecipientResolver struct {
	client   *http.Client
	tokenURL string
	usersURL string // 末尾の / の後に利用者の ID を付ける

	clientID     string
	clientSecret string
}

var _ usecase.RecipientResolver = (*RecipientResolver)(nil)

// NewRecipientResolver は RecipientResolver を作る。baseURL は Keycloak の根(末尾の / なし)、
// realm は realm の名。この 2 つはトークンの口と利用者の口の両方に使うので、realm の名の誤りは
// 利用者を取る前にトークンの段で失敗する(利用者の 404 = 宛先が無い、に化けない)。
func NewRecipientResolver(baseURL, realm, clientID, clientSecret string) *RecipientResolver {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// つなぎ先は設定の URL だけ。環境の HTTP_PROXY を通さない。
	transport.Proxy = nil
	segment := url.PathEscape(realm)
	return &RecipientResolver{
		client: &http.Client{
			Transport: transport,
			// 転送には付いて行かない(秘密やトークンを別の所へ送らない)。3xx はそのまま失敗になる。
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		tokenURL:     baseURL + "/realms/" + segment + "/protocol/openid-connect/token",
		usersURL:     baseURL + "/admin/realms/" + segment + "/users/",
		clientID:     clientID,
		clientSecret: clientSecret,
	}
}

// EmailOf は、利用者 keycloakSub のメールアドレスを返す。利用者を取る要求が 404 の時と、
// 使えるアドレス(表示名などの無い 1 つのアドレス)が無い時は usecase.ErrRecipientNotFound を
// 包んで返し、他の失敗は全て、それを包まない誤りを返す(宛先を取得できない)。
// 期限は ctx が決め、ここでは延ばさない。
func (r *RecipientResolver) EmailOf(ctx context.Context, keycloakSub string) (string, error) {
	// 空と . と .. は路の 1 節にならず、別の口を指すので、要求を出さない。
	if keycloakSub == "" || keycloakSub == "." || keycloakSub == ".." {
		return "", errors.New("keycloak: the user id cannot be a path segment")
	}
	token, err := r.token(ctx)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.usersURL+url.PathEscape(keycloakSub), nil)
	if err != nil {
		return "", errors.New("keycloak: user request cannot be built")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return "", errors.New("keycloak: user request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("keycloak: no such user: %w", usecase.ErrRecipientNotFound)
	}
	var user struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	}
	if err := decode(resp, "user", &user); err != nil {
		return "", err
	}
	// 利用者でない物(別の口の 200)を「アドレスの無い利用者」と読むと、再送せず失敗になる。
	if user.ID != keycloakSub {
		return "", errors.New("keycloak: the response is not the user that was asked for")
	}
	if !entity.IsBareAddress(user.Email) {
		return "", fmt.Errorf("keycloak: the user has no usable address: %w", usecase.ErrRecipientNotFound)
	}
	return user.Email, nil
}

// token は、client credentials でアクセストークンを取る。1 件ごとに取り、持ち回らない。
func (r *RecipientResolver) token(ctx context.Context) (string, error) {
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {r.clientID},
		"client_secret": {r.clientSecret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", errors.New("keycloak: token request cannot be built")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return "", errors.New("keycloak: token request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := decode(resp, "token", &body); err != nil {
		return "", err
	}
	if body.AccessToken == "" {
		return "", errors.New("keycloak: the token response has no access token")
	}
	return body.AccessToken, nil
}

// decode は、200 の応答の本文を上限まで読んで JSON として v に入れる。what は誤りの文に使う固定の語。
func decode(resp *http.Response, what string, v any) error {
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("keycloak: %s request got status %d", what, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("keycloak: %s response cannot be read", what)
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("keycloak: %s response is larger than %d bytes", what, maxResponseBytes)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("keycloak: %s response is not the expected JSON", what)
	}
	return nil
}

// String は %v / %+v / %s 用。秘密は伏せる。
func (r RecipientResolver) String() string {
	return fmt.Sprintf("keycloak.RecipientResolver{tokenURL:%s clientID:%s clientSecret:%s}", r.tokenURL, r.clientID, redacted)
}

// GoString は %#v 用。
func (r RecipientResolver) GoString() string { return r.String() }

// LogValue は slog 用。
func (r RecipientResolver) LogValue() slog.Value { return slog.StringValue(r.String()) }
