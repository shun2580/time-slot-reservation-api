package handler

import (
	"context"
	"net/http"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
	"github.com/shun2580/time-slot-reservation-api/internal/usecase"
)

// ReservationUsecase は ReservationHandler が使う業務処理。*usecase.ReservationService が満たす(試験では偽物を差す)。
type ReservationUsecase interface {
	Reserve(ctx context.Context, actor usecase.Actor, slotPublicID string) (usecase.ReservationView, error)
	Cancel(ctx context.Context, actor usecase.Actor, reservationPublicID string) error
}

// ReservationHandler は予約の入口。入出力の変換だけを行い、業務規則は持たない。
type ReservationHandler struct {
	uc ReservationUsecase
}

func NewReservationHandler(uc ReservationUsecase) *ReservationHandler {
	return &ReservationHandler{uc: uc}
}

// RegisterReservationRoutes は、実装済みの予約の入口を Protected で登録する。
func RegisterReservationRoutes(r *Router, h *ReservationHandler) {
	r.Protected("POST /slots/{id}/reservations", http.HandlerFunc(h.Create))
	r.Protected("POST /reservations/{id}/cancel", http.HandlerFunc(h.Cancel))
}

// ---- DTO(api/openapi.yaml の Reservation・SlotSummary に一致) ----

type slotSummaryResponse struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	StartAt time.Time `json:"startAt"`
	EndAt   time.Time `json:"endAt"`
}

type reservationResponse struct {
	ID        string              `json:"id"`
	Slot      slotSummaryResponse `json:"slot"`
	Status    string              `json:"status"`
	CreatedAt time.Time           `json:"createdAt"`
}

func toReservationResponse(v usecase.ReservationView) reservationResponse {
	return reservationResponse{
		ID:        v.Reservation.PublicID,
		Slot:      slotSummaryResponse{ID: v.Slot.PublicID, Title: v.Slot.Title, StartAt: v.Slot.StartAt.In(entity.JST), EndAt: v.Slot.EndAt.In(entity.JST)},
		Status:    string(v.Reservation.Status),
		CreatedAt: v.Reservation.CreatedAt.In(entity.JST),
	}
}

// Create は POST /slots/{id}/reservations。管理者は 403(DB を引く前)、{id} が UUID でなければ 404。
// 本人取消済みの枠への予約も、新規と同じ 201 を返す。
func (h *ReservationHandler) Create(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFrom(w, r)
	if !ok {
		return
	}
	if actor.IsAdmin { // 管理者は予約しない。403 は 404 より先(R11)
		writeError(w, r, usecase.ErrForbidden)
		return
	}
	id, ok := slotID(w, r)
	if !ok {
		return
	}
	out, err := h.uc.Reserve(r.Context(), actor, id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Location", "/reservations/"+out.Reservation.PublicID)
	writeJSON(w, http.StatusCreated, toReservationResponse(out))
}

// Cancel は POST /reservations/{id}/cancel の利用者の側(本人取消)。成功は 204 で本文なし。
// 管理者は 403(代理取消は第2段階。DB を引く前)、{id} が UUID でなければ 404。
func (h *ReservationHandler) Cancel(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFrom(w, r)
	if !ok {
		return
	}
	if actor.IsAdmin {
		writeError(w, r, usecase.ErrForbidden)
		return
	}
	id, ok := entity.ParsePublicID(r.PathValue("id"))
	if !ok {
		NotFound(w, r)
		return
	}
	if err := h.uc.Cancel(r.Context(), actor, id); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
