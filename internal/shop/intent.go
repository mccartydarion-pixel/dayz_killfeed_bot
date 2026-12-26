package shop

import (
	"context"
	"errors"

	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Purchase intents (Phase 2.2, docs/SHOP.md "Purchase intents"): the buyer's open website order,
// kept by the bot. The website confirms an order by opening an intent and sends the purchase with
// the key the intent carries; confirmations that arrive together are the same intent, so the same
// key, so one order. The purchase itself, its checks and its transaction are unchanged.

// ErrIntentsUnavailable: the store does not keep intents (never the case with the real repository).
var ErrIntentsUnavailable = errors.New("purchase intents are unavailable")

// intentStore is the persistence intents need; *repository.ShopRepository implements it.
type intentStore interface {
	OpenIntent(ctx context.Context, p repository.OpenIntentParams) (*repository.OpenIntentResult, error)
	IntentView(ctx context.Context, s repository.ShopIntentScope) (int64, *repository.ShopIntent, error)
	GetIntent(ctx context.Context, org, inst, userID, id int64) (*repository.ShopIntent, int64, error)
	IntentByKey(ctx context.Context, org, inst, userID int64, key string) (*repository.ShopIntent, error)
	BeginIntentSend(ctx context.Context, id, inst, userID, playerID, serverID int64) (bool, error)
	FinishIntentSend(ctx context.Context, id int64) error
	CancelIntent(ctx context.Context, org, inst, userID, id int64, key string) (*repository.ShopIntent, bool, int64, error)
	SweepIntents(ctx context.Context) (int64, error)
}

func (s *Service) intents() (intentStore, error) {
	if store, ok := s.store.(intentStore); ok {
		return store, nil
	}
	return nil, ErrIntentsUnavailable
}

// IntentDraft is the order a buyer confirmed, and the generation their page showed.
type IntentDraft struct {
	ProductID           int64
	Quantity            int
	Delivery            *DeliveryInput
	ConfirmedGeneration int64
}

// OpenIntent opens the acting user's intent for a confirmed order, or answers with the one that
// stands (repository.ShopRepository.OpenIntent). It refuses what Purchase would refuse before it
// looks at the product's stock or the buyer's balance - an invalid quantity or position, a
// suspended installation, no game server, no verified link, an unknown or disabled product - and
// charges nothing: the purchase decides again, in full, when the intent is sent.
func (s *Service) OpenIntent(ctx context.Context, scope repository.EconomyScope, userID int64, discordUserID string, d IntentDraft) (*repository.OpenIntentResult, error) {
	store, err := s.intents()
	if err != nil {
		return nil, err
	}
	if d.Quantity < 1 || d.Quantity > MaxQuantity {
		return nil, ErrInvalidQuantity
	}
	if d.ProductID <= 0 {
		return nil, repository.ErrShopProductNotFound
	}
	if d.ConfirmedGeneration < 0 {
		return nil, ErrInvalidGeneration
	}
	if scope.Status == "SUSPENDED" {
		return nil, economy.ErrSuspended
	}
	if scope.ServerID == 0 {
		return nil, economy.ErrNoServer
	}
	coords, err := d.Delivery.coordinates()
	if err != nil {
		return nil, err
	}
	acct, err := s.identity.Me(ctx, scope, discordUserID)
	if err != nil {
		return nil, err
	}
	// A plain read: no lock, so a confirmation never waits behind a purchase of the product.
	if _, err := s.store.GetProduct(ctx, scope.OrganizationID, scope.InstallationID, d.ProductID, false); err != nil {
		return nil, err
	}
	return store.OpenIntent(ctx, repository.OpenIntentParams{
		ShopIntentScope: repository.ShopIntentScope{OrganizationID: scope.OrganizationID, InstallationID: scope.InstallationID, UserID: userID, ProductID: d.ProductID},
		ServerID:        scope.ServerID, PlayerID: acct.AccountID, Quantity: d.Quantity, Delivery: coords, ConfirmedGeneration: d.ConfirmedGeneration})
}

// ErrInvalidGeneration: confirmedGeneration is missing or negative.
var ErrInvalidGeneration = errors.New("confirmedGeneration must be a whole number, 0 or more")

// IntentView is the acting user's newest generation for a product and their open intent, if any.
func (s *Service) IntentView(ctx context.Context, scope repository.EconomyScope, userID, productID int64) (int64, *repository.ShopIntent, error) {
	store, err := s.intents()
	if err != nil {
		return 0, nil, err
	}
	return store.IntentView(ctx, repository.ShopIntentScope{OrganizationID: scope.OrganizationID, InstallationID: scope.InstallationID, UserID: userID, ProductID: productID})
}

// Intent reads one of the acting user's own intents (nil: none such) and its scope's generation.
func (s *Service) Intent(ctx context.Context, scope repository.EconomyScope, userID, id int64) (*repository.ShopIntent, int64, error) {
	store, err := s.intents()
	if err != nil {
		return nil, 0, err
	}
	return store.GetIntent(ctx, scope.OrganizationID, scope.InstallationID, userID, id)
}

// IntentPurchase is the order of a settled intent, as its buyer may see it (nil: none).
func (s *Service) IntentPurchase(ctx context.Context, scope repository.EconomyScope, i *repository.ShopIntent) (*repository.ShopPurchase, error) {
	if i == nil || i.PurchaseID == 0 {
		return nil, nil
	}
	p, err := s.store.GetPurchase(ctx, scope.OrganizationID, scope.InstallationID, i.PurchaseID, i.PlayerID)
	if errors.Is(err, repository.ErrShopPurchaseNotFound) {
		return nil, nil
	}
	return p, err
}

// IntentForKey is the acting user's intent whose order carries key (nil: none - the key is a
// plain idempotency key of a client that does not use intents).
func (s *Service) IntentForKey(ctx context.Context, scope repository.EconomyScope, userID int64, key string) (*repository.ShopIntent, error) {
	store, err := s.intents()
	if err != nil {
		return nil, nil // a store without intents: every key is a plain key
	}
	return store.IntentByKey(ctx, scope.OrganizationID, scope.InstallationID, userID, key)
}

// BeginIntentSend records a send of the intent, if it is still open for the acting user as the
// player and on the game server it was confirmed with. false: nothing may be sent for it.
func (s *Service) BeginIntentSend(ctx context.Context, scope repository.EconomyScope, userID int64, discordUserID string, i *repository.ShopIntent) (bool, error) {
	store, err := s.intents()
	if err != nil {
		return false, err
	}
	acct, err := s.identity.Me(ctx, scope, discordUserID)
	if err != nil {
		return false, err
	}
	return store.BeginIntentSend(ctx, i.ID, scope.InstallationID, userID, acct.AccountID, scope.ServerID)
}

// FinishIntentSend records that a send of the intent was refused without writing anything.
func (s *Service) FinishIntentSend(ctx context.Context, intentID int64) error {
	store, err := s.intents()
	if err != nil {
		return err
	}
	return store.FinishIntentSend(ctx, intentID)
}

// CancelIntent discards the acting user's intent if it is open and was never sent; anything else
// is returned as it stands (nil: no intent of theirs has this id and key).
func (s *Service) CancelIntent(ctx context.Context, scope repository.EconomyScope, userID, id int64, key string) (*repository.ShopIntent, bool, int64, error) {
	store, err := s.intents()
	if err != nil {
		return nil, false, 0, err
	}
	return store.CancelIntent(ctx, scope.OrganizationID, scope.InstallationID, userID, id, key)
}

// SweepIntents runs one bounded cleanup pass (repository.ShopRepository.SweepIntents).
func (s *Service) SweepIntents(ctx context.Context) (int64, error) {
	store, err := s.intents()
	if err != nil {
		return 0, err
	}
	return store.SweepIntents(ctx)
}
