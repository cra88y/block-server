package items

import (
	"bytes"
	"encoding/json"
	stderrors "errors"
	"fmt"

	"block-server/errors"
	"block-server/notify"
)

const (
	RewardTypeCurrency = "currency"
	RewardTypeLootbox  = "lootbox"
)

// A typo'd currency id would mint a wallet key no client reads.
var walletCurrencies = map[string]bool{"gold": true, "gems": true, "treats": true}

// Reward is the one grant unit shared by IAP bundles and level trees, so both paths grant and revoke identically.
// Type is "currency", "lootbox", or an item category accepted by NormalizeItemCategory.
type Reward struct {
	Type   string `json:"type"`
	ID     string `json:"id,omitempty"`      // currency key or lootbox tier
	ItemID uint32 `json:"item_id,omitempty"` // item rewards only
	Amount int    `json:"amount,omitempty"`  // currency amount or lootbox count
}

func validateReward(r Reward) error {
	switch r.Type {
	case RewardTypeCurrency:
		if !walletCurrencies[r.ID] || r.Amount <= 0 {
			return fmt.Errorf("currency reward needs a wallet currency and positive amount: %+v", r)
		}
	case RewardTypeLootbox:
		if _, ok := GetLootboxTier(r.ID); !ok || r.Amount <= 0 {
			return fmt.Errorf("lootbox reward needs a known tier and positive amount: %+v", r)
		}
	default:
		spec, ok := NormalizeItemCategory(r.Type)
		if !ok {
			return fmt.Errorf("unknown reward type %q", r.Type)
		}
		if !ValidateItemExists(spec.StorageKey, r.ItemID) {
			return fmt.Errorf("reward references missing %s %d", spec.SingularType, r.ItemID)
		}
	}
	return nil
}

// PrepareGrant stages rewards into pending (wallet, lootboxes) and mutator (items); the caller compiles the mutator
// and commits. A non-nil payload receives the player-facing delta.
func PrepareGrant(userID string, rewards []Reward, action, ref, lootboxSource string, pending *PendingWrites, mutator *InventoryMutator, payload *notify.RewardPayload) error {
	for _, r := range rewards {
		switch r.Type {
		case RewardTypeCurrency:
			// Staged once below as an aggregate, so the ledger gets one entry per grant.
		case RewardTypeLootbox:
			for i := 0; i < r.Amount; i++ {
				box, write, err := PrepareCreateLootbox(userID, r.ID)
				if err != nil {
					return err
				}
				pending.AddStorageWrite(write)
				if payload != nil {
					payload.Lootboxes = append(payload.Lootboxes, notify.LootboxGrant{ID: box.ID, Tier: box.Tier, Source: lootboxSource})
				}
			}
		default:
			spec, ok := NormalizeItemCategory(r.Type)
			if !ok {
				return errors.ErrInvalidConfig
			}
			mutator.AddItem(spec.StorageKey, r.ItemID)
			if payload != nil {
				if payload.Inventory == nil {
					payload.Inventory = &notify.InventoryDelta{}
				}
				payload.Inventory.Items = append(payload.Inventory.Items, notify.ItemGrant{ID: r.ItemID, Type: spec.SingularType})
			}
		}
	}

	if wallet := CurrencyTotals(rewards); len(wallet) > 0 {
		pending.AddWalletUpdateWithContext(userID, wallet, action, ref)
		if payload != nil {
			if payload.Wallet == nil {
				payload.Wallet = &notify.WalletDelta{}
			}
			payload.Wallet.Gold += int(wallet["gold"])
			payload.Wallet.Gems += int(wallet["gems"])
			payload.Wallet.Treats += int(wallet["treats"])
		}
	}
	return nil
}

// The single currency sum for both grant and refund, so a refund takes back exactly what the grant gave.
// Lootboxes are not clawed back: once opened their contents are already spent.
func CurrencyTotals(rewards []Reward) map[string]int64 {
	out := make(map[string]int64)
	for _, r := range rewards {
		if r.Type == RewardTypeCurrency {
			out[r.ID] += int64(r.Amount)
		}
	}
	return out
}

// Unknown keys fail boot: a config field the server can't read is a reward nobody receives.
func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func GetLootboxTier(tier string) (LootboxTierDef, bool) {
	if shopConfig == nil {
		return LootboxTierDef{}, false
	}
	def, ok := shopConfig.LootboxTiers[tier]
	return def, ok
}

// Runs after both game data and shop config load. Every cross-reference must resolve, so a bad sync fails boot
// (and the sync script's test gate) instead of granting nothing in production.
func validateRewardConfig() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	item := func(where, category string, id uint32) {
		spec, ok := NormalizeItemCategory(category)
		if !ok {
			fail("%s: unknown item type %q", where, category)
		} else if !ValidateItemExists(spec.StorageKey, id) {
			fail("%s: missing %s %d", where, spec.SingularType, id)
		} else if !itemEnabled(spec.StorageKey, id) {
			fail("%s: %s %d is disabled", where, spec.SingularType, id)
		}
	}
	tier := func(where, name string) {
		if _, ok := GetLootboxTier(name); !ok {
			fail("%s: unknown lootbox tier %q", where, name)
		}
	}

	for _, p := range shopConfig.IAPProducts {
		for _, r := range p.Rewards {
			if err := validateReward(r); err != nil {
				fail("iap %s: %w", p.ProductID, err)
			} else if _, isItem := NormalizeItemCategory(r.Type); isItem && p.Active() {
				item("iap "+p.ProductID, r.Type, r.ItemID)
			}
		}
	}
	for pool, entries := range shopConfig.ItemPools {
		for _, e := range entries {
			item("item_pools."+pool, e.Type, e.ID)
		}
	}
	for name, def := range shopConfig.LootboxTiers {
		for _, ref := range def.DropTable.ItemPools {
			if _, ok := shopConfig.ItemPools[ref.Pool]; !ok {
				fail("lootbox tier %s: unknown pool %q", name, ref.Pool)
			}
		}
	}
	for _, si := range shopConfig.ShopItems {
		switch {
		case si.Pool != "":
			if _, ok := shopConfig.ItemPools[si.Pool]; !ok {
				fail("shop item: unknown pool %q", si.Pool)
			}
		case si.Type == RewardTypeLootbox:
			tier("shop item", si.Tier)
		default:
			item("shop item", si.Type, si.ItemID)
		}
	}

	sp := GetStarterPack()
	for category, ids := range map[string][]uint32{"pet": sp.Pets, "class": sp.Classes, "background": sp.Backgrounds, "piece_style": sp.PieceStyles} {
		for _, id := range ids {
			item("starter_pack", category, id)
		}
	}
	if eco := GetEconomyConfig(); eco != nil && eco.DailyMatchesWarmupLootboxTier != "" {
		tier("economy.daily_matches_warmup_lootbox_tier", eco.DailyMatchesWarmupLootboxTier)
	}
	tier("token exchange", tokenExchangeLootboxTier)

	type character struct {
		where                              string
		tree, health, attack               string
		pets, classes, backgrounds, styles []uint32
	}
	var chars []character
	for id, p := range GameData.Pets {
		chars = append(chars, character{fmt.Sprintf("pet %d", id), p.LevelTreeName, p.HealthCurveID, p.AttackCurveID, p.PetIDs, p.ClassIDs, p.BackgroundIDs, p.StyleIDs})
	}
	for id, c := range GameData.Classes {
		chars = append(chars, character{fmt.Sprintf("class %d", id), c.LevelTreeName, c.HealthCurveID, c.AttackCurveID, c.PetIDs, c.ClassIDs, c.BackgroundIDs, c.StyleIDs})
	}
	for _, c := range chars {
		if _, ok := GameData.LevelTrees[c.tree]; !ok {
			fail("%s: unknown level tree %q", c.where, c.tree)
		}
		for _, curve := range []string{c.health, c.attack} {
			if _, ok := GameData.StatCurves[curve]; !ok {
				fail("%s: unknown stat curve %q", c.where, curve)
			}
		}
		for category, ids := range map[string][]uint32{"pet": c.pets, "class": c.classes, "background": c.backgrounds, "piece_style": c.styles} {
			for _, id := range ids {
				item(c.where, category, id)
			}
		}
	}

	for name, t := range GameData.LevelTrees {
		for lvl, r := range t.Rewards {
			if r.Lootbox != "" {
				tier(fmt.Sprintf("level tree %s level %s", name, lvl), r.Lootbox)
			}
		}
	}
	return stderrors.Join(errs...)
}

// is_enabled is authored on the client; a disabled item any free or paid source still grants is a config error.
func itemEnabled(storageKey string, id uint32) bool {
	switch storageKey {
	case storageKeyPet:
		return GameData.Pets[id].IsEnabled
	case storageKeyClass:
		return GameData.Classes[id].IsEnabled
	case storageKeyBackground:
		return GameData.Backgrounds[id].IsEnabled
	case storageKeyPieceStyle:
		return GameData.PieceStyles[id].IsEnabled
	}
	return true
}
