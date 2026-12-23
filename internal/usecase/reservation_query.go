package usecase

import (
	"context"
	"time"

	"github.com/shun2580/time-slot-reservation-api/internal/entity"
)

// SlotReservation は、枠の予約一覧(管理者)の 1 件。利用者は Keycloak の利用者 ID(sub)で示す。
type SlotReservation struct {
	PublicID  string
	UserSub   string
	Status    entity.ReservationStatus
	CreatedAt time.Time
}

// ReservationStore は、予約を読むだけの保存先。トランザクションを開かず、どの行もロックしない
// (読みは何も書かず、予約の操作の判断にも使わない)。repository.ReservationReader が満たす。
// 誰に何を見せるかは usecase が決めて引数に落とす(repository は利用者・管理者を知らない)。
type ReservationStore interface {
	// FindView は public_id の予約を枠の要約つきで返す。ownerUserID が非 nil なら、その利用者の予約だけを見る。無ければ ok=false。
	FindView(ctx context.Context, publicID string, ownerUserID *int64) (v ReservationView, ok bool, err error)
	// ListByUser は userID の予約(全状態)を、枠の開始日時の降順、同じ日時なら予約の id の昇順で返す。
	ListByUser(ctx context.Context, userID int64, limit, offset int) ([]ReservationView, error)
	// SlotID は枠の public_id から id を返す。無ければ ok=false。
	SlotID(ctx context.Context, slotPublicID string) (id int64, ok bool, err error)
	// ListBySlot は枠の予約(全状態)を、作成日時の昇順、同じ日時なら予約の id の昇順で返す。
	ListBySlot(ctx context.Context, slotID int64, limit, offset int) ([]SlotReservation, error)
}

// PageInput は一覧の件数と開始位置。nil は「指定なし」(既定 20・0)。
type PageInput struct {
	Limit, Offset *int
}

// ReservationPage は自分の予約一覧の結果。Limit・Offset は実効値。
type ReservationPage struct {
	Items         []ReservationView
	Limit, Offset int
}

// SlotReservationPage は枠の予約一覧の結果。Limit・Offset は実効値。
type SlotReservationPage struct {
	Items         []SlotReservation
	Limit, Offset int
}

// ReservationQueryService は予約の読み 3 本の業務規則(認可と件数の範囲)を持つ。
type ReservationQueryService struct {
	store ReservationStore
}

// NewReservationQueryService は ReservationQueryService を作る。
func NewReservationQueryService(store ReservationStore) *ReservationQueryService {
	return &ReservationQueryService{store: store}
}

func resolvePage(in PageInput) (limit, offset int, err error) {
	limit, offset = defaultLimit, 0
	var errs []FieldError
	if in.Limit != nil {
		limit = *in.Limit
		if limit < 1 || limit > maxLimit {
			errs = append(errs, FieldError{"limit", "1〜100で指定してください"})
		}
	}
	if in.Offset != nil {
		offset = *in.Offset
		if offset < 0 {
			errs = append(errs, FieldError{"offset", "0以上で指定してください"})
		}
	}
	return limit, offset, toError(errs)
}

// ListMine は、利用者の自分の予約一覧を返す。管理者は 403(DB を引く前)。
func (s *ReservationQueryService) ListMine(ctx context.Context, actor Actor, in PageInput) (ReservationPage, error) {
	if actor.IsAdmin {
		return ReservationPage{}, ErrForbidden
	}
	limit, offset, err := resolvePage(in)
	if err != nil {
		return ReservationPage{}, err
	}
	items, err := s.store.ListByUser(ctx, actor.UserID, limit, offset)
	if err != nil {
		return ReservationPage{}, err
	}
	return ReservationPage{Items: items, Limit: limit, Offset: offset}, nil
}

// Get は予約の詳細を返す。利用者には自分の予約だけを見せ、他人の予約は無い予約と同じ 404 にする。管理者はどの予約も見られる。
func (s *ReservationQueryService) Get(ctx context.Context, actor Actor, reservationPublicID string) (ReservationView, error) {
	var owner *int64
	if !actor.IsAdmin {
		owner = &actor.UserID
	}
	v, ok, err := s.store.FindView(ctx, reservationPublicID, owner)
	if err != nil {
		return ReservationView{}, err
	}
	if !ok {
		return ReservationView{}, ErrNotFound
	}
	return v, nil
}

// ListForSlot は枠の予約一覧を返す(管理者)。利用者は 403(DB を引く前)、無い枠は 404。
func (s *ReservationQueryService) ListForSlot(ctx context.Context, actor Actor, slotPublicID string, in PageInput) (SlotReservationPage, error) {
	if err := RequireAdmin(actor); err != nil {
		return SlotReservationPage{}, err
	}
	limit, offset, err := resolvePage(in)
	if err != nil {
		return SlotReservationPage{}, err
	}
	slotID, ok, err := s.store.SlotID(ctx, slotPublicID)
	if err != nil {
		return SlotReservationPage{}, err
	}
	if !ok {
		return SlotReservationPage{}, ErrNotFound
	}
	items, err := s.store.ListBySlot(ctx, slotID, limit, offset)
	if err != nil {
		return SlotReservationPage{}, err
	}
	return SlotReservationPage{Items: items, Limit: limit, Offset: offset}, nil
}
