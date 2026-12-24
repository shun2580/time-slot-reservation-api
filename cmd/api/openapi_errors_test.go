package main

import (
	"os"
	"strings"
	"testing"
)

// openapi.yaml の 500・503 の宣言を、code が返し得るものに合わせる。
// 認証を通る操作は、利用者の用意と DB の読み書きで 500、ロックの待ちと JWKS の取得の失敗で 503 になりうる。
// /healthz は認証も DB も通らないので、どちらも宣言しない。
func TestOpenAPI_declares500And503(t *testing.T) {
	b, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("openapi.yaml を読めない: %v", err)
	}
	blocks := map[string]*strings.Builder{}
	inPaths, path, key := false, "", ""
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "paths:") {
			inPaths = true
			continue
		}
		if inPaths && line != "" && line[0] != ' ' && line[0] != '#' {
			break
		}
		if !inPaths {
			continue
		}
		if m := reOpenAPIPath.FindStringSubmatch(line); m != nil {
			path, key = m[1], ""
		} else if m := reOpenAPIMethod.FindStringSubmatch(line); m != nil && path != "" {
			key = strings.ToUpper(m[1]) + " " + path
			blocks[key] = &strings.Builder{}
		} else if key != "" {
			blocks[key].WriteString(line + "\n")
		}
	}
	if len(blocks) != len(openAPIOperations(t)) || len(blocks) != 13 {
		t.Fatalf("読んだ操作が %d 本。13 本のはず", len(blocks))
	}

	const (
		ref500 = "        \"500\":\n          $ref: \"#/components/responses/InternalServerError\"\n"
		ref503 = "        \"503\":\n          $ref: \"#/components/responses/ServiceUnavailable\"\n"
	)
	for op, blk := range blocks {
		body := blk.String()
		want := op != "GET /healthz"
		if got := strings.Contains(body, ref500); got != want {
			t.Errorf("%s: 500 の宣言 = %v, want %v", op, got, want)
		}
		if got := strings.Contains(body, ref503); got != want {
			t.Errorf("%s: 503 の宣言 = %v, want %v", op, got, want)
		}
	}
}
