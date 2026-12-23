package handler

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// ReservationQueryUsecase は予約の読みの業務処理。*usecase.ReservationQueryService が満たす(試験では偽物を差す)。
type ReservationQueryUsecase interface {
	ListMine(ctx context.Context, actor usecase.Actor, in usecase.PageInput) (usecase.ReservationPage, error)
	Get(ctx context.Context, actor usecase.Actor, reservationPublicID string) (usecase.ReservationView, error)
	ListForSlot(ctx context.Context, actor usecase.Actor, slotPublicID string, in usecase.PageInput) (usecase.SlotReservationPage, error)
}

// ReservationQueryHandler は予約の読みの入口。入出力の変換だけを行い、業務規則は持たない。
type ReservationQueryHandler struct {
	uc ReservationQueryUsecase
}

func NewReservationQueryHandler(uc ReservationQueryUsecase) *ReservationQueryHandler {
	return &ReservationQueryHandler{uc: uc}
}

// RegisterReservationQueryRoutes は、予約の読み 3 本を Protected で登録する。
func RegisterReservationQueryRoutes(r *Router, h *ReservationQueryHandler) {
	r.Protected("GET /reservations", http.HandlerFunc(h.ListMine))
	r.Protected("GET /reservations/{id}", http.HandlerFunc(h.Get))
	r.Protected("GET /slots/{id}/reservations", http.HandlerFunc(h.ListForSlot))
}

// ---- DTO(api/openapi.yaml の ReservationList・AdminReservation・AdminReservationList に一致) ----

type reservationListResponse struct {
	Items  []reservationResponse `json:"items"`
	Limit  int                   `json:"limit"`
	Offset int                   `json:"offset"`
}

type adminReservationResponse struct {
	ID        string    `json:"id"`
	UserID    string    `json:"userId"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
}

type adminReservationListResponse struct {
	Items  []adminReservationResponse `json:"items"`
	Limit  int                        `json:"limit"`
	Offset int                        `json:"offset"`
}

// parsePageQuery はクエリの limit・offset の形(整数)だけを確かめる。範囲は usecase。
func parsePageQuery(r *http.Request) (usecase.PageInput, []FieldError) {
	q := r.URL.Query()
	var errs []FieldError
	parseInt := func(name string) *int {
		v := q.Get(name)
		if v == "" {
			return nil
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			errs = append(errs, FieldError{Field: name, Message: "整数で指定してください"})
			return nil
		}
		return &n
	}
	in := usecase.PageInput{Limit: parseInt("limit"), Offset: parseInt("offset")}
	return in, errs
}

// ListMine は GET /reservations。管理者は 403(クエリを読む前)。
func (h *ReservationQueryHandler) ListMine(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFrom(w, r)
	if !ok {
		return
	}
	if actor.IsAdmin { // 403 は 400 より先(R11)
		writeError(w, r, usecase.ErrForbidden)
		return
	}
	in, errs := parsePageQuery(r)
	if errs != nil {
		WriteValidationProblem(w, r, errs)
		return
	}
	page, err := h.uc.ListMine(r.Context(), actor, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]reservationResponse, len(page.Items)) // 0件でも [] を返す(null にしない)
	for i, v := range page.Items {
		items[i] = toReservationResponse(v)
	}
	writeJSON(w, http.StatusOK, reservationListResponse{Items: items, Limit: page.Limit, Offset: page.Offset})
}

// Get は GET /reservations/{id}。{id} が UUID でなければ 404。
func (h *ReservationQueryHandler) Get(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFrom(w, r)
	if !ok {
		return
	}
	id, ok := entity.ParsePublicID(r.PathValue("id"))
	if !ok {
		NotFound(w, r)
		return
	}
	v, err := h.uc.Get(r.Context(), actor, id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toReservationResponse(v))
}

// ListForSlot は GET /slots/{id}/reservations(管理者)。利用者は 403(クエリと ID を読む前)。
func (h *ReservationQueryHandler) ListForSlot(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFrom(w, r)
	if !ok {
		return
	}
	if err := usecase.RequireAdmin(actor); err != nil {
		writeError(w, r, err)
		return
	}
	in, errs := parsePageQuery(r)
	if errs != nil {
		WriteValidationProblem(w, r, errs)
		return
	}
	id, ok := slotID(w, r)
	if !ok {
		return
	}
	page, err := h.uc.ListForSlot(r.Context(), actor, id, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]adminReservationResponse, len(page.Items))
	for i, it := range page.Items {
		items[i] = adminReservationResponse{ID: it.PublicID, UserID: it.UserSub, Status: string(it.Status), CreatedAt: it.CreatedAt.In(entity.JST)}
	}
	writeJSON(w, http.StatusOK, adminReservationListResponse{Items: items, Limit: page.Limit, Offset: page.Offset})
}
