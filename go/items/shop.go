package items

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"
	"strings"
	"time"

	"block-server/errors"
	"block-server/notify"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
)

//go:embed gamedata/shop.json
var shopdata []byte

// Shop configuration loaded from gamedata/shop.json
type ShopConfig struct {
	ExchangeRates      ExchangeRates                `json:"exchange_rates"`
	LootboxTiers       map[string]LootboxTierDef    `json:"lootbox_tiers"`
	ShopItems          []ShopItem                   `json:"shop_items"`
	RotationConfig     RotationConfig               `json:"rotation_config"`
	IAPProducts        []IAPProduct                 `json:"iap_products"`
	ItemPools          map[string][]PoolItem        `json:"item_pools"`
	DuplicateFallbacks map[string]DuplicateFallback `json:"duplicate_fallbacks"`
}

type DuplicateFallback struct {
	Currency string `json:"currency"`
	Amount   int    `json:"amount"`
}

type PoolItem struct {
	Type string `json:"type"` // "background", "piece_style", "pet", "class"
	ID   uint32 `json:"id"`
}

type ExchangeRates struct {
	GoldPerGem   int `json:"gold_per_gem"`
	TreatsPerGem int `json:"treats_per_gem"`
}

type LootboxTierDef struct {
	PriceGems int       `json:"price_gems"`
	DropTable DropTable `json:"drop_table"`
}

type DropTable struct {
	Gold      DropRange `json:"gold"`
	Gems      DropRange `json:"gems"`
	Treats    DropRange `json:"treats"`
	ItemPools []PoolRef `json:"item_pools"`
}

// PoolRef defines a named item pool with an independent drop chance (0.0–1.0).
type PoolRef struct {
	Pool   string  `json:"pool"`
	Chance float64 `json:"chance"`
}

type DropRange struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

type ShopItem struct {
	ID           string `json:"id"`
	Type         string `json:"type"`
	ItemID       uint32 `json:"item_id,omitempty"`
	Tier         string `json:"tier,omitempty"`
	Pool         string `json:"pool,omitempty"`
	Price        Price  `json:"price"`
	RotationSlot *int   `json:"rotation_slot"`
}

type Price struct {
	Gold int `json:"gold,omitempty"`
	Gems int `json:"gems,omitempty"`
}

type RotationConfig struct {
	Slots                int    `json:"slots"`
	RefreshIntervalHours int    `json:"refresh_interval_hours"`
	EpochStart           string `json:"epoch_start"`
}

type IAPProduct struct {
	ProductID     string   `json:"product_id"`
	Gems          int      `json:"gems"` // Base gems (legacy/simple support)
	USDCents      int      `json:"usd_cents"`
	RevokeGemDebt int      `json:"revoke_gem_debt"` // Penalty applied if bundle is refunded
	Rewards       []Reward `json:"rewards,omitempty"`
	IsEnabled     *bool    `json:"is_enabled,omitempty"`
	// Offers like the starter pack land better once the player has felt the game; this only hides the listing, so a
	// purchase Apple already charged for still validates and grants.
	MinPlayerLevel int `json:"min_player_level,omitempty"`
}

func (p *IAPProduct) Active() bool {
	if p.IsEnabled == nil {
		return true
	}
	return *p.IsEnabled
}

// ValidateIAPPayload is the client request for IAP receipt validation.
type ValidateIAPPayload struct {
	ProductID             string `json:"product_id"`
	JwsRepresentation     string `json:"jws"`
	TransactionId         string `json:"transaction_id"`
	OriginalTransactionId string `json:"original_transaction_id"`
}

var shopConfig *ShopConfig

func LoadShopData() error {
	// Shop rewards reference items, so validation needs game data; LoadGameData is once-only.
	if err := LoadGameData(); err != nil {
		return err
	}
	shopConfig = &ShopConfig{}
	if err := decodeStrict(shopdata, shopConfig); err != nil {
		return fmt.Errorf("failed to parse shop.json: %w", err)
	}

	// Auto-generate deterministic shop item IDs from type + item_id.
	// Eliminates stale manual slugs (e.g. "style_pixel" → "piece_style_3").
	// Lootbox items use their tier name as the identifier.
	for i := range shopConfig.ShopItems {
		item := &shopConfig.ShopItems[i]
		if item.Pool != "" {
			continue // ID generated dynamically at runtime
		}
		if item.Type == "lootbox" {
			if item.ID == "" {
				item.ID = fmt.Sprintf("lootbox_%s", item.Tier)
			}
		} else {
			item.ID = fmt.Sprintf("%s_%d", item.Type, item.ItemID)
		}
	}

	return validateRewardConfig()
}

func GetShopConfig() *ShopConfig {
	return shopConfig
}

// Response types
type ShopCatalogResponse struct {
	RotatingItems  []ShopItemResponse             `json:"rotating_items"`
	PermanentItems []ShopItemResponse             `json:"permanent_items"`
	LootboxTiers   map[string]LootboxTierResponse `json:"lootbox_tiers"`
	NextRotationAt int64                          `json:"next_rotation_at"`
	IAPProducts    []IAPProduct                   `json:"iap_products"`
}

type LootboxTierResponse struct {
	PriceGems int       `json:"price_gems"`
	DropTable DropTable `json:"drop_table"`
}

type ShopItemResponse struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	ItemID    uint32 `json:"item_id,omitempty"`
	Tier      string `json:"tier,omitempty"`
	PriceGems int    `json:"price_gems,omitempty"`
	PriceGold int    `json:"price_gold,omitempty"`
	Owned     bool   `json:"owned"`
}

const (
	storageCollectionShopHistory  = "shop_history"
	StorageCollectionIAPPurchases = "iap_purchases"
	SystemStorageUserID           = ""
	IAPStatusValidated            = "validated"
	IAPStatusRevoked              = "revoked"
)

// IAPPurchaseGrant is stored for dedup and revocation tracking.
type IAPPurchaseGrant struct {
	OriginalTransactionId string `json:"original_transaction_id"`
	ProductId             string `json:"product_id"`
	UserId                string `json:"user_id"`
	Jws                   string `json:"jws"`
	Status                string `json:"status"` // IAPStatusValidated | IAPStatusRevoked
	GrantedAt             int64  `json:"granted_at"`
	RevokedAt             *int64 `json:"revoked_at,omitempty"`
}

type PurchaseRequest struct {
	ShopItemID string `json:"shop_item_id"`
	RequestId  string `json:"request_id,omitempty"` // Client-generated UUID for idempotency
}

type PurchaseResponse struct {
	Success bool           `json:"success"`
	Error   string         `json:"error,omitempty"`
	Wallet  map[string]int `json:"wallet,omitempty"` // Post-purchase wallet state for client reconciliation
}

type PurchaseLootboxRequest struct {
	Tier      string `json:"tier"`
	RequestId string `json:"request_id,omitempty"` // Client-generated UUID for idempotency
}

// PurchaseLogEntry is stored in shop_history collection for audit trail and atomic idempotency.
type PurchaseLogEntry struct {
	RequestId   string         `json:"request_id"`
	ItemId      string         `json:"item_id"`
	PriceGems   int            `json:"price_gems"`
	PriceGold   int            `json:"price_gold"`
	Timestamp   int64          `json:"timestamp"`
	Success     bool           `json:"success"`
	WalletAfter map[string]int `json:"wallet_after,omitempty"`
	Lootbox     *Lootbox       `json:"lootbox,omitempty"`
}

// Fails closed to prevent unauthorized SKU testing during pre-release phases.
func isAdmin(ctx context.Context, nk runtime.NakamaModule, userID string) bool {
	account, err := nk.AccountGetId(ctx, userID)
	if err != nil || account == nil || account.User == nil {
		return false
	}

	var metadata map[string]interface{}
	if err := json.Unmarshal([]byte(account.User.Metadata), &metadata); err != nil {
		return false
	}

	if val, ok := metadata["is_admin"]; ok {
		if b, ok := val.(bool); ok && b {
			return true
		}
	}

	if val, ok := metadata["role"]; ok {
		if s, ok := val.(string); ok && s == "admin" {
			return true
		}
	}

	return false
}

// Inverts evaluation: hot path reads process env with 0 DB queries to prevent Postgres saturation during store spikes.
// Defaults to ON unless explicitly disabled with ENABLE_IAP=false.
func isIAPEnabledForUser(ctx context.Context, nk runtime.NakamaModule, userID string) bool {
	if os.Getenv("ENABLE_IAP") != "false" {
		return true
	}
	return isAdmin(ctx, nk, userID)
}

func getAvailableIAPProducts(ctx context.Context, nk runtime.NakamaModule, userID string) []IAPProduct {
	if !isIAPEnabledForUser(ctx, nk, userID) {
		return nil
	}
	if shopConfig == nil {
		return nil
	}
	level := -1 // read lazily: most products have no level gate
	var available []IAPProduct
	for _, p := range shopConfig.IAPProducts {
		if !p.Active() {
			continue
		}
		if p.MinPlayerLevel > 0 {
			if level < 0 {
				level = readPlayerLevel(ctx, nk, userID)
			}
			if level < p.MinPlayerLevel {
				continue
			}
		}
		available = append(available, p)
	}
	return available
}

// readPlayerLevel reads without GetItemProgression, which creates a record when none exists; a catalog read must not write.
func readPlayerLevel(ctx context.Context, nk runtime.NakamaModule, userID string) int {
	objects, err := nk.StorageRead(ctx, []*runtime.StorageRead{{
		Collection: storageCollectionProgression,
		Key:        ProgressionKeyPlayer + "0",
		UserID:     userID,
	}})
	if err != nil || len(objects) == 0 {
		return 1
	}
	prog, err := UnmarshalJSON[ItemProgression](objects[0].Value)
	if err != nil {
		return 1
	}
	return prog.Level
}

// RpcGetShopCatalog returns the current shop state
func RpcGetShopCatalog(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok {
		return "", errors.ErrNoUserIdFound
	}

	if shopConfig == nil {
		return "", errors.ErrShopNotConfigured
	}

	// Get user's inventory to check ownership
	ownedItems := getUserOwnedItems(ctx, nk, userID)

	// Compute active rotation
	activeSlots := getActiveRotationSlots()

	rotating := make([]ShopItemResponse, 0)
	permanent := make([]ShopItemResponse, 0)

	for i := range shopConfig.ShopItems {
		item := &shopConfig.ShopItems[i]
		if item.Type == "lootbox" {
			continue // Lootboxes handled separately
		}

		resolvedID, resolvedType, resolvedItemID := resolveShopItem(item)

		resp := ShopItemResponse{
			ID:        resolvedID,
			Type:      resolvedType,
			ItemID:    resolvedItemID,
			PriceGems: item.Price.Gems,
			PriceGold: item.Price.Gold,
			Owned:     isItemOwned(ownedItems, resolvedType, resolvedItemID),
		}

		if item.RotationSlot != nil {
			// Check if this slot is active
			if isSlotActive(*item.RotationSlot, activeSlots) {
				rotating = append(rotating, resp)
			}
		} else {
			permanent = append(permanent, resp)
		}
	}

	// Build lootbox tier prices for client
	lootboxPrices := make(map[string]LootboxTierResponse)
	for tier, def := range shopConfig.LootboxTiers {
		lootboxPrices[tier] = LootboxTierResponse{
			PriceGems: def.PriceGems,
			DropTable: def.DropTable,
		}
	}

	response := ShopCatalogResponse{
		RotatingItems:  rotating,
		PermanentItems: permanent,
		LootboxTiers:   lootboxPrices,
		NextRotationAt: getNextRotationTime(),
		IAPProducts:    getAvailableIAPProducts(ctx, nk, userID),
	}

	respBytes, err := json.Marshal(response)
	if err != nil {
		return "", errors.ErrMarshal
	}

	return string(respBytes), nil
}

// Handles purchasing a shop item atomically.
// Idempotent via request_id dedup and purchase_log.
func RpcPurchaseShopItem(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok {
		return "", errors.ErrNoUserIdFound
	}

	var req PurchaseRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", errors.ErrUnmarshal
	}

	// Find the shop item
	var item *ShopItem
	var resolvedID, resolvedType string
	var resolvedItemID uint32

	for i := range shopConfig.ShopItems {
		rID, rType, rItemID := resolveShopItem(&shopConfig.ShopItems[i])
		if rID == req.ShopItemID {
			item = &shopConfig.ShopItems[i]
			resolvedID = rID
			resolvedType = rType
			resolvedItemID = rItemID
			break
		}
	}

	if item == nil {
		return "", errors.ErrItemNotFound
	}

	// ── Idempotency check (after resolving item so cross-SKU request_id reuse is rejected) ─
	if req.RequestId != "" {
		if entry := checkPurchaseLogEntry(ctx, nk, userID, req.RequestId); entry != nil {
			if entry.ItemId != resolvedID {
				return "", errors.ErrInvalidInput
			}
			logger.Info("Idempotent hit for request %s — returning cached result", req.RequestId)
			respBytes, _ := json.Marshal(PurchaseResponse{Success: true, Wallet: entry.WalletAfter})
			return string(respBytes), nil
		}
	}

	if resolvedType == "lootbox" {
		return "", errors.ErrWrongItemType
	}

	// Check ownership
	ownedItems := getUserOwnedItems(ctx, nk, userID)
	if isItemOwned(ownedItems, resolvedType, resolvedItemID) {
		return "", errors.ErrItemAlreadyOwned
	}

	// Check rotation (if applicable)
	if item.RotationSlot != nil {
		activeSlots := getActiveRotationSlots()
		if !isSlotActive(*item.RotationSlot, activeSlots) {
			return "", errors.ErrItemNotAvailable
		}
	}

	// Verify sufficient balance before preparing writes
	account, err := nk.AccountGetId(ctx, userID)
	if err != nil {
		return "", errors.ErrCouldNotGetAccount
	}
	var wallet map[string]int64
	if err := json.Unmarshal([]byte(account.Wallet), &wallet); err != nil {
		return "", errors.ErrUnmarshal
	}

	// Prepare all writes atomically
	pending := NewPendingWrites()

	// Currency deduction
	if item.Price.Gems > 0 {
		if wallet["gems"] < int64(item.Price.Gems) {
			return "", errors.ErrInsufficientGems
		}
		pending.AddWalletDeductionWithContext(userID, "gems", int64(item.Price.Gems), "shop_purchase", req.ShopItemID)
	} else if item.Price.Gold > 0 {
		if wallet["gold"] < int64(item.Price.Gold) {
			return "", errors.ErrInsufficientGold
		}
		pending.AddWalletDeductionWithContext(userID, "gold", int64(item.Price.Gold), "shop_purchase", req.ShopItemID)
	}

	spec, ok2 := NormalizeItemCategory(resolvedType)
	if !ok2 {
		return "", errors.ErrInvalidItemType
	}
	itemPending, err := PrepareItemGrant(ctx, nk, logger, userID, spec.StorageKey, resolvedItemID)
	if err != nil {
		return "", errors.ErrInternalError
	}
	pending.Merge(itemPending)

	// Build post-purchase wallet & atomic OCC idempotency log inside the same MultiUpdate transaction.
	updatedWallet := map[string]int{
		"gold": int(wallet["gold"]),
		"gems": int(wallet["gems"]),
	}
	if item.Price.Gems > 0 {
		updatedWallet["gems"] -= item.Price.Gems
	} else if item.Price.Gold > 0 {
		updatedWallet["gold"] -= item.Price.Gold
	}
	if logWrite := buildPurchaseLogWrite(userID, req.RequestId, resolvedID, item.Price.Gems, item.Price.Gold, updatedWallet, nil); logWrite != nil {
		pending.AddStorageWrite(logWrite)
	}

	// Commit atomically
	if err := CommitPendingWrites(ctx, nk, logger, pending); err != nil {
		var negErr *runtime.WalletNegativeError
		if stderrors.As(err, &negErr) {
			if item.Price.Gems > 0 {
				return "", errors.ErrInsufficientGems
			}
			return "", errors.ErrInsufficientGold
		}
		if req.RequestId != "" {
			if entry := checkPurchaseLogEntry(ctx, nk, userID, req.RequestId); entry != nil {
				if entry.ItemId != resolvedID {
					return "", errors.ErrInvalidInput
				}
				respBytes, _ := json.Marshal(PurchaseResponse{Success: true, Wallet: entry.WalletAfter})
				return string(respBytes), nil
			}
		}
		logger.Error("Purchase commit failed for actor %s item %s: %v", ResolveAnalyticsUID(userID), resolvedID, err)
		return "", errors.ErrInternalError
	}

	logger.Info("Actor %s purchased shop item %s", ResolveAnalyticsUID(userID), resolvedID)

	telemetryData, _ := json.Marshal(map[string]interface{}{
		"action":       "purchase",
		"item_id":      resolvedID,
		"gems_spent":   item.Price.Gems,
		"gold_spent":   item.Price.Gold,
		"treats_spent": 0,
	})
	telemetryEvent := TelemetryEvent{
		EventType: "economy_transaction",
		Timestamp: float64(time.Now().Unix()),
		Data:      string(telemetryData),
	}
	processTelemetryEvent(context.Background(), logger, db, nk, userID, telemetryEvent)

	resp := PurchaseResponse{Success: true, Wallet: updatedWallet}
	respBytes, _ := json.Marshal(resp)
	return string(respBytes), nil
}

// RpcPurchaseLootbox handles purchasing a lootbox with gems atomically and idempotently via RequestId.
func RpcPurchaseLootbox(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok {
		return "", errors.ErrNoUserIdFound
	}

	var req PurchaseLootboxRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", errors.ErrUnmarshal
	}

	expectedItemID := req.Tier + "_lootbox"
	if req.RequestId != "" {
		if entry := checkPurchaseLogEntry(ctx, nk, userID, req.RequestId); entry != nil {
			if entry.ItemId != expectedItemID || entry.Lootbox == nil {
				return "", errors.ErrInvalidInput
			}
			logger.Info("Idempotent hit for lootbox request %s — returning cached lootbox", req.RequestId)
			respBytes, _ := json.Marshal(entry.Lootbox)
			return string(respBytes), nil
		}
	}

	tierDef, exists := shopConfig.LootboxTiers[req.Tier]
	if !exists {
		return "", errors.ErrInvalidLootboxTier
	}

	price := tierDef.PriceGems
	if price <= 0 {
		return "", errors.ErrTierNotPurchasable
	}

	// Verify sufficient balance
	account, err := nk.AccountGetId(ctx, userID)
	if err != nil {
		return "", errors.ErrCouldNotGetAccount
	}
	var wallet map[string]int64
	if err := json.Unmarshal([]byte(account.Wallet), &wallet); err != nil {
		return "", errors.ErrUnmarshal
	}
	if wallet["gems"] < int64(price) {
		return "", errors.ErrInsufficientGems
	}

	// Prepare all writes atomically
	pending := NewPendingWrites()

	// Gem deduction
	pending.AddWalletDeductionWithContext(userID, "gems", int64(price), "buy_lootbox", string(req.Tier))

	// Lootbox creation
	lootbox, lootboxWrite, err := PrepareCreateLootbox(userID, req.Tier)
	if err != nil {
		return "", errors.ErrPrepareFailed
	}
	pending.AddStorageWrite(lootboxWrite)

	if logWrite := buildPurchaseLogWrite(userID, req.RequestId, expectedItemID, price, 0, nil, lootbox); logWrite != nil {
		pending.AddStorageWrite(logWrite)
	}

	// Commit atomically
	if err := CommitPendingWrites(ctx, nk, logger, pending); err != nil {
		var negErr *runtime.WalletNegativeError
		if stderrors.As(err, &negErr) {
			return "", errors.ErrInsufficientGems
		}
		if req.RequestId != "" {
			if entry := checkPurchaseLogEntry(ctx, nk, userID, req.RequestId); entry != nil {
				if entry.ItemId != expectedItemID || entry.Lootbox == nil {
					return "", errors.ErrInvalidInput
				}
				respBytes, _ := json.Marshal(entry.Lootbox)
				return string(respBytes), nil
			}
		}
		return "", errors.ErrTransactionFailed
	}

	logger.Info("Actor %s purchased %s lootbox for %d gems", ResolveAnalyticsUID(userID), req.Tier, price)

	telemetryData, _ := json.Marshal(map[string]interface{}{
		"action":       "purchase",
		"item_id":      req.Tier + "_lootbox",
		"gems_spent":   price,
		"gold_spent":   0,
		"treats_spent": 0,
	})
	telemetryEvent := TelemetryEvent{
		EventType: "economy_transaction",
		Timestamp: float64(time.Now().Unix()),
		Data:      string(telemetryData),
	}
	processTelemetryEvent(context.Background(), logger, db, nk, userID, telemetryEvent)

	respBytes, _ := json.Marshal(lootbox)
	return string(respBytes), nil
}

// Validates Apple IAP (JWS) via Nakama.
// Idempotent via Nakama's seen_before flag. Server controls gem payout.
func RpcValidateIAPReceipt(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	// 1. Extract user ID
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", errors.ErrNoUserIdFound
	}

	// 2. Parse payload
	var req ValidateIAPPayload
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		logger.Error("[IAP] Failed to unmarshal payload: %v", err)
		return "", rejectIAP(logger, userID, "", "malformed_request", errors.ErrInvalidInput)
	}
	if req.ProductID == "" || req.JwsRepresentation == "" {
		return "", rejectIAP(logger, userID, req.ProductID, "malformed_request", errors.ErrInvalidInput)
	}

	logPrefix := fmt.Sprintf("[IAP] tx=%s origTx=%s actor=%s product=%s",
		req.TransactionId, req.OriginalTransactionId, ResolveAnalyticsUID(userID), req.ProductID)

	// Verify StoreKit 2 appAccountToken binding before hitting Apple or mutating Nakama's purchase table.
	// A mismatch keeps the transaction: StoreKit's queue belongs to the Apple ID, so another account signed
	// in on this device must not finish (and forfeit) the buyer's purchase.
	parts := strings.Split(req.JwsRepresentation, ".")
	if len(parts) != 3 {
		logger.Error("%s Malformed JWS format", logPrefix)
		return "", rejectIAP(logger, userID, req.ProductID, "malformed_jws", errors.ErrInvalidInput)
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		logger.Error("%s Failed to base64 decode JWS payload: %v", logPrefix, err)
		return "", rejectIAP(logger, userID, req.ProductID, "malformed_jws", errors.ErrInvalidInput)
	}

	var providerPayload struct {
		AppAccountToken       string `json:"appAccountToken"`
		OriginalTransactionId string `json:"originalTransactionId"`
	}
	if err := json.Unmarshal(payloadBytes, &providerPayload); err != nil {
		logger.Error("%s Failed to decode Apple provider payload: %v", logPrefix, err)
		return "", rejectIAP(logger, userID, req.ProductID, "malformed_jws", errors.ErrInvalidInput)
	}
	if providerPayload.AppAccountToken == "" || !strings.EqualFold(providerPayload.AppAccountToken, userID) {
		// Routine on shared devices (two accounts, one Apple ID); the iap_rejected metric tracks the rate.
		logger.Warn("%s Transaction bound to another account (token=%s)", logPrefix, providerPayload.AppAccountToken)
		return "", rejectIAP(logger, userID, req.ProductID, "binding_mismatch", errors.ErrIAPBindingMismatch)
	}

	if !isIAPEnabledForUser(ctx, nk, userID) {
		logger.Warn("%s Purchase blocked: IAP freeze active", logPrefix)
		// Retryable unavailable code (14 -> HTTP 503) so clients preserve StoreKit transactions during freezes.
		return "", rejectIAP(logger, userID, req.ProductID, "gate_closed", runtime.NewError("iap temporarily disabled", 14))
	}

	resp, err := nk.PurchaseValidateApple(ctx, userID, req.JwsRepresentation, true, os.Getenv("IAP_APPLE_SHARED_SECRET"))
	if err != nil {
		logger.Error("%s Apple validation failed: %v", logPrefix, err)
		return "", rejectIAP(logger, userID, req.ProductID, "apple_error", errors.ErrInternalError)
	}

	if len(resp.ValidatedPurchases) == 0 {
		logger.Warn("%s No validated purchases in Apple response", logPrefix)
		return "", rejectIAP(logger, userID, req.ProductID, "apple_invalid", errors.ErrInvalidInput)
	}

	var purchase *api.ValidatedPurchase
	for _, p := range resp.ValidatedPurchases {
		if p.ProductId == req.ProductID {
			purchase = p
			break
		}
	}
	if purchase == nil {
		logger.Warn("%s Product not found in Apple response", logPrefix)
		return "", rejectIAP(logger, userID, req.ProductID, "product_mismatch", errors.ErrInvalidInput)
	}

	verifiedOrigTxId := providerPayload.OriginalTransactionId
	if verifiedOrigTxId == "" {
		verifiedOrigTxId = purchase.TransactionId
	}
	if verifiedOrigTxId == "" {
		verifiedOrigTxId = req.TransactionId
	}
	if verifiedOrigTxId == "" {
		logger.Error("%s CRITICAL: No transaction identifiers found in Apple payload", logPrefix)
		return "", rejectIAP(logger, userID, req.ProductID, "missing_transaction_id", errors.ErrInvalidInput)
	}

	// Absolute idempotency: check prior grant status before attempting an OCC insert lock.
	// - "validated": already granted; short-circuit with success so StoreKit finishes cleanly.
	// - "revoked": refunded/clawed back; ErrIAPRejected so the client finishes instead of retrying forever.
	if respStr, retErr, handled := checkExistingIAPGrant(ctx, nk, logger, userID, verifiedOrigTxId, logPrefix); handled {
		return respStr, retErr
	}

	// In StoreKit 2 JWS, unrevoked purchases yield RevocationDate == 0 -> Unix(0,0), which has Seconds == 0.
	// AsTime().IsZero() is false for Unix epoch 1970; we must test Seconds > 0 to detect real revocations.
	if purchase.RefundTime != nil && purchase.RefundTime.Seconds > 0 {
		logger.Warn("%s Refunded — skipping grant", logPrefix)
		return "", rejectIAP(logger, userID, req.ProductID, "refunded", errors.ErrIAPRejected)
	}

	var product *IAPProduct
	for i := range shopConfig.IAPProducts {
		if shopConfig.IAPProducts[i].ProductID == req.ProductID {
			product = &shopConfig.IAPProducts[i]
			break
		}
	}
	if product == nil || !product.Active() {
		logger.Error("%s Unknown or disabled product", logPrefix)
		return "", rejectIAP(logger, userID, req.ProductID, "product_unavailable", errors.ErrInvalidInput)
	}

	// Atomic multi-resource commit: wallet balance, inventory mutations, and grant record
	// share a single transaction to eliminate orphan grants during mid-flight worker restarts.
	pending := NewPendingWrites()
	if product.Gems > 0 {
		pending.AddWalletUpdateWithContext(userID, map[string]int64{"gems": int64(product.Gems)}, "iap_grant", req.ProductID)
	}

	// Built by the granter itself, so the client's reward ceremony shows exactly what was committed.
	rewardPayload := notify.NewRewardPayload("iap")
	if product.Gems > 0 {
		rewardPayload.Wallet = &notify.WalletDelta{Gems: product.Gems}
	}
	mutator := NewInventoryMutator()
	if err := PrepareGrant(userID, product.Rewards, "iap_grant", req.ProductID, "purchase", pending, mutator, rewardPayload); err != nil {
		logger.Error("%s Failed to prepare bundle grant: %v", logPrefix, err)
		return "", errors.ErrInternalError
	}

	invPending, err := mutator.CompileWrites(ctx, nk, logger, userID)
	if err != nil {
		logger.Error("%s Failed to compile IAP inventory grant: %v", logPrefix, err)
		return "", errors.ErrInternalError
	}
	if invPending != nil {
		pending.Merge(invPending)
	}

	grant := IAPPurchaseGrant{
		OriginalTransactionId: verifiedOrigTxId,
		ProductId:             req.ProductID,
		UserId:                userID,
		Jws:                   req.JwsRepresentation,
		Status:                IAPStatusValidated,
		GrantedAt:             time.Now().UnixMilli(),
	}
	grantBytes, _ := json.Marshal(grant)
	pending.AddStorageWrite(&runtime.StorageWrite{
		Collection:      StorageCollectionIAPPurchases,
		Key:             verifiedOrigTxId,
		UserID:          userID,
		Value:           string(grantBytes),
		PermissionRead:  0,
		PermissionWrite: 0,
		Version:         "*", // OCC insert lock (prevents concurrent replay grants)
	})

	if err := CommitPendingWrites(ctx, nk, logger, pending); err != nil {
		if respStr, retErr, handled := checkExistingIAPGrant(ctx, nk, logger, userID, verifiedOrigTxId, logPrefix); handled {
			return respStr, retErr
		}
		LogCriticalAlert(ctx, logger, fmt.Sprintf("%s Failed to commit atomic IAP grant", logPrefix), err, map[string]interface{}{
			"actor": ResolveAnalyticsUID(userID),
		})
		return "", errors.ErrInternalError
	}

	// TestFlight and App Review buy through Apple's sandbox against this same server; revenue models exclude
	// environment = "sandbox" so test purchases never count as income.
	EmitServerTelemetry(logger, userID, "iap_purchase", map[string]interface{}{
		"currency":     "usd",
		"amount":       float64(product.USDCents) / 100.0,
		"source":       "iap",
		"sink":         "wallet",
		"product_id":   req.ProductID,
		"gems_granted": product.Gems,
		"environment":  strings.ToLower(purchase.Environment.String()),
	})

	if err := notify.SendReward(ctx, nk, userID, rewardPayload); err != nil {
		logger.Error("%s Failed to send reward notification: %v", logPrefix, err)
		// Non-fatal — items already granted
	}

	logger.Info("%s Validated bundle %s txn=%s", logPrefix, product.ProductID, purchase.TransactionId)
	return `{"success":true}`, nil
}

// Helper functions

func getUserOwnedItems(ctx context.Context, nk runtime.NakamaModule, userID string) map[string][]uint32 {
	owned := make(map[string][]uint32)

	// Read inventory for each type
	types := []string{storageKeyBackground, storageKeyPieceStyle}
	for _, t := range types {
		objects, err := nk.StorageRead(ctx, []*runtime.StorageRead{{
			Collection: storageCollectionInventory,
			Key:        t,
			UserID:     userID,
		}})
		if err != nil || len(objects) == 0 {
			continue
		}

		var inv InventoryData
		if err := json.Unmarshal([]byte(objects[0].Value), &inv); err != nil {
			continue
		}
		owned[t] = inv.Items
	}

	return owned
}

func isItemOwned(owned map[string][]uint32, itemType string, itemID uint32) bool {
	spec, ok := NormalizeItemCategory(itemType)
	if !ok {
		return false
	}

	items, exists := owned[spec.StorageKey]
	if !exists {
		return false
	}

	for _, id := range items {
		if id == itemID {
			return true
		}
	}
	return false
}

func getRotationIndex() int {
	if shopConfig == nil {
		return 0
	}

	epoch, err := time.Parse(time.RFC3339, shopConfig.RotationConfig.EpochStart)
	if err != nil {
		return 0
	}

	hoursSinceEpoch := int(time.Since(epoch).Hours())
	rotationPeriod := shopConfig.RotationConfig.RefreshIntervalHours
	if rotationPeriod <= 0 {
		rotationPeriod = 24
	}

	return hoursSinceEpoch / rotationPeriod
}

func getActiveRotationSlots() []int {
	if shopConfig == nil || shopConfig.RotationConfig.Slots == 0 {
		return []int{1, 2, 3, 4}
	}

	currentRotation := getRotationIndex() % shopConfig.RotationConfig.Slots

	// Return slots based on current rotation
	slots := make([]int, shopConfig.RotationConfig.Slots)
	for i := 0; i < shopConfig.RotationConfig.Slots; i++ {
		slots[i] = ((currentRotation + i) % shopConfig.RotationConfig.Slots) + 1
	}

	return slots
}

func resolveShopItem(item *ShopItem) (string, string, uint32) {
	if item.Pool != "" && item.RotationSlot != nil {
		pool, exists := shopConfig.ItemPools[item.Pool]
		if exists && len(pool) > 0 {
			rotIdx := getRotationIndex()
			// Deterministic pick based on rotation day and slot number to avoid overlap
			idx := (rotIdx + *item.RotationSlot) % len(pool)
			poolItem := pool[idx]
			return fmt.Sprintf("%s_%d", poolItem.Type, poolItem.ID), poolItem.Type, poolItem.ID
		}
	}
	return item.ID, item.Type, item.ItemID
}

func isSlotActive(slot int, activeSlots []int) bool {
	for _, s := range activeSlots {
		if s == slot {
			return true
		}
	}
	return false
}

func getNextRotationTime() int64 {
	if shopConfig == nil {
		return 0
	}

	epoch, err := time.Parse(time.RFC3339, shopConfig.RotationConfig.EpochStart)
	if err != nil {
		return 0
	}

	hoursSinceEpoch := time.Since(epoch).Hours()
	rotationPeriod := float64(shopConfig.RotationConfig.RefreshIntervalHours)
	if rotationPeriod <= 0 {
		rotationPeriod = 24
	}

	nextRotationHours := (int(hoursSinceEpoch/rotationPeriod) + 1) * int(rotationPeriod)
	return epoch.Add(time.Duration(nextRotationHours) * time.Hour).UnixMilli()
}

// ── Purchase audit & idempotency helpers ─────────────────────────────────────

// Every non-grant outcome is a server event: the client keeps most of these transactions and retries them on
// every sweep, so a purchase stuck for a permanent reason is visible only here.
func rejectIAP(logger runtime.Logger, userID, productID, reason string, err error) error {
	EmitServerTelemetry(logger, userID, "iap_rejected", map[string]interface{}{
		"product_id": productID,
		"reason":     reason,
		"finished":   err == errors.ErrIAPRejected,
	})
	return err
}

// checkExistingIAPGrant replays an already committed validated or revoked IAP grant cleanly.
func checkExistingIAPGrant(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, userID, origTxID, logPrefix string) (string, error, bool) {
	objects, err := nk.StorageRead(ctx, []*runtime.StorageRead{{
		Collection: StorageCollectionIAPPurchases,
		Key:        origTxID,
		UserID:     userID,
	}})
	if err != nil || len(objects) == 0 {
		return "", nil, false
	}

	var existing IAPPurchaseGrant
	if jsonErr := json.Unmarshal([]byte(objects[0].Value), &existing); jsonErr != nil {
		return "", nil, false
	}

	switch existing.Status {
	case IAPStatusValidated:
		logger.Info("%s Dedup hit — returning success (Already granted)", logPrefix)
		return `{"success":true}`, nil, true
	case IAPStatusRevoked:
		logger.Warn("%s Grant already revoked — returning deterministic rejection", logPrefix)
		return "", errors.ErrIAPRejected, true
	default:
		return "", nil, false
	}
}

// checkPurchaseLogEntry reads a previously committed purchase log entry from storage.
func checkPurchaseLogEntry(ctx context.Context, nk runtime.NakamaModule, userID, requestId string) *PurchaseLogEntry {
	objects, err := nk.StorageRead(ctx, []*runtime.StorageRead{{
		Collection: storageCollectionShopHistory,
		Key:        requestId,
		UserID:     userID,
	}})
	if err != nil || len(objects) == 0 {
		return nil
	}

	var entry PurchaseLogEntry
	if err := json.Unmarshal([]byte(objects[0].Value), &entry); err != nil || !entry.Success {
		return nil
	}
	return &entry
}

// buildPurchaseLogWrite creates an OCC insert-only StorageWrite for atomic PendingWrites idempotency.
func buildPurchaseLogWrite(userID, requestId, itemId string, priceGems, priceGold int, wallet map[string]int, lootbox *Lootbox) *runtime.StorageWrite {
	if requestId == "" {
		return nil
	}
	entry := PurchaseLogEntry{
		RequestId:   requestId,
		ItemId:      itemId,
		PriceGems:   priceGems,
		PriceGold:   priceGold,
		Timestamp:   time.Now().UnixMilli(),
		Success:     true,
		WalletAfter: wallet,
		Lootbox:     lootbox,
	}
	entryBytes, err := json.Marshal(entry)
	if err != nil {
		return nil
	}
	return &runtime.StorageWrite{
		Collection:      storageCollectionShopHistory,
		Key:             requestId,
		UserID:          userID,
		Value:           string(entryBytes),
		Version:         "*", // Fail commit if requestId was already inserted concurrently
		PermissionRead:  0,
		PermissionWrite: 0,
	}
}

// ── Revocation Handling ───────────────────────────────────────────────────────────

// RevokeIAPPurchaseInternal performs transactional revocation across storage and wallet.
// Called by RpcRevokeIAPPurchase (client StoreKit 2 report) and HandleAppleS2SWebhook (Apple server event).
func RevokeIAPPurchaseInternal(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, userID, origTxID, reason string) error {
	logPrefix := fmt.Sprintf("[IAP-REVOKE] origTx=%s actor=%s", origTxID, ResolveAnalyticsUID(userID))

	// Read grant record (falling back to system-owned anonymized ledger for deleted accounts).
	objects, err := nk.StorageRead(ctx, []*runtime.StorageRead{{
		Collection: StorageCollectionIAPPurchases,
		Key:        origTxID,
		UserID:     userID,
	}})
	isAnonymized := false
	if err != nil || len(objects) == 0 {
		anonObjs, anonErr := nk.StorageRead(ctx, []*runtime.StorageRead{{
			Collection: StorageCollectionIAPPurchases,
			Key:        origTxID,
			UserID:     SystemStorageUserID,
		}})
		if anonErr != nil || len(anonObjs) == 0 {
			logger.Warn("%s Unknown grant — no-op", logPrefix)
			return nil
		}
		objects = anonObjs
		isAnonymized = true
	}

	var grant IAPPurchaseGrant
	if err := json.Unmarshal([]byte(objects[0].Value), &grant); err != nil {
		return fmt.Errorf("corrupt grant record: %w", err)
	}

	if grant.Status == IAPStatusRevoked {
		logger.Info("%s Already revoked", logPrefix)
		return nil // Idempotent
	}

	now := time.Now().UnixMilli()
	grant.Status = IAPStatusRevoked
	grant.RevokedAt = &now
	grantBytes, _ := json.Marshal(grant)

	if isAnonymized {
		// Deleted accounts have no Nakama user/wallet/inventory left; mark the anonymized audit row revoked cleanly.
		if _, wErr := nk.StorageWrite(ctx, []*runtime.StorageWrite{{
			Collection:      StorageCollectionIAPPurchases,
			Key:             origTxID,
			UserID:          SystemStorageUserID,
			Value:           string(grantBytes),
			PermissionRead:  0,
			PermissionWrite: 0,
			Version:         objects[0].Version,
		}}); wErr != nil {
			return errors.ErrInternalError
		}
		EmitServerTelemetry(logger, userID, "iap_revocation", map[string]interface{}{
			"product_id":   grant.ProductId,
			"gems_revoked": 0,
			"reason":       reason,
			"anonymized":   true,
		})
		logger.Info("%s Revoked anonymized ledger entry: reason=%s", logPrefix, reason)
		return nil
	}

	var product *IAPProduct
	for _, p := range shopConfig.IAPProducts {
		if p.ProductID == grant.ProductId {
			product = &p
			break
		}
	}

	if product == nil {
		logger.Warn("%s Unknown product %s in revocation", logPrefix, grant.ProductId)
		return nil
	}

	pending := NewPendingWrites()

	// Add the grant status update to the atomic batch using OCC Version lock
	pending.AddStorageWrite(&runtime.StorageWrite{
		Collection:      StorageCollectionIAPPurchases,
		Key:             origTxID,
		UserID:          userID,
		Value:           string(grantBytes),
		PermissionRead:  0,
		PermissionWrite: 0,
		Version:         objects[0].Version, // OCC lock
	})

	// Read user's account wallet to ensure deduction does not breach Nakama's non-negative balance invariant.
	account, err := nk.AccountGetId(ctx, userID)
	if err != nil {
		logger.Error("%s Failed to get account: %v", logPrefix, err)
		return errors.ErrCouldNotGetAccount
	}
	var wallet map[string]int64
	if err := json.Unmarshal([]byte(account.Wallet), &wallet); err != nil {
		return errors.ErrUnmarshal
	}

	// Revoke is the inverse of the grant: base gems plus every currency in rewards, unless a fixed gem debt overrides gems.
	owed := CurrencyTotals(product.Rewards)
	owed["gems"] += int64(product.Gems)
	if product.RevokeGemDebt > 0 {
		owed["gems"] = int64(product.RevokeGemDebt)
	}
	var actualDeduction int64 // gems, for telemetry
	for currency, amount := range owed {
		// Confiscate what remains rather than breach Nakama's non-negative balance, which would reject the whole batch.
		take := min(amount, wallet[currency])
		if take <= 0 {
			continue
		}
		pending.AddWalletDeductionWithContext(userID, currency, take, "revoke_purchase", grant.ProductId)
		if currency == "gems" {
			actualDeduction = take
		}
	}

	mutator := NewInventoryMutator()
	for _, reward := range product.Rewards {
		if _, ok := NormalizeItemCategory(reward.Type); ok {
			mutator.RemoveItem(reward.Type, reward.ItemID)
		}
	}

	invPending, err := mutator.CompileWrites(ctx, nk, logger, userID)
	if err != nil {
		logger.Error("%s Failed to compile revocation inventory writes: %v", logPrefix, err)
		return errors.ErrInternalError
	}
	if invPending != nil {
		pending.Merge(invPending)
	}

	// Revert equipped item to starter pack default if player currently has the revoked item equipped
	if len(product.Rewards) > 0 {
		equipReads := []*runtime.StorageRead{
			{Collection: storageCollectionEquipment, Key: storageKeyPet, UserID: userID},
			{Collection: storageCollectionEquipment, Key: storageKeyClass, UserID: userID},
			{Collection: storageCollectionEquipment, Key: storageKeyBackground, UserID: userID},
			{Collection: storageCollectionEquipment, Key: storageKeyPieceStyle, UserID: userID},
		}
		equipObjs, err := nk.StorageRead(ctx, equipReads)
		if err != nil {
			logger.Error("%s Failed to read equipment for revocation cleanup: %v", logPrefix, err)
			return errors.ErrCouldNotReadStorage
		}
		if len(equipObjs) > 0 {
			pack := GetStarterPack()
			for _, reward := range product.Rewards {
				spec, ok := NormalizeItemCategory(reward.Type)
				if !ok {
					continue
				}
				for _, obj := range equipObjs {
					if obj == nil || obj.Key != spec.StorageKey {
						continue
					}
					var eq EquipmentData
					if err := json.Unmarshal([]byte(obj.Value), &eq); err == nil && eq.ID == reward.ItemID {
						eqBytes, _ := json.Marshal(EquipmentData{ID: spec.DefaultID(pack)})
						pending.AddStorageWrite(&runtime.StorageWrite{
							Collection:      storageCollectionEquipment,
							Key:             obj.Key,
							UserID:          userID,
							Value:           string(eqBytes),
							PermissionRead:  2,
							PermissionWrite: 0,
							Version:         obj.Version, // OCC lock
						})
					}
				}
			}
		}
	}

	if err := CommitPendingWrites(ctx, nk, logger, pending); err != nil {
		logger.Error("%s Failed to process revocation: %v", logPrefix, err)
		return errors.ErrInternalError // CRITICAL: Tell Apple to retry later
	}

	// Emit telemetry for IAP revocation reflecting actual wallet deduction
	EmitServerTelemetry(logger, userID, "iap_revocation", map[string]interface{}{
		"product_id":   grant.ProductId,
		"gems_revoked": actualDeduction,
		"reason":       reason,
	})

	logger.Info("%s Revoked: reason=%s (Deducted %d gems)", logPrefix, reason, actualDeduction)
	return nil
}

// RpcRevokeIAPPurchase handles client-initiated IAP revocation from StoreKit 2 product_revoked events.
// Strict security invariant: Authenticated clients can ONLY revoke their OWN purchases.
func RpcRevokeIAPPurchase(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", errors.ErrNoUserIdFound
	}

	var req struct {
		OriginalTransactionId string `json:"original_transaction_id"`
		RevocationReason      string `json:"revocation_reason"`
	}
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", errors.ErrUnmarshal
	}

	if req.OriginalTransactionId == "" {
		return "", errors.ErrInvalidInput
	}

	if err := RevokeIAPPurchaseInternal(ctx, logger, db, nk, userID, req.OriginalTransactionId, req.RevocationReason); err != nil {
		return "", err
	}

	return `{"success":true}`, nil
}

// anonymizeIAPPurchasesForUser migrates user-owned IAP grant records into system storage
// keyed by OriginalTransactionId with PII stripped, preserving tax and late S2S refund traceability.
func anonymizeIAPPurchasesForUser(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, userID string) error {
	if nk == nil {
		return nil
	}

	cursor := ""
	for {
		objects, nextCursor, err := nk.StorageList(ctx, userID, userID, StorageCollectionIAPPurchases, 100, cursor)
		if err != nil {
			return fmt.Errorf("list iap_purchases: %w", err)
		}

		var writes []*runtime.StorageWrite
		var deletes []*runtime.StorageDelete
		for _, obj := range objects {
			var grant IAPPurchaseGrant
			if jsonErr := json.Unmarshal([]byte(obj.Value), &grant); jsonErr != nil {
				grant = IAPPurchaseGrant{OriginalTransactionId: obj.Key}
			}
			if grant.OriginalTransactionId == "" {
				grant.OriginalTransactionId = obj.Key
			}
			grant.UserId = ""
			grant.Jws = ""

			valBytes, _ := json.Marshal(grant)
			writes = append(writes, &runtime.StorageWrite{
				Collection:      StorageCollectionIAPPurchases,
				Key:             grant.OriginalTransactionId,
				UserID:          SystemStorageUserID,
				Value:           string(valBytes),
				PermissionRead:  0,
				PermissionWrite: 0,
			})
			deletes = append(deletes, &runtime.StorageDelete{
				Collection: StorageCollectionIAPPurchases,
				Key:        obj.Key,
				UserID:     userID,
			})
		}

		if len(writes) > 0 {
			if _, err := nk.StorageWrite(ctx, writes); err != nil {
				return fmt.Errorf("write anonymized iap_purchases: %w", err)
			}
		}
		if len(deletes) > 0 {
			if err := nk.StorageDelete(ctx, deletes); err != nil {
				return fmt.Errorf("delete user iap_purchases: %w", err)
			}
		}

		if nextCursor == "" {
			break
		}
		cursor = nextCursor
	}
	return nil
}
