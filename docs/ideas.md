# 仕様外の案(実装しない・作者の裁量)

AI エージェントの報告の「ideas」欄から集めた案の一覧。いずれも仕様(docs/time_slot_reservation_api.md)には無く、書いた時点では実装していない(後で実装した案や、別の形で済んだ案は、その行に書く)。採否は作者が決める。仕様の穴(Problem の errors 欠如など)は仕様内の持ち越しゆえここには載せない。

- **Config の DBDSN を JSON 出力から伏せる案** — `Config` を `json.Marshal` すると DBDSN が平文で出る。`json:"-"` を付けるか `MarshalJSON` で伏せる案。
  - 出どころ: 作業の記録
  - 分類: セキュリティ

- **起動時に APP_DB_PORT の数値検査と APP_HTTP_ADDR の host:port 検査を入れる案** — 現状は「欠け」の検査のみ。
  - 出どころ: 作業の記録
  - 分類: 運用

- **repository の試験を TestMain で1コンテナ共有する案** — Reset で場面を分ければ試験が速くなる。書いた時は独立性を優先して見送ったが、今は `TestMain` で 1 つのコンテナを使い回している(`internal/repository/main_test.go`)。
  - 出どころ: 作業の記録
  - 分類: 試験

- **api 側でも mysql への接続再試行を持つ案** — compose 外(本番など)でも堅くなる。
  - 出どころ: 作業の記録
  - 分類: 運用

- **Dockerfile を cmd/ 配下ごとの target にする案** — 第2段階で送信処理や Mailpit を足すとき、ARG で main を切り替える。第2段階は target を分けず、1 つのイメージに api と sender の 2 つを入れる形で済んだ(`Dockerfile`)。
  - 出どころ: 作業の記録
  - 分類: 開発体験

- **compose の起動待ちを `docker compose up --wait --build` で行う案** — CI で healthy を待って戻れる。
  - 出どころ: 作業の記録
  - 分類: 試験

- **疎通確認スクリプトを scripts/ に置き make 化する案** — 「動かし方」を README で説明しやすくなる。
  - 出どころ: 作業の記録
  - 分類: 開発体験

- **Problem に request_id を返す案(トレース用)** — 仕様に無いため足していない。
  - 出どころ: 作業の記録
  - 分類: 運用

- **http.Server の ReadTimeout / WriteTimeout / IdleTimeout の設定案** — 書いた時は ReadHeaderTimeout のみ設定していたが、今は 3 つとも設定している(`cmd/api/main.go`)。
  - 出どころ: 作業の記録
  - 分類: 性能

- **operationId の命名規約(動詞+名詞の camelCase)を docs に1行書く案** — 後の handler 名や codegen と揃えやすくなる。
  - 出どころ: 作業の記録
  - 分類: 開発体験

- **OpenAPI の lint を CI に入れる場合、redocly.yaml で例外を定める案** — info-license・no-server-example.com・healthz の 4xx を例外にする。
  - 出どころ: 作業の記録
  - 分類: 試験

- **通知の送信の結果をデータベースに書けなかった時に、記録だけをやり直す案** — 今は、この書き込みに失敗すると、通知は「送信中」のまま残り、10 分以上たつと「失敗」になって再送されない(仕様書の決めどおり)。再送の予約を書けなかった通知は届かないままになり、送れた事を書けなかった通知は「失敗」と記録される。やり直すなら、同じ通知を二重に送らないよう、確保した時と試行回数が同じ「送信中」の行にだけ書く。
  - 出どころ: 作業の記録
  - 分類: 運用
