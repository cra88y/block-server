package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"time"

	"block-server/errors"
	"block-server/notify"

	"github.com/heroiclabs/nakama-common/runtime"
)

const (
	storageCollectionLootboxes = "lootboxes"
)

// Lootbox represents an unopened or opened lootbox
type Lootbox struct {
	ID        string `json:"id"`
	Tier      string `json:"tier"`
	CreatedAt int64  `json:"created_at"`
	Opened    bool   `json:"opened"`
}

// LootboxContents represents the rewards from opening a lootbox (internal use)
type LootboxContents struct {
	Gold       int                     `json:"gold"`
	Gems       int                     `json:"gems"`
	Treats     int                     `json:"treats"`
	Items      []uint32                `json:"items"`
	ItemTypes  []string                `json:"item_types"`
	Duplicates []notify.DuplicateGrant `json:"duplicates"`
}

// RpcGetLootboxes returns all unopened lootboxes for a user
func RpcGetLootboxes(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok {
		return "", errors.ErrNoUserIdFound
	}

	objects, err := listAllStorage(ctx, nk, logger, userID, storageCollectionLootboxes)
	if err != nil {
		logger.Error("Failed to list lootboxes: %v", err)
		return "", errors.ErrCouldNotReadStorage
	}

	lootboxes := make([]Lootbox, 0)
	for _, obj := range objects {
		var lb Lootbox
		if err := json.Unmarshal([]byte(obj.Value), &lb); err != nil {
			logger.Warn("Failed to unmarshal lootbox: %v", err)
			continue
		}
		if !lb.Opened {
			lootboxes = append(lootboxes, lb)
		}
	}

	respBytes, err := json.Marshal(lootboxes)
	if err != nil {
		return "", errors.ErrMarshal
	}

	return string(respBytes), nil
}

// RpcOpenLootbox opens a lootbox and grants rewards atomically
func RpcOpenLootbox(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok {
		return "", errors.ErrNoUserIdFound
	}

	var req struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", errors.ErrUnmarshal
	}

	// Read lootbox
	objects, err := nk.StorageRead(ctx, []*runtime.StorageRead{{
		Collection: storageCollectionLootboxes,
		Key:        req.ID,
		UserID:     userID,
	}})
	if err != nil || len(objects) == 0 {
		return "", errors.ErrCouldNotReadStorage
	}

	var lootbox Lootbox
	if err := json.Unmarshal([]byte(objects[0].Value), &lootbox); err != nil {
		return "", errors.ErrUnmarshal
	}

	if lootbox.Opened {
		return "", errors.ErrLootboxAlreadyOpened
	}

	// Generate contents based on tier, filtering owned items
	contents, err := generateLootboxContents(ctx, nk, logger, userID, lootbox.Tier)
	if err != nil {
		return "", err
	}

	// Prepare all writes atomically
	pending := NewPendingWrites()

	// Currency rewards (base drops + duplicate item fallback refunds)
	walletChanges := map[string]int64{
		"gold":   int64(contents.Gold),
		"gems":   int64(contents.Gems),
		"treats": int64(contents.Treats),
	}
	for _, dup := range contents.Duplicates {
		if dup.FallbackCurrency != "" && dup.FallbackAmount > 0 {
			walletChanges[dup.FallbackCurrency] += int64(dup.FallbackAmount)
		}
	}
	hasWalletDelta := false
	for _, amt := range walletChanges {
		if amt > 0 {
			hasWalletDelta = true
			break
		}
	}
	if hasWalletDelta {
		pending.AddWalletUpdateWithContext(userID, walletChanges, "lootbox_open", req.ID)
	}

	// Item rewards - prepare inventory writes using the Centralized Fulfillment Engine
	mutator := NewInventoryMutator()
	typeToKey := map[string]string{
		"background":  storageKeyBackground,
		"piece_style": storageKeyPieceStyle,
		"pet":         storageKeyPet,
		"class":       storageKeyClass,
	}

	for i, itemID := range contents.Items {
		itemType := contents.ItemTypes[i]
		storageKey, ok := typeToKey[itemType]
		if !ok {
			logger.Warn("Unknown item type %s for item %d", itemType, itemID)
			continue
		}
		mutator.AddItem(storageKey, itemID)
	}

	invPending, err := mutator.CompileWrites(ctx, nk, logger, userID)
	if err != nil {
		logger.Error("Failed to compile lootbox %s inventory writes: %v", req.ID, err)
		return "", errors.ErrInternalError
	}
	if invPending != nil {
		pending.Merge(invPending)
	}

	lootbox.Opened = true
	lootboxValue, _ := json.Marshal(lootbox)
	pending.AddStorageWrite(&runtime.StorageWrite{
		Collection:      storageCollectionLootboxes,
		Key:             lootbox.ID,
		UserID:          userID,
		Value:           string(lootboxValue),
		Version:         objects[0].Version,
		PermissionRead:  1,
		PermissionWrite: 0,
	})

	if err := CommitPendingWrites(ctx, nk, logger, pending); err != nil {
		logger.Error("Failed to commit lootbox open transaction: %v", err)
		return "", errors.ErrLootboxOpenFailed
	}

	result := notify.NewRewardPayload("lootbox")
	result.ReasonKey = "reward.lootbox.opened"

	if len(contents.Items) > 0 {
		items := make([]notify.ItemGrant, len(contents.Items))
		for i, id := range contents.Items {
			items[i] = notify.ItemGrant{
				ID:   id,
				Type: contents.ItemTypes[i],
			}
		}
		result.Inventory = &notify.InventoryDelta{Items: items}
	}

	if len(contents.Duplicates) > 0 {
		result.DuplicateGrants = contents.Duplicates
	}

	// Wallet from base currency only; duplicate refunds stay in DuplicateGrants for UI ceremony separation.
	if contents.Gold > 0 || contents.Gems > 0 || contents.Treats > 0 {
		result.Wallet = &notify.WalletDelta{
			Gold:   contents.Gold,
			Gems:   contents.Gems,
			Treats: contents.Treats,
		}
	}

	result.DisplayTier = lootbox.Tier

	respBytes, err := json.Marshal(result)
	if err != nil {
		return "", errors.ErrMarshal
	}

	logger.Info("Lootbox %s opened for actor %s: gold=%d, gems=%d, treats=%d, items=%d",
		lootbox.ID, ResolveAnalyticsUID(userID), walletChanges["gold"], walletChanges["gems"], walletChanges["treats"], len(contents.Items))

	telemetryData, _ := json.Marshal(map[string]interface{}{
		"action":        "open_lootbox",
		"lootbox_tier":  lootbox.Tier,
		"gold_granted":  walletChanges["gold"],
		"gems_granted":  walletChanges["gems"],
		"items_granted": len(contents.Items),
	})
	telemetryEvent := TelemetryEvent{
		EventType: "economy_transaction",
		Timestamp: float64(time.Now().Unix()),
		Data:      string(telemetryData),
	}
	processTelemetryEvent(context.Background(), logger, db, nk, userID, telemetryEvent)

	return string(respBytes), nil
}

// getOwnedItemsForLootbox loads all owned items across all lootbox-eligible types
func getOwnedItemsForLootbox(ctx context.Context, nk runtime.NakamaModule, userID string) map[string][]uint32 {
	owned := make(map[string][]uint32)

	// All types that can drop from lootboxes
	types := []string{storageKeyBackground, storageKeyPieceStyle, storageKeyPet, storageKeyClass}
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

func generateLootboxContents(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, userID string, tier string) (*LootboxContents, error) {
	shopCfg := GetShopConfig()
	if shopCfg == nil {
		return nil, fmt.Errorf("shop config not loaded")
	}

	tierDef, exists := shopCfg.LootboxTiers[tier]
	if !exists {
		tierDef = shopCfg.LootboxTiers["standard"]
		if tierDef.DropTable.Gold.Max == 0 {
			return nil, fmt.Errorf("no valid lootbox tier found")
		}
	}

	// Load owned items to filter duplicates
	ownedItems := getOwnedItemsForLootbox(ctx, nk, userID)

	dt := tierDef.DropTable
	contents := &LootboxContents{
		Gold:       randomRange(dt.Gold.Min, dt.Gold.Max),
		Gems:       randomRange(dt.Gems.Min, dt.Gems.Max),
		Treats:     randomRange(dt.Treats.Min, dt.Treats.Max),
		Items:      make([]uint32, 0),
		ItemTypes:  make([]string, 0),
		Duplicates: make([]notify.DuplicateGrant, 0),
	}

	typeToStorageKey := func(t string) string {
		switch t {
		case "background":
			return storageKeyBackground
		case "piece_style":
			return storageKeyPieceStyle
		case "pet":
			return storageKeyPet
		case "class":
			return storageKeyClass
		default:
			return ""
		}
	}

	isOwned := func(storageKey string, itemID uint32) bool {
		for _, id := range ownedItems[storageKey] {
			if id == itemID {
				return true
			}
		}
		return false
	}

	// Each pool rolls independently — a single open can theoretically drop
	// from multiple pools if configured that way.
	for _, poolRef := range dt.ItemPools {
		if rand.Float64() < poolRef.Chance {
			itemType, itemID := pickRandomItemFromPool(poolRef.Pool)
			if itemType != "" {
				sKey := typeToStorageKey(itemType)
				if sKey != "" && isOwned(sKey, itemID) {
					fallback := shopCfg.DuplicateFallbacks[poolRef.Pool]
					if fallback.Amount > 0 {
						contents.Duplicates = append(contents.Duplicates, notify.DuplicateGrant{
							ItemID:           itemID,
							Type:             itemType,
							FallbackCurrency: fallback.Currency,
							FallbackAmount:   fallback.Amount,
						})
					} else {
						logger.Warn("Lootbox pool '%s' missing duplicate fallback configuration for item %d. Player granted nothing.", poolRef.Pool, itemID)
					}
				} else {
					contents.Items = append(contents.Items, itemID)
					contents.ItemTypes = append(contents.ItemTypes, itemType)
					// Optimistically add to ownedItems so we don't grant the same item twice in one multi-pool roll
					if sKey != "" {
						ownedItems[sKey] = append(ownedItems[sKey], itemID)
					}
				}
			}
		}
	}

	return contents, nil
}

// pickRandomItemFromPool picks a single item from a single named pool.
func pickRandomItemFromPool(poolName string) (string, uint32) {
	shopCfg := GetShopConfig()
	if shopCfg == nil || len(shopCfg.ItemPools) == 0 {
		return "", 0
	}

	poolItems, ok := shopCfg.ItemPools[poolName]
	if !ok || len(poolItems) == 0 {
		return "", 0
	}

	picked := poolItems[rand.Intn(len(poolItems))]
	return picked.Type, picked.ID
}

func randomRange(min, max int) int {
	if min >= max {
		return min
	}
	return min + rand.Intn(max-min+1)
}
