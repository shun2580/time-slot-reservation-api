# 枠予約 API

定員制シェアスペース(コワーキングの1日利用など)の時間枠予約 API。Go / MySQL / Docker Compose / Keycloak で作る。

Go のバックエンド開発力(レイヤー設計・SQL・トランザクション・認可・テスト)を示すポートフォリオとして作っている。定員の判定と同時予約の排他制御が中心。

## 見どころ

- 定員の判定と排他: 予約は、枠の行を `SELECT ... FOR UPDATE` でロックしてから、有効な予約を数えて定員と比べる。判定の順は [`internal/usecase/reservation.go`](internal/usecase/reservation.go) の `Reserve`、ロックは [`internal/repository/slot.go`](internal/repository/slot.go) の `LockByPublicID`、隔離水準(READ COMMITTED)とその理由は [`internal/repository/tx.go`](internal/repository/tx.go)。
- それを守る試験: 使い捨ての MySQL に同時の呼びを投げる。定員と重複予約は [`reservation_concurrent_test.go`](internal/repository/reservation_concurrent_test.go) の `TestReservationRepository_Concurrent_Capacity`。取消が重なる場合は [`reservation_cancel_concurrent_test.go`](internal/repository/reservation_cancel_concurrent_test.go) と [`reservation_admin_cancel_concurrent_test.go`](internal/repository/reservation_admin_cancel_concurrent_test.go)。
- 設計判断と理由: 仕様の[設計判断の記録](docs/time_slot_reservation_api.md#設計判断の記録)。曖昧な点をどう読んだかは[実装時の解釈](docs/time_slot_reservation_api.md#実装時の解釈)。
- 件数が増えた時の一覧の検索の実測(EXPLAIN): [`docs/query_plans.md`](docs/query_plans.md)。

## 進み具合と作る範囲

| 段階 | 作るもの | 状態 |
|---|---|---|
| 第1段階 | Docker Compose(API・MySQL・Keycloak)、マイグレーション、OpenAPI、JWT の検証、枠の管理、空き枠の検索、予約・再予約・本人取消・自分の予約一覧、予約の履歴、同時予約の競合テスト | 完了 |
| 第2段階 | 代理取消、通知待ちの書き込み、送信処理(別プロセス)、Keycloak 管理APIからの宛先取得、Mailpit | 完了 |
| 第3段階 | README と設計判断の整理、EXPLAIN による検索の確認 | 完了 |
| 第4段階以降 | gRPC の入口、Next.js の画面 | 作っていない |

仕様の[将来の課題](docs/time_slot_reservation_api.md#将来の課題)にある、個人データの保存期間の扱い、退会の扱い、枠の作成の二重送信の防止、本番のメールサーバーを使った送信(暗号化・認証)も作っていない。同じ所にある、利用者 1 人の認証がデータベースで待つ間、ほかの利用者の認証も待つことがある点の解消にも、まだ手を付けていない。

## 起動方法

要る物は Docker(Docker Compose を含む)。リポジトリの直下で次を打つ。

```sh
cp .env.example .env
docker compose up -d --build --wait
```

`.env.example` の値は見本のダミーで、手元で動かすためのもの。見本の値のままでも手元では動く。書き換えるなら、初めて起動する前に書き換える。写した `.env` は git の追跡外になる。前の版で作った `.env` がある時は、上書きせず、`.env.example` にあって `.env` に無い行を写し足す。

起動は次で確かめる。`{"status":"ok"}` が返れば、API は動いている。

```sh
curl http://localhost:8080/healthz
```

`/healthz` のほかの呼びにはトークンが要る。Keycloak からトークンを取って API を呼ぶ例は [`http/slots.http`](http/slots.http) にある(VS Code の REST Client 拡張用。使い方はファイルの先頭)。開発用の利用者は `user1` と `user2`、管理者は `admin1` で、パスワードは `.env` の `SLOTRES_` で始まる値。

`http/slots.http` を使う前に、次の 2 つをする。

1. 拡張はパスワードを `http/.env` から読むので、リポジトリの直下で次を打って、`.env` を `http/` からも読めるようにする。`http/.env` も git の追跡外になる。

   ```sh
   ln -s ../.env http/.env
   ```

2. 4 番の枠の日時(`startAt`・`endAt`・`reservationDeadlineAt`)と、5 番の一覧の `from`・`to` の両方を書き換える。開始は送る日より 2 日以上後の日にして、締切はその前日にする。`from` と `to` は、その開始の日を挟む。4 番が過去の日時のままだと枠は作れるが予約が 422 になり、5 番を書き換えないと一覧が 0 件になる。5 番は 9 番(公開)の後に送る。公開の前の枠は、利用者の一覧に出ない。

開く口は次の 3 つで、どれも `127.0.0.1` だけに開く。

| 口 | 中身 |
|---|---|
| `http://localhost:8080` | API と、API を呼ぶ画面(Swagger UI)。画面のコンテナ(`swagger-ui`)が受けて API へ中継する。`swagger-ui` が動いている間だけ開くので、`api` だけを起動しても開かない |
| `http://localhost:8081` | Keycloak の管理画面(`.env` の `KC_BOOTSTRAP_ADMIN_` で始まる値でログインする) |
| `127.0.0.1:3307` | MySQL(手元の DB クライアント用) |

送信処理(`sender`)と、開発用のメールの受け皿(`mailpit`)も起動する。受け皿は、画面の口も SMTP の口もホストへは出さない。届いたメールは次で見る。送信処理は、通知待ちの行があると、宛先のメールアドレスを Keycloak の管理 API から取って送る。

```sh
docker compose exec mailpit wget -qO- http://127.0.0.1:8025/api/v1/messages
```

止め方は次のとおり。続きから使う時は `stop` と `start` を使う。

```sh
docker compose stop      # コンテナを止める。コンテナも DB の中身も残る
docker compose start     # stop で止めたコンテナを起こす
docker compose down      # コンテナを消す。DB の中身は残るが、Keycloak の利用者は次の起動で作り直される
docker compose down -v   # DB の中身も消す
```

`down` の後に起動すると、利用者は同じ名前でも別の利用者になる。DB の枠と予約は残るが、前に取った予約は本人の予約一覧に出なくなり、席が残っていれば、同じ枠をもう 1 度予約できる(前の予約も席を使ったまま残る)。

### ブラウザから API を呼ぶ(Swagger UI)

1. 利用者のトークンを取る。リポジトリの直下で次を打つと、パスワードは `.env` から読まれる。応答の `access_token` の値がトークン。

   ```sh
   curl -s http://localhost:8081/realms/slotres/protocol/openid-connect/token \
     -d grant_type=password -d client_id=slot-api-client -d username=user1 \
     --data-urlencode "password=$(sed -n 's/^SLOTRES_USER1_PASSWORD=//p' .env)"
   ```

2. <http://localhost:8080/> を開き、「Authorize」を押してトークンの値を貼る(先頭の `Bearer` は付けない)。
3. 呼びたい操作を開き、「Try it out」、「Execute」の順に押す。

   取消の `reservationId` に入れるのは、枠の id ではなく予約の id(予約した時の応答や予約の一覧で、`slot` の中でなく外にある `id`)で、枠の id を入れると 404 になる。

画面と API は同じ口(8080)から出るので、API に CORS は足していない。`swagger-ui` が止まっている間は、画面も手元からの API の呼びも届かない。`api` が止まっている間の呼びは 502 になる。実行した後の「Curl」の欄にはトークンがそのまま出るので、画面の写しを人に渡す時はその欄を写さない。トークンは 300 秒で切れる。401 が出たら取り直す。

## 代理取消から通知メールまでの通しの確かめ

管理者の代理取消から、通知メールが Mailpit に届くまでを、手元の Docker Compose で確かめる。予約(9a)から代理取消(9f)までは、Keycloak のコンテナを作り直さずに続けて打つ。作り直すと予約した利用者が居なくなり、通知は届かない(状態は `failed` になる)。

1. `.env` を用意してから(「起動方法」の節)、起動する。`http/.env` がまだ無ければ、「起動方法」の節のとおりに用意する。

   ```sh
   docker compose up -d --build --wait
   ```

2. `http/slots.http` の 2・3・4・9・9a・9f を順に送る。4 の日時は、「起動方法」の節のとおりに書き換えてから送る。9e(本人取消)は送らない。9f は 204 が返る。
3. 通知待ちの行を見る。`status` が `sent` なら送信済み。送信処理は 5 秒ごとに行を確かめるので、`pending` なら少し待ってもう一度打つ。

   ```sh
   docker compose exec mysql sh -c 'MYSQL_PWD="$MYSQL_PASSWORD" mysql -u"$MYSQL_USER" "$MYSQL_DATABASE" -e "SELECT id, kind, status, attempt_count, last_error_kind FROM notification_outbox"'
   ```

4. 届いたメールを見る。宛先は `user1@example.test`、件名は「予約が取り消されました」。

   ```sh
   docker compose exec mailpit wget -qO- http://127.0.0.1:8025/api/v1/messages
   ```

メールは Mailpit で受け止め、外へは出ない。届かない時は、3 の `last_error_kind` と `docker compose logs sender` を見る。

## 開発の進め方

仕様・テーブル定義・OpenAPI と設計判断は、AI の提案を検討して自分で決める。影響の小さい既定値と実装時の解釈の多くは AI が決め、仕様書の「設計判断の記録」と「実装時の解釈」にその旨を書いている(正本は下の「正本」の節)。実装は、AI エージェントが作る開発の仕組み(以下「ファクトリー」)が契約ごとに作る。

- 契約は、1 つの変更の目的と受け入れ条件を書いた GitHub の issue。自分が承認(`approved` ラベル)してから、AI エージェントが実装に入る。
- AI エージェントは契約ごとに PR を作る。PR には自動の AI レビューと CI(テストと安全検査)が掛かる。
- AI エージェントが作る PR には、全て自分の Approve が要る(`.github/CODEOWNERS`)。自分がレビューして Approve し、マージする。
- 予約の核心(ロック・定員の判定・同時予約の競合テスト)も、同じ流れで作る。自分では書かない。
- 第1段階の土台(認証・枠の管理)も、AI エージェントが実装し、自分がレビューした。
- 自動の AI レビューが見る項目は[レビューの点検表](docs/review-checklist.md)(英語)。

## 正本

仕様と設計判断は次の3つが正本。実装はこれらと食い違わせない。

- [仕様](docs/time_slot_reservation_api.md)
- [テーブル定義](docs/time_slot_reservation_api_tables.md)
- [OpenAPI 定義](api/openapi.yaml)

## ディレクトリ構成と Laravel との対応

PHP / Laravel の経験がある人向けに、Go 側の置き場所を対応づける。

| パス | Laravel での近い物 | 役割 |
|---|---|---|
| `cmd/api` | `public/index.php` と bootstrap | エントリポイント。起動と配線を行う |
| `cmd/sender` | `php artisan queue:work` のワーカー | 通知待ちの行を読んでメールを送る別プロセス |
| `internal/config` | `config/*.php` と `.env` | 設定の読み込み(環境変数から。`.env` の値は Docker Compose が環境変数にして渡す) |
| `internal/entity` | Eloquent の Model | 業務の型。DB を知らない純粋な型 |
| `internal/usecase` | Service・Action クラス | 業務ルールの置場。認可もここで行う |
| `internal/repository` | Eloquent のクエリ / Repository | SQL を手書きする層 |
| `internal/handler` | Controller とルート | リクエストの受付とレスポンスの組み立て |
| `internal/middleware` | Middleware | 認証(JWT 検証)やリクエスト ID の付与 |
| `internal/keycloak` | 外部 API を呼ぶ Service クラス | 通知の宛先を Keycloak の管理 API から取る |
| `internal/mail` | `Mail` ファサード | SMTP でメールを送る |
| `migrations` | `database/migrations` | スキーマ変更(golang-migrate の SQL ファイル) |
| `api` | (Laravel の標準には無い) | OpenAPI の定義 |
| `docker-compose.yml` | Laravel Sail | API・MySQL・Keycloak などの起動定義 |
| `docker` | Sail の設定ファイル | Keycloak の realm と Swagger UI の中継の設定 |
| `http` | (Laravel の標準には無い) | API を呼ぶ例(VS Code の REST Client 用) |
| `scripts/ci` | `composer` の scripts | CI が走らせる検査の script |
| テスト | PHPUnit と `RefreshDatabase` | usecase の単体テスト、testcontainers による使い捨て MySQL |

## 環境変数

`.env.example` を写した `.env` に、次の名前が全部そろっている。値が欠けていると、`docker compose` は欠けた名前を示して止まる。

| 名前 | 使い道 | 読むサービス |
|---|---|---|
| `APP_HTTP_ADDR` | API が待ち受けるアドレス | api |
| `APP_DB_HOST` | DB のホスト名 | migrate・api・sender |
| `APP_DB_PORT` | DB のポート | migrate・api・sender |
| `APP_DB_USER` | アプリが使う DB の利用者 | mysql・migrate・api・sender |
| `APP_DB_PASSWORD` | その利用者のパスワード(記号 `@ : / ? # %` は使わない) | mysql・migrate・api・sender |
| `APP_DB_NAME` | DB の名前 | mysql・migrate・api・sender |
| `APP_KEYCLOAK_ISSUER` | 受け付けるトークンの発行者(`iss`) | api |
| `APP_KEYCLOAK_JWKS_URL` | トークンの署名を確かめる公開鍵の取得先 | api |
| `APP_JWT_AUDIENCE` | トークンの `aud` に求める値 | api |
| `APP_SMTP_HOST` | メールサーバーのホスト名 | sender |
| `APP_SMTP_PORT` | メールサーバーのポート | sender |
| `APP_MAIL_FROM` | 通知メールの差出人 | sender |
| `APP_KEYCLOAK_REALM_URL` | 通知の宛先を読む Keycloak の realm の URL | sender |
| `APP_KEYCLOAK_CLIENT_ID` | 宛先を読むサービス用クライアントの ID | sender |
| `APP_KEYCLOAK_CLIENT_SECRET` | そのクライアントの秘密(Keycloak が realm を取り込む時にも使う) | keycloak・sender |
| `MYSQL_ROOT_PASSWORD` | MySQL の root のパスワード | mysql |
| `KC_BOOTSTRAP_ADMIN_USERNAME` | Keycloak の初期管理者の名前 | keycloak |
| `KC_BOOTSTRAP_ADMIN_PASSWORD` | Keycloak の初期管理者のパスワード | keycloak |
| `SLOTRES_USER1_PASSWORD` | 開発用の利用者 `user1` のパスワード | keycloak |
| `SLOTRES_USER2_PASSWORD` | 開発用の利用者 `user2` のパスワード | keycloak |
| `SLOTRES_ADMIN1_PASSWORD` | 開発用の管理者 `admin1` のパスワード | keycloak |

## 試験の実行方法

要る物は Go と Docker。Go の版は `go.mod` の `go` の行で決まる(CI も同じ行の版を使う)。

全部の試験:

```sh
go test ./...
```

DB を使う試験は、testcontainers-go で MySQL のコンテナを立てる。Docker が使えない時、これらの試験は飛ばされず、失敗する。

CI の `test` が走らせる script(整形・`go vet`・ビルド・試験)は、次で打つ。`bash` と `python3` も要る。

```sh
bash scripts/ci/test.sh
```

こちらは、飛ばした試験が 1 つでもあると失敗する。Go の版を自動では取りに行かないので、手元の `go` が `go.mod` の版以上である必要がある。結果は `test-results/` に書き出す。

Docker を使わない試験だけを走らせる時は、次の package を指定する。

```sh
go test ./cmd/sender ./internal/config ./internal/entity ./internal/keycloak ./internal/mail ./internal/middleware ./internal/usecase
```

`cmd/api`・`internal/handler` と `internal/repository` 以下は、Docker を使う試験を含むので入れていない。

## ライセンス

MIT License。全文は [`LICENSE`](LICENSE)。
