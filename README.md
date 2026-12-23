> 作成中。現在の進み具合:
> - 第1段階の土台・認証・枠の管理:完了
> - 予約・再予約・本人取消・同時予約の競合テスト:完了
> - 第2段階(代理取消・通知):未着手

# 枠予約 API

定員制シェアスペース(コワーキングの1日利用など)の時間枠予約 API。Go / MySQL / Docker Compose / Keycloak で作る。

> 第1段階を作成中。予約の一覧と詳細(`GET /reservations`・`GET /reservations/{id}`・`GET /slots/{id}/reservations`)は、まだ 501 を返す。

Go のバックエンド開発力(レイヤー設計・SQL・トランザクション・認可・テスト)を示すポートフォリオとして作っている。定員の判定と同時予約の排他制御が中心。

## 開発の進め方

仕様・テーブル定義・OpenAPI と設計判断は自分で詰める(正本は下の「正本」の節)。実装は、AI エージェントが作る開発の仕組み(以下「ファクトリー」)が契約ごとに作る。

- 契約は、1 つの変更の目的と受け入れ条件を書いた GitHub の issue。自分が承認(`approved` ラベル)してから、AI エージェントが実装に入る。
- AI エージェントは契約ごとに PR を作る。PR には自動の AI レビューと CI(テストと安全検査)が掛かる。
- AI エージェントが作る PR には、全て自分の Approve が要る(`.github/CODEOWNERS`)。自分がレビューして Approve し、マージする。
- 予約の核心(ロック・定員の判定・同時予約の競合テスト)も、同じ流れで作る。自分では書かない。
- 第1段階の土台(認証・枠の管理)も、AI エージェントが実装し、自分がレビューした。

## ディレクトリ構成と Laravel との対応

PHP / Laravel の経験がある人向けに、Go 側の置き場所を対応づける。

| パス | Laravel での近い物 | 役割 |
|---|---|---|
| `cmd/api` | `public/index.php` と bootstrap | エントリポイント。起動と配線を行う |
| `internal/config` | `config/*.php` と `.env` | 設定の読み込み(値は `.env` から) |
| `internal/entity` | Eloquent の Model | 業務の型。DB を知らない純粋な型 |
| `internal/usecase` | Service・Action クラス | 業務ルールの置場。認可もここで行う |
| `internal/repository` | Eloquent のクエリ / Repository | SQL を手書きする層 |
| `internal/handler` | Controller とルート | リクエストの受付とレスポンスの組み立て |
| `internal/middleware` | Middleware | 認証(JWT 検証)やリクエスト ID の付与 |
| `migrations` | `database/migrations` | スキーマ変更(golang-migrate の SQL ファイル) |
| `docker-compose.yml` | Laravel Sail | API・MySQL・Keycloak などの起動定義 |
| テスト | PHPUnit と `RefreshDatabase` | usecase の単体テスト、testcontainers による使い捨て MySQL |

## 正本

仕様と設計判断は次の3つが正本。実装はこれらと食い違わせない。

- [仕様](docs/time_slot_reservation_api.md)
- [テーブル定義](docs/time_slot_reservation_api_tables.md)
- [OpenAPI 定義](api/openapi.yaml)

## 作る順番

- 第1段階: Docker Compose(API・MySQL・Keycloak)、マイグレーション、OpenAPI、JWT の検証、枠の管理、空き枠の検索、予約・再予約・本人取消・自分の予約一覧、予約の履歴、同時予約の競合テスト
- 第2段階: 代理取消、通知待ちの書き込み、送信処理(別プロセス)、Keycloak 管理APIからの宛先取得、Mailpit

## 起動方法

(後日記す)

## 環境変数

(後日記す)

## 試験の実行方法

(後日記す)
