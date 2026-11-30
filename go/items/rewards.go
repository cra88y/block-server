package items

import (
	"context"
	stderrors "errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"block-server/errors"
	"block-server/notify"

	"github.com/heroiclabs/nakama-common/runtime"
)

// Category constants — distinct from storage keys (storageKeyPet="pets", storageKeyClass="classes").
const (
	CategoryPet   = "pet"
	CategoryClass = "class"
)

// RewardIndices maps a level to its ability and sprite pool indices.
type RewardIndices struct {
	AbilityIndex int
	SpriteIndex  int
}

// Pre-computes which pool index each level's reward maps to.
// Abilities and sprites are tracked independently starting at index 1.
func BuildRewardIndexMap(treeName string) map[int]RewardIndices {
	tree, exists := GetLevelTree(treeName)
	if !exists {
		return nil
	}

	// Collect and sort all rewarded levels from the Rewards map
	var levels []int
	for k := range tree.Rewards {
		level, err := strconv.Atoi(k)
		if err == nil {
			levels = append(levels, level)
		}
	}
	sort.Ints(levels)

	abilityPos, spritePos := 0, 0
	result := make(map[int]RewardIndices)

	for _, level := range levels {
		reward := tree.Rewards[strconv.Itoa(level)]
		aIdx, sIdx := -1, -1

		if reward.Abilities != "" {
			aIdx = abilityPos + 1 // +1 because index 0 is pre-granted
			abilityPos++
		}
		if reward.Sprites != "" {
			sIdx = spritePos + 1 // +1 because index 0 is pre-granted
			spritePos++
		}

		result[level] = RewardIndices{AbilityIndex: aIdx, SpriteIndex: sIdx}
	}

	return result
}

// Prepares all rewards for a specific level without committing.
// Returns *PendingWrites to be merged and committed via MultiUpdate.
func PrepareLevelRewards(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, userID string, treeName string, level int, itemType string, itemID uint32, mutator *InventoryMutator) (*PendingWrites, RewardMutations, error) {
	mutations := RewardMutations{
		GrantedAbilities: make([]int32, 0),
		GrantedSprites:   make([]uint32, 0),
	}

	tree, exists := GetLevelTree(treeName)
	if !exists {
		return nil, mutations, errors.ErrInvalidLevelTree
	}
	rewardData, exists := tree.Rewards[strconv.Itoa(level)]
	if !exists {
		return nil, mutations, nil
	}
	if !ValidateItemExists(itemType, itemID) {
		LogWarn(ctx, logger, "Invalid item ID for level rewards")
		return nil, mutations, errors.ErrInvalidItemID
	}

	grants, err := resolveLevelGrants(rewardData, itemType, itemID)
	if err != nil {
		return nil, mutations, errors.ErrParse
	}

	// Abilities and sprites are positional unlocks on the character, not grants; the index map assigns each level its slot.
	indices := BuildRewardIndexMap(treeName)[level]
	maxAbilities, maxSprites := positionalPoolSizes(itemType, itemID)
	if rewardData.Abilities != "" && indices.AbilityIndex >= 0 && indices.AbilityIndex < maxAbilities {
		mutations.GrantedAbilities = append(mutations.GrantedAbilities, int32(indices.AbilityIndex))
	}
	if rewardData.Sprites != "" && indices.SpriteIndex >= 0 && indices.SpriteIndex < maxSprites {
		mutations.GrantedSprites = append(mutations.GrantedSprites, uint32(indices.SpriteIndex))
	}

	pending := NewPendingWrites()
	payload := notify.NewRewardPayload("level_up")
	if err := PrepareGrant(userID, grants, "track_payout", fmt.Sprintf("%s_%d", itemType, itemID), "level_up", pending, mutator, payload); err != nil {
		LogError(ctx, logger, "Reward prepare failed", err)
		return nil, mutations, err
	}
	if payload.Wallet != nil || payload.Inventory != nil || len(payload.Lootboxes) > 0 {
		pending.Payload = payload
	}
	return pending, mutations, nil
}

// Converts a tree entry into the shared Reward list. Item counts are relative: the first N of this character's list.
func resolveLevelGrants(r LevelTreeReward, itemType string, itemID uint32) ([]Reward, error) {
	var grants []Reward
	for currency, raw := range map[string]string{"gold": r.Gold, "gems": r.Gems, "treats": r.Treats} {
		if raw == "" {
			continue
		}
		val, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			return nil, err
		}
		if val > 0 {
			grants = append(grants, Reward{Type: RewardTypeCurrency, ID: currency, Amount: int(val)})
		}
	}
	if r.Lootbox != "" {
		grants = append(grants, Reward{Type: RewardTypeLootbox, ID: r.Lootbox, Amount: 1})
	}
	for key, raw := range map[string]string{"backgrounds": r.Backgrounds, "piece_styles": r.PieceStyles, "pets": r.Pets, "classes": r.Classes} {
		if raw == "" {
			continue
		}
		count, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			return nil, err
		}
		for _, id := range GetRewardItemIDs(itemType, itemID, key, uint32(count)) {
			grants = append(grants, Reward{Type: key, ItemID: id})
		}
	}
	return grants, nil
}

func positionalPoolSizes(itemType string, itemID uint32) (abilities, sprites int) {
	switch itemType {
	case CategoryPet, storageKeyPet:
		if pet, ok := GetPet(itemID); ok {
			return len(pet.AbilityIDs), pet.SpriteCount
		}
	case CategoryClass, storageKeyClass:
		if class, ok := GetClass(itemID); ok {
			return len(class.AbilityIDs), class.SpriteCount
		}
	}
	return 0, 0
}

// Calculates XP and level gains. Returns pending writes for progression and level rewards.
// Does not commit; caller must execute via MultiUpdate.
func PrepareExperience(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, userID string, itemType string, itemID uint32, exp uint32) (newLevel int, pending *PendingWrites, err error) {
	pending = NewPendingWrites()

	// Input validation
	if exp == 0 {
		LogInfo(ctx, logger, "Zero experience provided, skipping update")
		return 0, pending, nil
	}
	if exp > 1000000 {
		LogWarn(ctx, logger, "Unusually large experience value provided")
		return 0, nil, errors.ErrInvalidExperience
	}

	if !ValidateItemExists(itemType, itemID) {
		return 0, nil, errors.ErrInvalidItemID
	}

	treeName, err := GetLevelTreeName(itemType, itemID)
	if err != nil {
		LogError(ctx, logger, "Invalid item configuration", err)
		return 0, nil, errors.ErrInvalidConfig
	}

	var progressionKey string
	switch itemType {
	case storageKeyPet:
		progressionKey = ProgressionKeyPet
	case storageKeyClass:
		progressionKey = ProgressionKeyClass
	default:
		return 0, nil, errors.ErrInvalidItemType
	}

	var resultLevel int
	var deltaMap map[string]notify.TierState

	// Prepare progression update
	prog, progWrite, err := PrepareProgressionUpdate(ctx, nk, logger, userID, progressionKey, itemID, func(prog *ItemProgression) error {
		newExp := prog.Exp + int(exp)

		// Integer overflow protection
		if newExp < prog.Exp {
			newExp = 1<<31 - 1 // math.MaxInt32
		}

		tree, exists := GetLevelTree(treeName)
		if !exists {
			return errors.ErrInvalidLevelTree
		}

		// Cap experience at max level threshold
		maxExp := tree.LevelThresholds[tree.MaxLevel]
		if newExp > maxExp {
			newExp = maxExp
		}

		prog.Exp = newExp

		calculatedLevel, err := CalculateLevel(treeName, prog.Exp)
		if err != nil {
			return err
		}

		// Ensure level doesn't exceed maximum
		if calculatedLevel > tree.MaxLevel {
			calculatedLevel = tree.MaxLevel
			prog.Exp = maxExp
		}

		if calculatedLevel > prog.Level {
			deltaMap = make(map[string]notify.TierState)
			for lvl := prog.Level + 1; lvl <= calculatedLevel; lvl++ {
				lvlStr := strconv.Itoa(lvl)
				if _, hasReward := tree.Rewards[lvlStr]; hasReward {
					if prog.TierStates == nil {
						prog.TierStates = make(map[string]TierState)
					}
					now := time.Now().UnixMilli()
					prog.TierStates[lvlStr] = TierState{Status: "unclaimed", UnlockedAt: now}
					deltaMap[lvlStr] = notify.TierState{Status: "unclaimed", UnlockedAt: now}
				}
			}

			prog.Level = calculatedLevel
			resultLevel = calculatedLevel
		}

		return nil
	})

	if err != nil {
		return 0, nil, err
	}

	if progWrite != nil {
		pending.AddStorageWrite(progWrite)
	}

	// Add final level to payload
	if resultLevel > 0 {
		if pending.Payload == nil {
			pending.Payload = notify.NewRewardPayload("level_up")
		}
		if pending.Payload.Progression == nil {
			pending.Payload.Progression = &notify.ProgressionDelta{}
		}
		pending.Payload.Progression.XpGranted = notify.IntPtr(int(exp))

		switch itemType {
		case storageKeyPet:
			pending.Payload.Progression.NewPetLevel = notify.IntPtr(resultLevel)
		case storageKeyClass:
			pending.Payload.Progression.NewClassLevel = notify.IntPtr(resultLevel)
		}

		if len(deltaMap) > 0 {
			pending.Payload.Progression.UpdatedTierStates = deltaMap
		}
	} else if prog != nil {
		// Even if no level-up, still report XP granted
		if pending.Payload == nil {
			pending.Payload = notify.NewRewardPayload("xp_grant")
		}
		if pending.Payload.Progression == nil {
			pending.Payload.Progression = &notify.ProgressionDelta{}
		}
		pending.Payload.Progression.XpGranted = notify.IntPtr(int(exp))
	}

	return resultLevel, pending, nil
}

// CommitPendingWrites executes all pending writes atomically via MultiUpdate.
func CommitPendingWrites(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, pending *PendingWrites) error {
	if pending == nil || pending.IsEmpty() {
		return nil
	}

	_, walletResults, err := nk.MultiUpdate(ctx, nil, pending.StorageWrites, nil, pending.WalletUpdates, true)
	if err != nil {
		var negErr *runtime.WalletNegativeError
		if !stderrors.As(err, &negErr) {
			LogCriticalAlert(ctx, logger, "MultiUpdate commit failed", err, map[string]interface{}{
				"reason": "multi_update_failure",
			})
		}
		return fmt.Errorf("atomic commit failed: %w", err)
	}

	// Index post-commit wallet balances by user and currency for self-healing ledger snapshots
	resultingBalances := make(map[string]map[string]int64, len(walletResults))
	for _, wr := range walletResults {
		if wr != nil && wr.Updated != nil {
			resultingBalances[wr.UserID] = wr.Updated
		}
	}

	for _, t := range pending.Telemetry {
		if t.EventType == "item_acquired" {
			EmitServerTelemetry(logger, t.UserID, "item_acquired", map[string]interface{}{
				"category": t.Action,
				"item_id":  t.ItemID,
			})
			continue
		}

		eventType := t.EventType
		amount := t.Amount
		if eventType == "" {
			if amount < 0 {
				eventType = "currency_spent"
				amount = -amount
			} else {
				eventType = "currency_gained"
			}
		}

		payload := map[string]interface{}{
			"currency": t.Currency,
			"amount":   amount,
			"source":   t.Source,
			"sink":     t.Sink,
		}
		if t.Action != "" {
			payload["action"] = t.Action
		}
		if t.ItemID != "" {
			payload["item_id"] = t.ItemID
		}
		if userWallets, ok := resultingBalances[t.UserID]; ok {
			if bal, hasBal := userWallets[t.Currency]; hasBal {
				payload["resulting_balance"] = bal
			}
		}

		EmitServerTelemetry(logger, t.UserID, eventType, payload)
	}

	return nil
}

func GetRewardItemIDs(itemType string, itemID uint32, rewardType string, amount uint32) []uint32 {
	var ids []uint32

	switch itemType {
	case CategoryPet, storageKeyPet:
		if pet, exists := GetPet(uint32(itemID)); exists {
			switch rewardType {
			case "backgrounds":
				ids = pet.BackgroundIDs
			case "piece_styles":
				ids = pet.StyleIDs
			case "pets":
				ids = pet.PetIDs
			case "classes":
				ids = pet.ClassIDs
			}
		}
	case CategoryClass, storageKeyClass:
		if class, exists := GetClass(uint32(itemID)); exists {
			switch rewardType {
			case "backgrounds":
				ids = class.BackgroundIDs
			case "piece_styles":
				ids = class.StyleIDs
			case "pets":
				ids = class.PetIDs
			case "classes":
				ids = class.ClassIDs
			}
		}
	}
	if ids == nil {
		return []uint32{}
	}
	if len(ids) > int(amount) {
		return ids[:amount]
	}

	return ids
}
