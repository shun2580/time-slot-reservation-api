# 多段ビルド。builder は Go 1.27.5 に固定、実行側は軽い非 root の alpine。
FROM golang:1.27.5-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder

ENV GOTOOLCHAIN=local \
    CGO_ENABLED=0

WORKDIR /src

# 依存の取得を先に行い、ソースの変更でキャッシュが無効にならぬようにする。
COPY go.mod go.sum* ./
RUN go mod download

COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/api ./cmd/api
RUN go build -trimpath -ldflags="-s -w" -o /out/sender ./cmd/sender

FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e

# 非 root で動かす。tzdata は main が time/tzdata を取り込むので入れない。
RUN addgroup -S -g 10001 app && adduser -S -u 10001 -G app app

COPY --from=builder /out/api /usr/local/bin/api
COPY --from=builder /out/sender /usr/local/bin/sender

USER app
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/api"]
