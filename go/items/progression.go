package items

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"block-server/errors"

	"github.com/heroiclabs/nakama-common/runtime"
)

// Core progression operations

// ReadItemLevel is the read-only counterpart of GetItemProgression, which creates the record when none exists: callers on
// read paths (the shop catalog) must not write. A missing or unreadable record reads as level 1.
func ReadItemLevel(ctx context.Context, nk runtime.NakamaModule, userID string, keyPrefix string, itemID uint32) int {
	objects, err := nk.StorageRead(ctx, []*runtime.StorageRead{{
		Collection: storageCollectionProgression,
		Key:        fmt.Sprintf("%s%d", keyPrefix, itemID),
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

func GetItemProgression(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger,
	userID string, keyPrefix string, itemID uint32) (*ItemProgression, error) {
	key := fmt.Sprintf("%s%d", keyPrefix, itemID)
	objects, err := nk.StorageRead(ctx, []*runtime.StorageRead{
		{
			Collection: storageCollectionProgression,
			Key:        key,
			UserID:     userID,
		},
	})
	if err != nil {
		return nil, err
	}

	if len(objects) == 0 {
		return InitializeProgression(ctx, nk, logger, userID, keyPrefix, itemID)
	}

	prog, err := UnmarshalJSON[ItemProgression](objects[0].Value)
	if err != nil {
		return nil, fmt.Errorf("progression load: %w", err)
	}
	prog.Version = objects[0].Version
	return prog, nil
}

func SaveItemProgression(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, userID string, progressionKey string, itemID uint32, prog *ItemProgression) error {

	key := progressionKey + strconv.Itoa(int(itemID))

	value, err := json.Marshal(prog)
	if err != nil {
		logger.Error("error saving item progression %v", err)
		return errors.ErrMarshal
	}

	acks, err := nk.StorageWrite(ctx, []*runtime.StorageWrite{
		{
			Collection:      storageCollectionProgression,
			Key:             key,
			UserID:          userID,
			Value:           string(value),
			Version:         prog.Version,
			PermissionRead:  2,
			PermissionWrite: 0,
		},
	})
	
	if err == nil && len(acks) > 0 {
		prog.Version = acks[0].Version // Hydrate the struct with the real DB hash
	}
	
	return err
}

// Reads progression, applies update func, and returns a storage write.
// Does not commit; caller must collect and execute via MultiUpdate.
func PrepareProgressionUpdate(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger,
	userID string, progressionKey string, itemID uint32, updateFunc func(*ItemProgression) error) (*ItemProgression, *runtime.StorageWrite, error) {

	prog, err := GetItemProgression(ctx, nk, logger, userID, progressionKey, itemID)
	if err != nil {
		LogWithUser(ctx, logger, "error", "Failed to read progression for prepare", map[string]interface{}{
			"error":          err,
			"progressionKey": progressionKey,
			"itemID":         itemID,
		})
		return nil, nil, err
	}

	oldValue, _ := json.Marshal(prog)

	if err := updateFunc(prog); err != nil {
		LogWithUser(ctx, logger, "error", "Failed to apply progression update", map[string]interface{}{
			"error":          err,
			"progressionKey": progressionKey,
			"itemID":         itemID,
		})
		return nil, nil, err
	}

	value, err := json.Marshal(prog)
	if string(oldValue) == string(value) {
		return prog, nil, nil
	}

	key := progressionKey + strconv.Itoa(int(itemID))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal progression: %w", err)
	}

	write := &runtime.StorageWrite{
		Collection:      storageCollectionProgression,
		Key:             key,
		UserID:          userID,
		Value:           string(value),
		Version:         prog.Version, // OCC version for atomic update
		PermissionRead:  2,
		PermissionWrite: 0,
	}

	return prog, write, nil
}

// Progression Initialization

func InitializeProgression(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, userID string, progressionKey string, itemID uint32) (*ItemProgression, error) {
	category := storageKeyClass
	if progressionKey == ProgressionKeyPet {
		category = storageKeyPet
	}
	
	treeName, _ := GetLevelTreeName(category, itemID)
	
	prog := DefaultProgression(treeName)
	if err := SaveItemProgression(ctx, nk, logger, userID, progressionKey, itemID, prog); err != nil {
		return nil, err
	}
	return prog, nil
}

// Initializes multiple progression records atomically.
// Precondition: Caller has verified all item IDs via ValidateItemExists.
func BatchInitializeProgression(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, userID string, progressionRecords []struct {
	ProgressionKey string
	ItemID         uint32
}) error {
	if len(progressionRecords) == 0 {
		return nil
	}

	writes := make([]*runtime.StorageWrite, 0, len(progressionRecords))

	for _, record := range progressionRecords {
		key := record.ProgressionKey + strconv.Itoa(int(record.ItemID))
		
		category := storageKeyClass
		if record.ProgressionKey == ProgressionKeyPet {
			category = storageKeyPet
		}
		
		treeName, _ := GetLevelTreeName(category, record.ItemID)
		defaultProg := DefaultProgression(treeName)

		value, err := json.Marshal(defaultProg)
		if err != nil {
			logVerificationIssue(ctx, logger, "error",
				fmt.Sprintf("Failed to marshal progression for batch initialization"),
				"", record.ItemID, userID, "batch_marshal", err)
			return fmt.Errorf("failed to marshal progression for item %d: %w", record.ItemID, err)
		}

		writes = append(writes, &runtime.StorageWrite{
			Collection:      storageCollectionProgression,
			Key:             key,
			UserID:          userID,
			Value:           string(value),
			Version:         "*", // OCC insert lock
			PermissionRead:  2,
			PermissionWrite: 0,
		})
	}

	// Single atomic batch write ensures all progression records are created consistently
	_, err := nk.StorageWrite(ctx, writes)
	if err != nil {
		logVerificationIssue(ctx, logger, "error",
			fmt.Sprintf("Failed to write batch progression records"),
			"", 0, userID, "batch_write", err)
		return fmt.Errorf("batch progression write failed: %w", err)
	}

	return nil
}

// Progression Verification System

type ProgressionVerificationReport struct {
	PetRepairs       map[uint32]string `json:"pet_repairs"`
	ClassRepairs     map[uint32]string `json:"class_repairs"`
	TotalFixed       int               `json:"total_fixed"`
	VerificationTime time.Time         `json:"verification_time"`
}

// Verification logging helpers

func logVerificationIssue(ctx context.Context, logger runtime.Logger, level, message, itemType string,
	itemID uint32, userID string, repairAction string, err error) {
	fields := map[string]interface{}{
		"user_id":   userID,
		"item_type": itemType,
		"item_id":   itemID,
		"action":    repairAction,
	}
	if err != nil {
		fields["error"] = err.Error()
	}
	LogWithUser(ctx, logger, level, message, fields)
}

func VerifyAndFixUserProgression(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, userID string) (*ProgressionVerificationReport, error) {
	report := &ProgressionVerificationReport{
		PetRepairs:       make(map[uint32]string),
		ClassRepairs:     make(map[uint32]string),
		VerificationTime: time.Now(),
	}

	inventory, err := GetUserInventory(ctx, nk, logger, userID)
	if err != nil {
		return nil, fmt.Errorf("failed to get user inventory: %w", err)
	}

	existingProgression, err := GetUserProgression(ctx, nk, logger, userID)
	if err != nil {
		return nil, fmt.Errorf("failed to get user progression: %w", err)
	}

	petFixes, err := verifyAndFixItemProgression(ctx, nk, logger, userID, storageKeyPet, inventory.Pets, existingProgression.Pets, ProgressionKeyPet, inventory)
	if err != nil {
		logVerificationIssue(ctx, logger, "error", "Failed to verify pet progression",
			"pet", 0, userID, "verify_pet_progression", err)
	} else {
		report.PetRepairs = petFixes
	}

	classFixes, err := verifyAndFixItemProgression(ctx, nk, logger, userID, storageKeyClass, inventory.Classes, existingProgression.Classes, ProgressionKeyClass, inventory)
	if err != nil {
		logVerificationIssue(ctx, logger, "error", "Failed to verify class progression",
			"class", 0, userID, "verify_class_progression", err)
	} else {
		report.ClassRepairs = classFixes
	}

	report.TotalFixed = len(report.PetRepairs) + len(report.ClassRepairs)

	if report.TotalFixed > 0 {
		LogWithUser(ctx, logger, "info", "Progression verification completed with repairs", map[string]interface{}{
			"user_id":       userID,
			"total_fixed":   report.TotalFixed,
			"pet_repairs":   len(report.PetRepairs),
			"class_repairs": len(report.ClassRepairs),
		})
	} else {
		LogWithUser(ctx, logger, "debug", "Progression verification completed - no issues found", map[string]interface{}{
			"user_id": userID,
		})
	}

	return report, nil
}

func verifyAndFixItemProgression(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, userID string,
	itemType string, inventoryItems []uint32, existingProgression map[uint32]ItemProgression, progressionKeyPrefix string, inventory *InventoryResponse) (map[uint32]string, error) {

	repairs := make(map[uint32]string)
	if inventory == nil {
		inventory = &InventoryResponse{}
	}
	var progressionRecords []struct {
		ProgressionKey string
		ItemID         uint32
	}

	ownedPets := make(map[uint32]struct{}, len(inventory.Pets))
	for _, id := range inventory.Pets {
		ownedPets[id] = struct{}{}
	}
	ownedClasses := make(map[uint32]struct{}, len(inventory.Classes))
	for _, id := range inventory.Classes {
		ownedClasses[id] = struct{}{}
	}
	ownedBackgrounds := make(map[uint32]struct{}, len(inventory.Backgrounds))
	for _, id := range inventory.Backgrounds {
		ownedBackgrounds[id] = struct{}{}
	}
	ownedStyles := make(map[uint32]struct{}, len(inventory.PieceStyles))
	for _, id := range inventory.PieceStyles {
		ownedStyles[id] = struct{}{}
	}

	for _, itemID := range inventoryItems {
		if _, exists := existingProgression[itemID]; !exists {
			if !ValidateItemExists(itemType, itemID) {
				// Remove invalid item from inventory
				if err := RemoveItemFromInventory(ctx, nk, logger, userID, itemType, itemID); err != nil {
					logVerificationIssue(ctx, logger, "error",
						fmt.Sprintf("Failed to remove invalid %s ID %d", itemType, itemID),
						itemType, itemID, userID, "remove_invalid_item", err)
					repairs[itemID] = "failed_to_remove"
				} else {
					logVerificationIssue(ctx, logger, "warn",
						fmt.Sprintf("Removed invalid %s ID %d from inventory", itemType, itemID),
						itemType, itemID, userID, "removed_invalid_item", nil)
					repairs[itemID] = "removed_invalid_item"
				}
				continue
			}

			var progressionKey string
			switch itemType {
			case storageKeyPet:
				progressionKey = ProgressionKeyPet
			case storageKeyClass:
				progressionKey = ProgressionKeyClass
			default:
				repairs[itemID] = "unsupported_item_type"
				continue
			}

			progressionRecords = append(progressionRecords, struct {
				ProgressionKey string
				ItemID         uint32
			}{
				ProgressionKey: progressionKey,
				ItemID:         itemID,
			})
		} else {
			// Existing progression. Run JIT migration to TierStates and verify historical mapping integrity.
			prog := existingProgression[itemID]
			treeName, err := GetLevelTreeName(itemType, itemID)
			if err != nil {
				continue
			}
			tree, exists := GetLevelTree(treeName)
			if !exists {
				continue
			}

			indexMap := BuildRewardIndexMap(treeName)
			needsSave := false

			if len(prog.UnclaimedRewards) > 0 || prog.TierStates == nil {
				if prog.TierStates == nil {
					prog.TierStates = make(map[string]TierState)
				}

				unclaimedSet := make(map[int]bool)
				for _, lvl := range prog.UnclaimedRewards {
					unclaimedSet[lvl] = true
				}

				for lvl := 1; lvl <= prog.Level; lvl++ {
					lvlStr := strconv.Itoa(lvl)
					if _, hasReward := tree.Rewards[lvlStr]; !hasReward {
						continue
					}

					if unclaimedSet[lvl] {
						prog.TierStates[lvlStr] = TierState{Status: "unclaimed"}
					} else {
						if _, exists := prog.TierStates[lvlStr]; !exists {
							if lvl == 1 && prog.Exp == 0 {
								prog.TierStates[lvlStr] = TierState{Status: "unclaimed"}
							} else {
								prog.TierStates[lvlStr] = TierState{Status: "claimed"}
							}
						}
					}
				}

				prog.UnclaimedRewards = nil
				needsSave = true
			}

			// Validate "claimed" tiers actually have their abilities unlocked
			unlockedAbilities := make(map[int32]bool)
			for _, idx := range prog.UnlockedAbilityIndices {
				unlockedAbilities[int32(idx)] = true
			}

			unlockedSprites := make(map[uint32]bool)
			for _, idx := range prog.UnlockedSpriteIndices {
				unlockedSprites[uint32(idx)] = true
			}

			for lvl := 1; lvl <= prog.Level; lvl++ {
				lvlStr := strconv.Itoa(lvl)
				rewardData, hasReward := tree.Rewards[lvlStr]
				if !hasReward {
					continue
				}

				state, hasState := prog.TierStates[lvlStr]
				if !hasState {
					// Level surpassed but no tier state recorded; materialize as unclaimed
					prog.TierStates[lvlStr] = TierState{
						Status:     "unclaimed",
						UnlockedAt: time.Now().UnixMilli(),
					}
					needsSave = true
					continue
				}

				if state.Status == "unclaimed" {
					continue
				}

				indices := indexMap[lvl]
				missingReward := false

				if rewardData.Abilities != "" && indices.AbilityIndex >= 0 {
					if !unlockedAbilities[int32(indices.AbilityIndex)] {
						missingReward = true
					}
				}

				if rewardData.Sprites != "" && indices.SpriteIndex >= 0 {
					if !unlockedSprites[uint32(indices.SpriteIndex)] {
						missingReward = true
					}
				}

				// Symmetrically audit non-fungible inventory unlocks
				checkMissingItem := func(rewardStr, rType string, owned map[uint32]struct{}) bool {
					if rewardStr == "" {
						return false
					}
					val, err := ParseUint32Safely(rewardStr, logger)
					if err != nil || val == 0 {
						return false
					}
					for _, id := range GetRewardItemIDs(itemType, itemID, rType, val) {
						if _, exists := owned[id]; !exists {
							return true
						}
					}
					return false
				}

				if checkMissingItem(rewardData.Pets, "pets", ownedPets) ||
					checkMissingItem(rewardData.Classes, "classes", ownedClasses) ||
					checkMissingItem(rewardData.Backgrounds, "backgrounds", ownedBackgrounds) ||
					checkMissingItem(rewardData.PieceStyles, "piece_styles", ownedStyles) {
					missingReward = true
				}

				if missingReward {
					prog.TierStates[lvlStr] = TierState{
						Status:     "unclaimed",
						UnlockedAt: time.Now().UnixMilli(),
					}
					needsSave = true
				}
			}

			if needsSave {
				if err := SaveItemProgression(ctx, nk, logger, userID, progressionKeyPrefix, itemID, &prog); err != nil {
					repairs[itemID] = "failed_to_repair_missing_unlocks"
				} else {
					repairs[itemID] = "restored_missing_unclaimed_tiers"
					logVerificationIssue(ctx, logger, "info",
						fmt.Sprintf("Restored missing unclaimed tiers for %s ID %d", itemType, itemID),
						itemType, itemID, userID, "restored_unclaimed_tiers", nil)
				}
			}
		}
	}

	// Use optimized batch operation to create all missing progression records efficiently
	if len(progressionRecords) > 0 {
		if err := BatchInitializeProgression(ctx, nk, logger, userID, progressionRecords); err != nil {
			logVerificationIssue(ctx, logger, "error",
				fmt.Sprintf("Failed to initialize missing progression records for %s", itemType),
				itemType, 0, userID, "batch_initialize_progression", err)

			// Mark all records as failed for verification tracking and error analysis
			for _, record := range progressionRecords {
				repairs[record.ItemID] = fmt.Sprintf("failed_to_initialize: %v", err)
			}
		} else {
			// Mark all records as successfully initialized for verification tracking
			for _, record := range progressionRecords {
				repairs[record.ItemID] = "initialized_missing_progression"
				logVerificationIssue(ctx, logger, "info",
					fmt.Sprintf("Initialized missing progression record for %s ID %d", itemType, record.ItemID),
					itemType, record.ItemID, userID, "progression_initialized", nil)
			}
		}
	}

	return repairs, nil
}
