package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
)

// flowCall は、要求を 1 本送り、応答を返す。token が空なら Authorization を付けない。body が空なら本文は空。応答が届かなければ試験を止める。
func flowCall(t *testing.T, method, url, token, body string) apiResponse {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: 応答が届かない: %v", method, url, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("%s %s: 本文を読めない: %v", method, url, err)
	}
	r := apiResponse{status: res.StatusCode, contentType: res.Header.Get("Content-Type")}
	_ = json.Unmarshal(b, &r.body) // 204 は本文が無い。要る項目は wantResponse が確かめる
	return r
}

// wantResponse は、status と、本文の項目のうち want に挙げた物を確かめる。違えば、呼んだ行で試験を止める。
func wantResponse(t *testing.T, step string, r apiResponse, status int, want map[string]any) {
	t.Helper()
	if r.status != status {
		t.Fatalf("%s: status=%d body=%v, want %d", step, r.status, r.body, status)
	}
	for name, value := range want {
		if r.body[name] != value {
			t.Fatalf("%s: %s=%v, want %v (body=%v)", step, name, r.body[name], value, r.body)
		}
	}
}

// responseID は、応答の本文の id を返す。無ければ試験を止める。
func responseID(t *testing.T, step string, r apiResponse) string {
	t.Helper()
	id, _ := r.body["id"].(string)
	if id == "" {
		t.Fatalf("%s: 本文に id が無い: %v", step, r.body)
	}
	return id
}

// flowSlotBody は、今から 240 時間後に始まる定員 capacity の枠の、作成の本文を返す。予約の締切は開始の 1 時間前。
func flowSlotBody(capacity int) string {
	start := time.Now().In(entity.JST).Add(240 * time.Hour).Truncate(time.Second)
	return fmt.Sprintf(`{"title":"it-flow-slot","capacity":%d,"startAt":%q,"endAt":%q,"reservationDeadlineAt":%q}`,
		capacity, start.Format(time.RFC3339), start.Add(time.Hour).Format(time.RFC3339), start.Add(-time.Hour).Format(time.RFC3339))
}

// flowRows は、枠・予約・履歴・通知待ちの全行を、1 行 1 件の文字列にする。呼びの前後で比べて、何も書かれていない事を見る。
func flowRows(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out strings.Builder
	for _, query := range []string{
		`SELECT * FROM slots ORDER BY id`,
		`SELECT * FROM reservations ORDER BY id`,
		`SELECT * FROM reservation_histories ORDER BY id`,
		`SELECT * FROM notification_outbox ORDER BY id`,
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		values := make([]sql.RawBytes, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		for rows.Next() {
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "%s: %q\n", query, values)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	return out.String()
}

// 管理者が枠を作って公開し、利用者が予約して取り消すまでを、製品の run() をそのまま動かして HTTP で 1 本に通す。
// 各段の応答と、段の後の枠の状態と残席、予約の状態を確かめる。
func TestMainFlowIntegration(t *testing.T) {
	e := newAPIEnv(t) // Docker が使えぬときは t.Fatal(Skip しない)
	base := startRun(t, e, &lockedBuffer{})
	admin, user := e.adminToken(t), e.token(t, "it-flow-user")

	// 作成: 下書きで、残席は定員のまま。利用者には見えない。
	made := flowCall(t, http.MethodPost, base+"/slots", admin, flowSlotBody(2))
	wantResponse(t, "作成", made, http.StatusCreated, map[string]any{"status": "draft", "capacity": 2.0, "remaining": 2.0})
	slotID := responseID(t, "作成", made)
	slotURL := base + "/slots/" + slotID
	wantResponse(t, "公開前の利用者の読み", flowCall(t, http.MethodGet, slotURL, user, ""), http.StatusNotFound, nil)

	// 公開: 利用者に見えるようになる。
	wantResponse(t, "公開", flowCall(t, http.MethodPost, slotURL+"/publish", admin, ""), http.StatusNoContent, nil)
	wantResponse(t, "公開の後の枠", flowCall(t, http.MethodGet, slotURL, user, ""), http.StatusOK,
		map[string]any{"status": "published", "remaining": 2.0})

	// 予約: 残席が 1 つ減る。
	reserved := flowCall(t, http.MethodPost, slotURL+"/reservations", user, "")
	wantResponse(t, "予約", reserved, http.StatusCreated, map[string]any{"status": "active"})
	if slot, _ := reserved.body["slot"].(map[string]any); slot["id"] != slotID {
		t.Fatalf("予約: slot.id=%v, want %s", slot["id"], slotID)
	}
	reservationURL := base + "/reservations/" + responseID(t, "予約", reserved)
	wantResponse(t, "予約の後の予約", flowCall(t, http.MethodGet, reservationURL, user, ""), http.StatusOK,
		map[string]any{"status": "active"})
	wantResponse(t, "予約の後の枠", flowCall(t, http.MethodGet, slotURL, user, ""), http.StatusOK,
		map[string]any{"status": "published", "remaining": 1.0})

	// 取消: 予約は本人取消になり、残席が戻る。
	wantResponse(t, "取消", flowCall(t, http.MethodPost, reservationURL+"/cancel", user, ""), http.StatusNoContent, nil)
	wantResponse(t, "取消の後の予約", flowCall(t, http.MethodGet, reservationURL, user, ""), http.StatusOK,
		map[string]any{"status": "cancelled_by_user"})
	wantResponse(t, "取消の後の枠", flowCall(t, http.MethodGet, slotURL, user, ""), http.StatusOK,
		map[string]any{"status": "published", "remaining": 2.0})
}

// 断られる 6 つの場面を、流れと同じく製品の run() を動かして HTTP で確かめる。token はテストの中で作った鍵で署名し、
// 製品の本物の検めに通す。各場面は自分の枠を作り、断りの番号と種類と、断った呼びの前後で残席と予約が変わらない事を見る。
func TestMainFlowRefusalsIntegration(t *testing.T) {
	e := newAPIEnv(t) // Docker が使えぬときは t.Fatal(Skip しない)
	base := startRun(t, e, &lockedBuffer{})
	admin := e.adminToken(t)
	owner, other := e.token(t, "it-flow-owner"), e.token(t, "it-flow-other")

	// openSlot は、定員 capacity の公開中の枠を 1 つ作り、その URL を返す。
	openSlot := func(t *testing.T, capacity int) string {
		t.Helper()
		made := flowCall(t, http.MethodPost, base+"/slots", admin, flowSlotBody(capacity))
		wantResponse(t, "作成", made, http.StatusCreated, nil)
		slotURL := base + "/slots/" + responseID(t, "作成", made)
		wantResponse(t, "公開", flowCall(t, http.MethodPost, slotURL+"/publish", admin, ""), http.StatusNoContent, nil)
		return slotURL
	}
	// reserve は、token の利用者で枠を予約し、予約の URL を返す。
	reserve := func(t *testing.T, slotURL, token string) string {
		t.Helper()
		made := flowCall(t, http.MethodPost, slotURL+"/reservations", token, "")
		wantResponse(t, "予約", made, http.StatusCreated, nil)
		return base + "/reservations/" + responseID(t, "予約", made)
	}
	// refused は、要求が status と problemType の Problem Details で断られ、呼びの前後で DB の行が同じ事を確かめる。
	// 違っても止めず、続く残席と予約の確かめも行う。
	refused := func(t *testing.T, method, url, token, body string, status int, problemType string) {
		t.Helper()
		before := flowRows(t, e.db)
		r := flowCall(t, method, url, token, body)
		if r.status != status || r.contentType != "application/problem+json" || r.body["type"] != problemType {
			t.Errorf("断り: status=%d Content-Type=%q body=%v, want %d %s", r.status, r.contentType, r.body, status, problemType)
		}
		if after := flowRows(t, e.db); after != before {
			t.Errorf("断った呼びの前後で DB の行が変わった\n前:\n%s後:\n%s", before, after)
		}
	}
	wantRemaining := func(t *testing.T, slotURL string, remaining float64) {
		t.Helper()
		wantResponse(t, "断りの後の枠", flowCall(t, http.MethodGet, slotURL, owner, ""), http.StatusOK,
			map[string]any{"status": "published", "remaining": remaining})
	}
	wantActive := func(t *testing.T, reservationURL string) {
		t.Helper()
		wantResponse(t, "断りの後の予約", flowCall(t, http.MethodGet, reservationURL, owner, ""), http.StatusOK,
			map[string]any{"status": "active"})
	}

	t.Run("reserve_without_token", func(t *testing.T) {
		slotURL := openSlot(t, 2)
		refused(t, http.MethodPost, slotURL+"/reservations", "", "", http.StatusUnauthorized, "about:blank")
		wantRemaining(t, slotURL, 2)
	})

	t.Run("create_slot_as_user", func(t *testing.T) {
		refused(t, http.MethodPost, base+"/slots", owner, flowSlotBody(2), http.StatusForbidden, "about:blank")
	})

	// 残席がある枠での 2 度目なので、定員超過ではなく重複の種類で断られる。
	t.Run("reserve_twice", func(t *testing.T) {
		slotURL := openSlot(t, 2)
		reservationURL := reserve(t, slotURL, owner)
		refused(t, http.MethodPost, slotURL+"/reservations", owner, "", http.StatusConflict, "/problems/already-reserved")
		wantRemaining(t, slotURL, 1)
		wantActive(t, reservationURL)
	})

	// 予約を持たない別の利用者なので、重複ではなく定員超過の種類で断られる。
	t.Run("reserve_full_slot", func(t *testing.T) {
		slotURL := openSlot(t, 1)
		reservationURL := reserve(t, slotURL, owner)
		refused(t, http.MethodPost, slotURL+"/reservations", other, "", http.StatusConflict, "/problems/capacity-exceeded")
		wantRemaining(t, slotURL, 0)
		wantActive(t, reservationURL)
	})

	t.Run("read_reservation_of_another_user", func(t *testing.T) {
		slotURL := openSlot(t, 2)
		reservationURL := reserve(t, slotURL, owner)
		refused(t, http.MethodGet, reservationURL, other, "", http.StatusNotFound, "about:blank")
		wantRemaining(t, slotURL, 1)
		wantActive(t, reservationURL)
	})

	t.Run("cancel_reservation_of_another_user", func(t *testing.T) {
		slotURL := openSlot(t, 2)
		reservationURL := reserve(t, slotURL, owner)
		refused(t, http.MethodPost, reservationURL+"/cancel", other, "", http.StatusNotFound, "about:blank")
		wantRemaining(t, slotURL, 1)
		wantActive(t, reservationURL)
	})
}
