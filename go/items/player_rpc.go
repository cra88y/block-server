package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"block-server/errors"
	"block-server/notify"

	"github.com/heroiclabs/nakama-common/runtime"
)

func RpcCompleteOnboarding(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		return "", errors.ErrNoUserIdFound
	}

	account, err := nk.AccountGetId(ctx, userID)
	if err != nil {
		return "", err
	}

	var metadata map[string]interface{}
	if err := json.Unmarshal([]byte(account.User.Metadata), &metadata); err != nil {
		metadata = make(map[string]interface{})
	}

	if val, ok := metadata[metaKeyHasCompletedOnboarding]; ok {
		if completed, ok := val.(bool); ok && completed {
			return `{"success": true, "message": "Already completed"}`, nil
		}
	}

	metadata[metaKeyHasCompletedOnboarding] = true
	if err := nk.AccountUpdateId(ctx, userID, "", metadata, "", "", "", "", ""); err != nil {
		return "", err
	}

	pending := NewPendingWrites()

	lootbox, lootboxWrite, err := PrepareCreateLootbox(userID, "standard")
	if err == nil {
		pending.AddStorageWrite(lootboxWrite)
		if pending.Payload == nil {
			pending.Payload = notify.NewRewardPayload("onboarding")
		}
		pending.Payload.Lootboxes = append(pending.Payload.Lootboxes, notify.LootboxGrant{
			ID:   lootbox.ID,
			Tier: lootbox.Tier,
		})
	}

	if err := CommitPendingWrites(ctx, nk, logger, pending); err != nil {
		return "", err
	}

	// Emit authoritative onboarding_completed telemetry
	EmitServerTelemetry(logger, userID, "onboarding_completed", map[string]interface{}{
		"source": "rpc",
	})

	resp, _ := json.Marshal(pending.Payload)
	return string(resp), nil
}

func RpcGetEquipment(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for get equipment")
		return "", errors.ErrNoUserIdFound
	}

	pack := GetStarterPack()
	equipped := EquipmentResponse{
		Pet:        pack.DefaultPet(),
		Class:      pack.DefaultClass(),
		Background: pack.DefaultBackground(),
		PieceStyle: pack.DefaultPieceStyle(),
	}

	reads := []*runtime.StorageRead{
		{Collection: storageCollectionEquipment, Key: storageKeyPet, UserID: userID},
		{Collection: storageCollectionEquipment, Key: storageKeyClass, UserID: userID},
		{Collection: storageCollectionEquipment, Key: storageKeyBackground, UserID: userID},
		{Collection: storageCollectionEquipment, Key: storageKeyPieceStyle, UserID: userID},
	}

	objs, err := nk.StorageRead(ctx, reads)
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user":  userID,
			"error": err.Error(),
		}).Error("Equipment storage read failure")
		return "", errors.ErrEquipmentUnavailable
	}

	for _, obj := range objs {
		if obj == nil {
			continue
		}

		var data EquipmentData
		if err := json.Unmarshal([]byte(obj.Value), &data); err == nil {
			switch obj.Key {
			case storageKeyPet:
				equipped.Pet = data.ID
			case storageKeyClass:
				equipped.Class = data.ID
			case storageKeyBackground:
				if data.ID == 0 {
					equipped.Background = pack.DefaultBackground()
				} else {
					equipped.Background = data.ID
				}
			case storageKeyPieceStyle:
				if data.ID == 0 {
					equipped.PieceStyle = pack.DefaultPieceStyle()
				} else {
					equipped.PieceStyle = data.ID
				}
			}
		} else {
			logger.WithFields(map[string]interface{}{
				"user":  userID,
				"key":   obj.Key,
				"error": err.Error(),
			}).Warn("Failed to unmarshal equipment data")
		}
	}

	resp, err := json.Marshal(equipped)
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user":  userID,
			"error": err.Error(),
		}).Error("Failed to marshal equipment response")
		return "", errors.ErrMarshal
	}

	return string(resp), nil
}

func RpcGetInventory(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for get inventory")
		return "", errors.ErrNoUserIdFound
	}

	// Bypass missing AfterAuthorize hooks for clients using cached JWT sessions.
	// Synchronizes the user's legacy array state with the latest Schema Watermark.
	configVersion := GetStarterPack().Version
	meta, errMeta := GetAccountMetadata(ctx, nk, logger, userID)
	if errMeta != nil {
		logger.Warn("get_inventory: metadata read failed, migration skipped: %v", errMeta)
	} else if meta.StarterPackVersion < configVersion {
		if errMigrate := MigrateStarterPack(ctx, nk, logger, userID, meta.StarterPackVersion, configVersion); errMigrate != nil {
			logger.Error("Failed to migrate starter pack during get_inventory: %v", errMigrate)
		}
	}

	inventory, err := GetUserInventory(ctx, nk, logger, userID)
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user":       userID,
			"collection": storageCollectionInventory,
			"error":      err.Error(),
		}).Error("Inventory storage read failure")
		return "", errors.ErrInventoryUnavailable
	}

	resp, err := json.Marshal(inventory)
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user":  userID,
			"error": err.Error(),
		}).Error("Failed to marshal inventory response")
		return "", errors.ErrMarshal
	}

	return string(resp), nil
}

func RpcGetProgression(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for get progression")
		return "", errors.ErrNoUserIdFound
	}

	progression := ProgressionResponse{
		Pets:    make(map[uint32]ItemProgression),
		Classes: make(map[uint32]ItemProgression),
	}

	objects, err := listAllStorage(ctx, nk, logger, userID, storageCollectionProgression)
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user":  userID,
			"error": err.Error(),
		}).Error("Progression storage list failure")
		return "", errors.ErrProgressionUnavailable
	}

	dailyJourneyFound := false

	if len(objects) > 0 {
		for _, obj := range objects {
			if obj == nil {
				continue
			}

			if obj.Key == ProgressionKeyDailyJourney {
				var dj DailyJourney
				if err := json.Unmarshal([]byte(obj.Value), &dj); err == nil {
					CheckAndResetDailyJourney(&dj)
					
					progression.DailyJourney = &DailyJourneyResponse{
						DailyMatches:       dj.DailyMatches,
						DailyWarmupClaimed: dj.DailyWarmupClaimed,
						ExchangesLeft:      dj.ExchangesLeft,
						RoundTokens:        dj.RoundTokens,
					}
					dailyJourneyFound = true
				} else {
					logger.Warn("Failed to unmarshal daily journey progression")
				}
				continue
			}

			var p ItemProgression
			if err := json.Unmarshal([]byte(obj.Value), &p); err != nil {
				logger.WithFields(map[string]interface{}{
					"user":  userID,
					"key":   obj.Key,
					"error": err.Error(),
				}).Warn("Failed to unmarshal progression data")
				continue
			}

			if after, ok := strings.CutPrefix(obj.Key, ProgressionKeyPet); ok {
				id, err := ParseUint32Safely(after, logger)
				if err != nil {
					logger.WithFields(map[string]interface{}{
						"user":  userID,
						"key":   obj.Key,
						"error": err.Error(),
					}).Warn("Invalid pet progression ID")
					continue
				}
				if _, exists := GetPet(id); !exists {
					logger.WithFields(map[string]interface{}{
						"user":  userID,
						"petID": id,
					}).Warn("No pet found for progression ID")
					continue
				}
				progression.Pets[id] = p
			} else if after, ok := strings.CutPrefix(obj.Key, ProgressionKeyClass); ok {
				id, err := ParseUint32Safely(after, logger)
				if err != nil {
					logger.WithFields(map[string]interface{}{
						"user":  userID,
						"key":   obj.Key,
						"error": err.Error(),
					}).Warn("Invalid class progression ID")
					continue
				}
				if _, exists := GetClass(id); !exists {
					logger.WithFields(map[string]interface{}{
						"user":    userID,
						"classID": id,
					}).Warn("No class found for progression ID")
					continue
				}
				progression.Classes[id] = p
			}
		}
	}

	reconcileProgressionClaims(ctx, logger, nk, userID, &progression)

	if !dailyJourneyFound {
		nowUTC := time.Now().UTC()
		midnightUTC := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
		dj := DailyJourney{
			DailyMatches:       0,
			DailyWarmupClaimed: false,
			ExchangesLeft:      GetEconomyConfig().TokenExchangesPerDay,
			RoundTokens:        0,
			ResetUnix:          midnightUTC.Unix(),
		}
		
		// Write the default daily journey to storage
		val, _ := json.Marshal(dj)
		_, _ = nk.StorageWrite(ctx, []*runtime.StorageWrite{
			{
				Collection:      storageCollectionProgression,
				Key:             ProgressionKeyDailyJourney,
				UserID:          userID,
				Value:           string(val),
				PermissionRead:  2,
				PermissionWrite: 0,
			},
		})

		progression.DailyJourney = &DailyJourneyResponse{
			DailyMatches:       dj.DailyMatches,
			DailyWarmupClaimed: dj.DailyWarmupClaimed,
			ExchangesLeft:      dj.ExchangesLeft,
			RoundTokens:        dj.RoundTokens,
		}
	}

	resp, err := json.Marshal(progression)
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user":  userID,
			"error": err.Error(),
		}).Error("Failed to marshal progression response")
		return "", errors.ErrMarshal
	}

	return string(resp), nil
}

// Authoritative self-healing: if an earlier interrupted grant or bug marked a progression tier "claimed"
// but the reward items are absent from inventory, reset tier state to "unclaimed" and persist the repair.
func reconcileProgressionClaims(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, userID string, progression *ProgressionResponse) {
	if progression == nil || (len(progression.Pets) == 0 && len(progression.Classes) == 0) {
		return
	}

	invObjects, err := nk.StorageRead(ctx, []*runtime.StorageRead{
		{Collection: storageCollectionInventory, Key: storageKeyPet, UserID: userID},
		{Collection: storageCollectionInventory, Key: storageKeyClass, UserID: userID},
		{Collection: storageCollectionInventory, Key: storageKeyBackground, UserID: userID},
		{Collection: storageCollectionInventory, Key: storageKeyPieceStyle, UserID: userID},
	})
	if err != nil || len(invObjects) == 0 {
		return
	}

	owned := map[string]map[uint32]bool{
		storageKeyPet:        make(map[uint32]bool),
		storageKeyClass:      make(map[uint32]bool),
		storageKeyBackground: make(map[uint32]bool),
		storageKeyPieceStyle: make(map[uint32]bool),
	}

	for _, obj := range invObjects {
		if obj == nil {
			continue
		}
		data, err := UnmarshalJSON[InventoryData](obj.Value)
		if err != nil {
			continue
		}
		if set, exists := owned[obj.Key]; exists {
			for _, itemID := range data.Items {
				set[itemID] = true
			}
		}
	}

	var storageWrites []*runtime.StorageWrite

	checkItem := func(category string, storageKeyPrefix string, id uint32, prog ItemProgression) {
		if prog.TierStates == nil {
			return
		}
		treeName, err := GetLevelTreeName(category, id)
		if err != nil {
			return
		}
		tree, exists := GetLevelTree(treeName)
		if !exists {
			return
		}

		dirty := false
		for lvlStr, state := range prog.TierStates {
			if state.Status != "claimed" {
				continue
			}
			rewardData, hasRewards := tree.Rewards[lvlStr]
			if !hasRewards {
				continue
			}

			checkMissing := func(rewardType string, rewardKey string, countStr string) bool {
				if countStr == "" {
					return false
				}
				cnt, err := ParseUint32Safely(countStr, logger)
				if err != nil || cnt == 0 {
					return false
				}
				grantIDs := GetRewardItemIDs(category, id, rewardType, cnt)
				for _, gid := range grantIDs {
					if !owned[rewardKey][gid] {
						return true
					}
				}
				return false
			}

			missing := checkMissing("pets", storageKeyPet, rewardData.Pets) ||
				checkMissing("classes", storageKeyClass, rewardData.Classes) ||
				checkMissing("backgrounds", storageKeyBackground, rewardData.Backgrounds) ||
				checkMissing("piece_styles", storageKeyPieceStyle, rewardData.PieceStyles)

			if missing {
				logger.WithFields(map[string]interface{}{
					"user":     userID,
					"category": category,
					"id":       id,
					"level":    lvlStr,
				}).Info("Self-healing desynced progression tier: resetting claimed tier to unclaimed")

				state.Status = "unclaimed"
				prog.TierStates[lvlStr] = state
				dirty = true
			}
		}

		if dirty {
			if category == CategoryPet || category == storageKeyPet {
				progression.Pets[id] = prog
			} else {
				progression.Classes[id] = prog
			}

			progBytes, err := json.Marshal(prog)
			if err == nil {
				storageWrites = append(storageWrites, &runtime.StorageWrite{
					Collection:      storageCollectionProgression,
					Key:             storageKeyPrefix + strconv.FormatUint(uint64(id), 10),
					UserID:          userID,
					Value:           string(progBytes),
					PermissionRead:  2,
					PermissionWrite: 0,
				})
			}
		}
	}

	for id, p := range progression.Pets {
		checkItem(CategoryPet, ProgressionKeyPet, id, p)
	}
	for id, c := range progression.Classes {
		checkItem(CategoryClass, ProgressionKeyClass, id, c)
	}

	if len(storageWrites) > 0 {
		if _, writeErr := nk.StorageWrite(ctx, storageWrites); writeErr != nil {
			logger.WithFields(map[string]interface{}{
				"user":  userID,
				"error": writeErr.Error(),
			}).Warn("Failed to persist self-healed progression states")
		}
	}
}

func RpcEquipPetAbility(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for pet ability equip")
		return "", errors.ErrNoUserIdFound
	}

	if err := EquipAbility(ctx, logger, nk, storageKeyPet, payload); err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"error":  err.Error(),
			"action": "equip_pet_ability",
		}).Error("Failed to equip pet ability")
		return "", errors.ErrCouldNotEquipAbility
	}
	return `{"success": true}`, nil
}

func RpcEquipClassAbility(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for class ability equip")
		return "", errors.ErrNoUserIdFound
	}

	if err := EquipAbility(ctx, logger, nk, storageKeyClass, payload); err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"error":  err.Error(),
			"action": "equip_class_ability",
		}).Error("Failed to equip class ability")
		return "", errors.ErrCouldNotEquipAbility
	}
	return `{"success": true}`, nil
}

// equip items
func RpcEquipPet(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for pet equip")
		return "", errors.ErrNoUserIdFound
	}

	if err := EquipItem(ctx, logger, nk, storageKeyPet, payload); err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"error":  err.Error(),
			"action": "equip_pet",
		}).Error("Failed to equip pet")
		return "", errors.ErrCouldNotEquipItem
	}

	return `{"success": true}`, nil
}

func RpcEquipClass(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for class equip")
		return "", errors.ErrNoUserIdFound
	}

	if err := EquipItem(ctx, logger, nk, storageKeyClass, payload); err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"error":  err.Error(),
			"action": "equip_class",
		}).Error("Failed to equip class")
		return "", errors.ErrCouldNotEquipClass
	}

	return `{"success": true}`, nil
}

func RpcEquipBackground(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for background equip")
		return "", errors.ErrNoUserIdFound
	}

	if err := EquipItem(ctx, logger, nk, storageKeyBackground, payload); err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"error":  err.Error(),
			"action": "equip_background",
		}).Error("Failed to equip background")
		return "", errors.ErrCouldNotEquipBackground
	}

	return `{"success": true}`, nil
}

func RpcEquipPieceStyle(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for piece style equip")
		return "", errors.ErrNoUserIdFound
	}

	if err := EquipItem(ctx, logger, nk, storageKeyPieceStyle, payload); err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"error":  err.Error(),
			"action": "equip_piece_style",
		}).Error("Failed to equip piece style")
		return "", errors.ErrCouldNotEquipStyle
	}

	return `{"success": true}`, nil
}

// use pet treat to grant xp to a pet
func RpcUsePetTreat(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for pet treat usage")
		return "", errors.ErrNoUserIdFound
	}

	var req PetTreatRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"error":  err.Error(),
			"action": "use_pet_treat",
		}).Error("Failed to unmarshal pet treat request")
		return "", errors.ErrUnmarshal
	}

	if !ValidateItemExists(storageKeyPet, req.PetID) {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"petID":  req.PetID,
			"action": "use_pet_treat",
		}).Error("Invalid pet ID")
		return "", errors.ErrInvalidPetID
	}

	owned, err := IsItemOwned(ctx, nk, userID, req.PetID, storageKeyPet)
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"petID":  req.PetID,
			"error":  err.Error(),
			"action": "use_pet_treat",
		}).Error("Failed to check pet ownership")
		return "", errors.ErrFailedCheckOwnership
	}
	if !owned {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"petID":  req.PetID,
			"action": "use_pet_treat",
		}).Warn("Attempted to use treat on unowned pet")
		return "", errors.ErrPetNotOwned
	}

	// Get item level tree for cost configurations
	tree, treeExists := GetPetLevelTree(req.PetID)
	if !treeExists {
		return "", errors.ErrInvalidPetID
	}

	xpPerUpgrade := tree.XpPerUpgrade
	if xpPerUpgrade <= 0 {
		xpPerUpgrade = 1000
	}
	costPerUpgrade := tree.CostPerUpgrade
	if costPerUpgrade <= 0 {
		costPerUpgrade = 1
	}
	costCurrency := tree.UpgradeCostCurrency
	if costCurrency == "" {
		costCurrency = "treats"
	}

	// Default to min cost if client didn't send count or sent 0 (count represents currency amount here)
	costAmount := int64(req.Count)
	if costAmount < 1 {
		costAmount = int64(costPerUpgrade)
	}

	// Prepare all writes atomically — bulk XP in one PrepareExperience call
	xpPerCurrency := float64(xpPerUpgrade) / float64(costPerUpgrade)
	xpAmount := uint32(float64(costAmount) * xpPerCurrency)

	newLevel, pending, err := PrepareExperience(ctx, nk, logger, userID, storageKeyPet, req.PetID, xpAmount)
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user":     userID,
			"petID":    req.PetID,
			"xp":       xpAmount,
			"cost":     costAmount,
			"currency": costCurrency,
			"error":    err.Error(),
			"action":   "use_pet_treat",
		}).Error("Failed to prepare pet XP")
		return "", errors.ErrPrepareFailed
	}

	// Deduct from dynamic cost currency in one wallet write
	pending.AddWalletDeductionWithContext(userID, costCurrency, costAmount, "use_pet_treat", strconv.FormatUint(uint64(req.PetID), 10))

	// Commit all writes atomically via MultiUpdate
	if err := CommitPendingWrites(ctx, nk, logger, pending); err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"petID":  req.PetID,
			"error":  err.Error(),
			"action": "use_pet_treat",
		}).Error("Failed to commit pet treat transaction")
		return "", errors.ErrTransactionFailed
	}

	// Build response payload
	result := pending.Payload
	if result == nil {
		result = notify.NewRewardPayload("pet_treat")
	}
	result.Source = "pet_treat"
	result.ReasonKey = "reward.pet_treat.used"

	if newLevel > 0 && result.Progression != nil {
		result.Progression.NewPetLevel = notify.IntPtr(newLevel)
	}

	logger.WithFields(map[string]interface{}{
		"user":     userID,
		"petID":    req.PetID,
		"xp":       xpAmount,
		"newLevel": newLevel,
		"action":   "use_pet_treat",
	}).Info("Pet treat used successfully")

	gemsSpent := 0
	goldSpent := 0
	treatsSpent := 0
	switch costCurrency {
	case "gems":
		gemsSpent = int(costAmount)
	case "gold":
		goldSpent = int(costAmount)
	case "treats":
		treatsSpent = int(costAmount)
	}

	EmitServerTelemetry(logger, userID, "economy_transaction", map[string]interface{}{
		"action":       "upgrade",
		"item_id":      fmt.Sprintf("pet_%d", req.PetID),
		"gems_spent":   gemsSpent,
		"gold_spent":   goldSpent,
		"treats_spent": treatsSpent,
	})

	respBytes, err := json.Marshal(result)
	if err != nil {
		return "", errors.ErrMarshal
	}

	return string(respBytes), nil
}

// ClassXPRequest is the request payload for using gold to grant class XP
type ClassXPRequest struct {
	ClassID uint32 `json:"class_id"`
	Amount  int    `json:"amount"` // Amount of gold to spend (optional, defaults to 100)
}

// RpcUseGoldForClassXP spends gold to grant XP to a class
func RpcUseGoldForClassXP(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for class XP purchase")
		return "", errors.ErrNoUserIdFound
	}

	var req ClassXPRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"error":  err.Error(),
			"action": "use_gold_for_class_xp",
		}).Error("Failed to unmarshal class XP request")
		return "", errors.ErrUnmarshal
	}

	if !ValidateItemExists(storageKeyClass, req.ClassID) {
		logger.WithFields(map[string]interface{}{
			"user":    userID,
			"classID": req.ClassID,
			"action":  "use_gold_for_class_xp",
		}).Error("Invalid class ID")
		return "", errors.ErrInvalidItemID
	}

	owned, err := IsItemOwned(ctx, nk, userID, req.ClassID, storageKeyClass)
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user":    userID,
			"classID": req.ClassID,
			"error":   err.Error(),
			"action":  "use_gold_for_class_xp",
		}).Error("Failed to check class ownership")
		return "", errors.ErrFailedCheckOwnership
	}
	if !owned {
		logger.WithFields(map[string]interface{}{
			"user":    userID,
			"classID": req.ClassID,
			"action":  "use_gold_for_class_xp",
		}).Warn("Attempted to grant XP to unowned class")
		return "", errors.ErrClassNotOwned
	}

	// Get item level tree for cost configurations
	tree, treeExists := GetClassLevelTree(req.ClassID)
	if !treeExists {
		return "", errors.ErrInvalidItemID
	}

	xpPerUpgrade := tree.XpPerUpgrade
	if xpPerUpgrade <= 0 {
		xpPerUpgrade = 1000
	}
	costPerUpgrade := tree.CostPerUpgrade
	if costPerUpgrade <= 0 {
		costPerUpgrade = 100
	}
	costCurrency := tree.UpgradeCostCurrency
	if costCurrency == "" {
		costCurrency = "gold"
	}

	// Default cost, can be made configurable
	costAmount := int64(costPerUpgrade)
	if req.Amount > 0 {
		costAmount = int64(req.Amount)
	}

	// XP granted based on config
	xpPerCurrency := float64(xpPerUpgrade) / float64(costPerUpgrade)
	xpAmount := uint32(float64(costAmount) * xpPerCurrency)

	// Prepare all writes atomically
	newLevel, pending, err := PrepareExperience(ctx, nk, logger, userID, storageKeyClass, req.ClassID, xpAmount)
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user":    userID,
			"classID": req.ClassID,
			"xp":      xpAmount,
			"error":   err.Error(),
			"action":  "use_gold_for_class_xp",
		}).Error("Failed to prepare class XP")
		return "", errors.ErrPrepareFailed
	}

	// Add currency deduction to pending writes
	pending.AddWalletDeductionWithContext(userID, costCurrency, costAmount, "use_gold_for_class_xp", strconv.FormatUint(uint64(req.ClassID), 10))

	// Commit all writes atomically via MultiUpdate
	if err := CommitPendingWrites(ctx, nk, logger, pending); err != nil {
		logger.WithFields(map[string]interface{}{
			"user":     userID,
			"classID":  req.ClassID,
			"cost":     costAmount,
			"currency": costCurrency,
			"error":    err.Error(),
			"action":   "use_gold_for_class_xp",
		}).Error("Failed to commit class XP transaction")
		return "", errors.ErrTransactionFailed
	}

	// Build response payload
	result := pending.Payload
	if result == nil {
		result = notify.NewRewardPayload("class_training")
	}
	result.Source = "class_training"
	result.ReasonKey = "reward.class_training.complete"

	if newLevel > 0 && result.Progression != nil {
		result.Progression.NewClassLevel = notify.IntPtr(newLevel)
	}

	logger.WithFields(map[string]interface{}{
		"user":     userID,
		"classID":  req.ClassID,
		"cost":     costAmount,
		"currency": costCurrency,
		"xp":       xpAmount,
		"newLevel": newLevel,
		"action":   "use_gold_for_class_xp",
	}).Info("Gold used for class XP successfully")

	gemsSpent := 0
	goldSpent := 0
	treatsSpent := 0
	switch costCurrency {
	case "gems":
		gemsSpent = int(costAmount)
	case "gold":
		goldSpent = int(costAmount)
	case "treats":
		treatsSpent = int(costAmount)
	}

	EmitServerTelemetry(logger, userID, "economy_transaction", map[string]interface{}{
		"action":       "upgrade",
		"item_id":      fmt.Sprintf("class_%d", req.ClassID),
		"gems_spent":   gemsSpent,
		"gold_spent":   goldSpent,
		"treats_spent": treatsSpent,
	})

	respBytes, err := json.Marshal(result)
	if err != nil {
		return "", errors.ErrMarshal
	}

	return string(respBytes), nil
}

type ClaimRewardRequest struct {
	ItemType string `json:"item_type"` // "pets" (storageKeyPet) or "classes" (storageKeyClass)
	ItemID   uint32 `json:"item_id"`
	Level    int    `json:"level"`
}

// RpcClaimProgressionReward allows a player to manually claim a reward from the progression tree
func RpcClaimProgressionReward(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for reward claim")
		return "", errors.ErrNoUserIdFound
	}

	var req ClaimRewardRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"error":  err.Error(),
			"action": "claim_progression_reward",
		}).Error("Failed to unmarshal claim reward request")
		return "", errors.ErrUnmarshal
	}

	if !ValidateItemExists(req.ItemType, req.ItemID) {
		logger.WithFields(map[string]interface{}{
			"user":     userID,
			"itemType": req.ItemType,
			"itemID":   req.ItemID,
			"action":   "claim_progression_reward",
		}).Error("Invalid item ID or type")
		return "", errors.ErrInvalidItemID
	}

	owned, err := IsItemOwned(ctx, nk, userID, req.ItemID, req.ItemType)
	if err != nil {
		return "", errors.ErrFailedCheckOwnership
	}
	if !owned {
		return "", errors.ErrItemNotOwnedForbidden
	}

	treeName, err := GetLevelTreeName(req.ItemType, req.ItemID)
	if err != nil {
		return "", errors.ErrInvalidConfig
	}

	var progressionKey string
	switch req.ItemType {
	case storageKeyPet:
		progressionKey = ProgressionKeyPet
	case storageKeyClass:
		progressionKey = ProgressionKeyClass
	default:
		return "", errors.ErrInvalidItemType
	}

	pending := NewPendingWrites()

	// Actually prepare the rewards to be granted FIRST
	mutator := NewInventoryMutator()
	levelRewards, mutations, err := PrepareLevelRewards(ctx, nk, logger, userID, treeName, req.Level, req.ItemType, req.ItemID, mutator)
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"level":  req.Level,
			"error":  err.Error(),
			"action": "claim_progression_reward",
		}).Error("Failed to prepare level rewards")
		return "", errors.ErrPrepareFailed
	}

	if err := mergeCompiledInventoryWrites(ctx, nk, logger, userID, mutator, pending); err != nil {
		return "", err
	}

	rewardFound := false

	// Use a SINGLE PrepareProgressionUpdate to handle both the claim and the unlocks
	var updatedTierState notify.TierState
	var alreadyClaimed bool

	_, progWrite, err := PrepareProgressionUpdate(ctx, nk, logger, userID, progressionKey, req.ItemID, func(prog *ItemProgression) error {
		if prog.TierStates == nil {
			prog.TierStates = make(map[string]TierState)
		}
		lvlStr := strconv.Itoa(req.Level)

		state, exists := prog.TierStates[lvlStr]
		if !exists {
			if req.Level <= prog.Level {
				state = TierState{
					Status:     "unclaimed",
					UnlockedAt: time.Now().UnixMilli(),
				}
				exists = true
			} else {
				return errors.ErrRewardAlreadyClaimed
			}
		}

		// Idempotency: abort state mutation if already claimed. Return current state.
		if state.Status == "claimed" {
			rewardFound = true
			alreadyClaimed = true
			updatedTierState = notify.TierState{
				Status:     state.Status,
				UnlockedAt: state.UnlockedAt,
				ClaimedAt:  state.ClaimedAt,
			}
			return nil
		}

		if state.Status != "unclaimed" {
			return errors.ErrRewardAlreadyClaimed
		}

		rewardFound = true

		// Mark the level as claimed with timestamp
		state.Status = "claimed"
		state.ClaimedAt = time.Now().UnixMilli()
		prog.TierStates[lvlStr] = state

		updatedTierState = notify.TierState{
			Status:     state.Status,
			UnlockedAt: state.UnlockedAt,
			ClaimedAt:  state.ClaimedAt,
		}

		// Apply ability and sprite unlocks directly into this state update from the typed mutations struct
		prog.UnlockedAbilityIndices = append(prog.UnlockedAbilityIndices, mutations.GrantedAbilities...)
		prog.UnlockedSpriteIndices = append(prog.UnlockedSpriteIndices, mutations.GrantedSprites...)

		return nil
	})

	if err != nil {
		return "", err
	}

	if !rewardFound {
		return "", errors.ErrRewardAlreadyClaimed
	}

	// Idempotency short-circuit: if already claimed, do not commit any writes.
	// Just return the payload reflecting the claimed state.
	if alreadyClaimed {
		result := notify.NewRewardPayload("claim_reward")
		result.Source = "claim_reward"
		result.ReasonKey = "reward.progression.claimed"
		result.Progression = &notify.ProgressionDelta{
			UpdatedTierStates: map[string]notify.TierState{
				strconv.Itoa(req.Level): updatedTierState,
			},
		}

		respBytes, _ := json.Marshal(result)
		return string(respBytes), nil
	}

	if progWrite != nil {
		pending.AddStorageWrite(progWrite)
	}

	if levelRewards != nil {
		pending.Merge(levelRewards)
	}

	// Rebuild the progression unlocks payload correctly using the exact mutations granted
	var unlocks []notify.ProgressionUnlock
	if len(mutations.GrantedAbilities) > 0 {
		var u32Abilities []uint32
		for _, a := range mutations.GrantedAbilities {
			u32Abilities = append(u32Abilities, uint32(a))
		}
		unlocks = append(unlocks, notify.ProgressionUnlock{
			System:  req.ItemType,
			ItemID:  req.ItemID,
			Type:    "ability",
			Indices: u32Abilities,
		})
	}
	if len(mutations.GrantedSprites) > 0 {
		unlocks = append(unlocks, notify.ProgressionUnlock{
			System:  req.ItemType,
			ItemID:  req.ItemID,
			Type:    "sprite",
			Indices: mutations.GrantedSprites,
		})
	}

	if pending.Payload == nil {
		pending.Payload = notify.NewRewardPayload("claim_reward")
	}
	if pending.Payload.Progression == nil {
		pending.Payload.Progression = &notify.ProgressionDelta{}
	}
	if len(unlocks) > 0 {
		pending.Payload.Progression.Unlocks = unlocks
	}

	pending.Payload.Progression.UpdatedTierStates = map[string]notify.TierState{
		strconv.Itoa(req.Level): updatedTierState,
	}

	// Commit everything atomically
	if err := CommitPendingWrites(ctx, nk, logger, pending); err != nil {
		logger.WithFields(map[string]interface{}{
			"user":   userID,
			"error":  err.Error(),
			"action": "claim_progression_reward",
		}).Error("Failed to commit claim transaction")
		return "", errors.ErrTransactionFailed
	}

	// Return the payload for the UI toasts
	result := pending.Payload
	if result == nil {
		result = notify.NewRewardPayload("claim_reward")
	}
	result.Source = "claim_reward"
	result.ReasonKey = "reward.progression.claimed"

	respBytes, err := json.Marshal(result)
	if err != nil {
		return "", errors.ErrMarshal
	}

	logger.WithFields(map[string]interface{}{
		"user":     userID,
		"itemType": req.ItemType,
		"itemID":   req.ItemID,
		"level":    req.Level,
		"action":   "claim_progression_reward",
	}).Info("Progression reward claimed successfully")

	// Emit directly into analytics pipeline (no network overhead).
	telemetryData, _ := json.Marshal(map[string]interface{}{
		"itemType": req.ItemType,
		"itemId":   req.ItemID,
		"level":    req.Level,
		"reward":   result,
	})
	telemetryEvent := TelemetryEvent{
		EventType: "progression_claimed",
		Timestamp: float64(time.Now().Unix()),
		Data:      string(telemetryData),
	}

	if telErr := processTelemetryEvent(context.Background(), logger, db, nk, userID, telemetryEvent); telErr != nil {
		logger.Warn("Failed to record progression telemetry: %v", telErr)
	}

	return string(respBytes), nil
}

// RpcClaimAllProgressionRewards claims all unclaimed rewards for a given item.
func RpcClaimAllProgressionRewards(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for claim all rewards")
		return "", errors.ErrNoUserIdFound
	}

	var req ClaimRewardRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		logger.Error("Failed to unmarshal claim all rewards request: %v", err)
		return "", errors.ErrUnmarshal
	}

	if !ValidateItemExists(req.ItemType, req.ItemID) {
		return "", errors.ErrInvalidItemID
	}

	owned, err := IsItemOwned(ctx, nk, userID, req.ItemID, req.ItemType)
	if err != nil {
		return "", errors.ErrFailedCheckOwnership
	}
	if !owned {
		return "", errors.ErrItemNotOwnedForbidden
	}

	treeName, err := GetLevelTreeName(req.ItemType, req.ItemID)
	if err != nil {
		return "", errors.ErrInvalidConfig
	}

	var progressionKey string
	switch req.ItemType {
	case storageKeyPet:
		progressionKey = ProgressionKeyPet
	case storageKeyClass:
		progressionKey = ProgressionKeyClass
	default:
		return "", errors.ErrInvalidItemType
	}

	pending := NewPendingWrites()

	// Read current progression first to know what levels to claim
	prog, err := GetItemProgression(ctx, nk, logger, userID, progressionKey, req.ItemID)
	if err != nil {
		return "", err
	}

	tree, treeExists := GetLevelTree(treeName)
	if !treeExists {
		return "", errors.ErrInvalidLevelTree
	}

	var levelsToClaim []int
	for lvl := 1; lvl <= prog.Level; lvl++ {
		lvlStr := strconv.Itoa(lvl)
		if _, hasReward := tree.Rewards[lvlStr]; !hasReward {
			continue
		}
		state, exists := prog.TierStates[lvlStr]
		if !exists || state.Status == "unclaimed" {
			levelsToClaim = append(levelsToClaim, lvl)
		}
	}

	if len(levelsToClaim) == 0 {
		// Idempotency: bypass if no unclaimed tiers exist, returning empty success payload.
		result := notify.NewRewardPayload("claim_all")
		result.Source = "claim_all"
		result.ReasonKey = "reward.claim_all.none_left"
		respBytes, _ := json.Marshal(result)
		return string(respBytes), nil
	}

	// Prepare rewards for all levels safely
	var allMutations RewardMutations
	mutator := NewInventoryMutator()

	for _, level := range levelsToClaim {
		levelRewards, mutations, err := PrepareLevelRewards(ctx, nk, logger, userID, treeName, level, req.ItemType, req.ItemID, mutator)
		if err != nil {
			logger.Error("Failed to prepare level rewards: %v", err)
			continue
		}

		allMutations.GrantedAbilities = append(allMutations.GrantedAbilities, mutations.GrantedAbilities...)
		allMutations.GrantedSprites = append(allMutations.GrantedSprites, mutations.GrantedSprites...)

		if levelRewards != nil {
			pending.Merge(levelRewards)
		}
	}

	if err := mergeCompiledInventoryWrites(ctx, nk, logger, userID, mutator, pending); err != nil {
		return "", err
	}

	var updatedTierStates map[string]notify.TierState

	// Prepare progression update to claim all unclaimed rewards and apply all accumulated unlocks
	_, progWrite, err := PrepareProgressionUpdate(ctx, nk, logger, userID, progressionKey, req.ItemID, func(prog *ItemProgression) error {
		if prog.TierStates == nil {
			prog.TierStates = make(map[string]TierState)
		}
		updatedTierStates = make(map[string]notify.TierState)
		for _, lvl := range levelsToClaim {
			lvlStr := strconv.Itoa(lvl)
			state, exists := prog.TierStates[lvlStr]
			if !exists || state.Status == "unclaimed" {
				state.Status = "claimed"
				state.ClaimedAt = time.Now().UnixMilli()
				if !exists {
					state.UnlockedAt = state.ClaimedAt
				}
				prog.TierStates[lvlStr] = state
				updatedTierStates[lvlStr] = notify.TierState{
					Status:     state.Status,
					UnlockedAt: state.UnlockedAt,
					ClaimedAt:  state.ClaimedAt,
				}
			}
		}

		prog.UnlockedAbilityIndices = append(prog.UnlockedAbilityIndices, allMutations.GrantedAbilities...)
		prog.UnlockedSpriteIndices = append(prog.UnlockedSpriteIndices, allMutations.GrantedSprites...)

		return nil
	})

	if err != nil {
		return "", err
	}

	if progWrite != nil {
		pending.AddStorageWrite(progWrite)
	}

	var unlocks []notify.ProgressionUnlock
	if len(allMutations.GrantedAbilities) > 0 {
		var u32Abilities []uint32
		for _, a := range allMutations.GrantedAbilities {
			u32Abilities = append(u32Abilities, uint32(a))
		}
		unlocks = append(unlocks, notify.ProgressionUnlock{
			System:  req.ItemType,
			ItemID:  req.ItemID,
			Type:    "ability",
			Indices: u32Abilities,
		})
	}
	if len(allMutations.GrantedSprites) > 0 {
		unlocks = append(unlocks, notify.ProgressionUnlock{
			System:  req.ItemType,
			ItemID:  req.ItemID,
			Type:    "sprite",
			Indices: allMutations.GrantedSprites,
		})
	}

	if pending.Payload == nil {
		pending.Payload = notify.NewRewardPayload("claim_all_rewards")
	}
	if pending.Payload.Progression == nil {
		pending.Payload.Progression = &notify.ProgressionDelta{}
	}
	if len(unlocks) > 0 {
		pending.Payload.Progression.Unlocks = unlocks
	}

	if len(updatedTierStates) > 0 {
		pending.Payload.Progression.UpdatedTierStates = updatedTierStates
	}

	// Commit atomically
	if err := CommitPendingWrites(ctx, nk, logger, pending); err != nil {
		logger.Error("Failed to commit claim all rewards: %v", err)
		return "", errors.ErrTransactionFailed
	}

	result := pending.Payload
	if result == nil {
		result = notify.NewRewardPayload("claim_all_rewards")
	}
	result.Source = "claim_all_rewards"
	result.ReasonKey = "reward.progression.all_claimed"

	respBytes, err := json.Marshal(result)
	if err != nil {
		return "", errors.ErrMarshal
	}

	logger.Info("Claimed %d progression rewards for user=%s itemType=%s itemID=%d", len(levelsToClaim), userID, req.ItemType, req.ItemID)

	// Emit directly into analytics pipeline (no network overhead).
	telemetryData, _ := json.Marshal(map[string]interface{}{
		"itemType":    req.ItemType,
		"itemId":      req.ItemID,
		"levelsCount": len(levelsToClaim),
		"reward":      result,
	})
	telemetryEvent := TelemetryEvent{
		EventType: "progression_claimed_all",
		Timestamp: float64(time.Now().Unix()),
		Data:      string(telemetryData),
	}

	if telErr := processTelemetryEvent(context.Background(), logger, db, nk, userID, telemetryEvent); telErr != nil {
		logger.Warn("Failed to record batch progression telemetry: %v", telErr)
	}

	return string(respBytes), nil
}

func RpcGetUsersLoadouts(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	var req GetUsersLoadoutsPayload
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		logger.Error("Failed to parse get_users_loadouts payload: %v", err)
		return "", errors.ErrUnmarshal
	}

	if len(req.UserIDs) == 0 {
		return "{}", nil
	}

	loadouts := make(map[string]PlayerLoadout)

	for _, userID := range req.UserIDs {
		// Prepare reads for equipment
		reads := []*runtime.StorageRead{
			{Collection: storageCollectionEquipment, Key: storageKeyPet, UserID: userID},
			{Collection: storageCollectionEquipment, Key: storageKeyClass, UserID: userID},
			{Collection: storageCollectionEquipment, Key: storageKeyBackground, UserID: userID},
			{Collection: storageCollectionEquipment, Key: storageKeyPieceStyle, UserID: userID},
		}

		objs, err := nk.StorageRead(ctx, reads)
		if err != nil {
			logger.WithFields(map[string]interface{}{
				"user":  userID,
				"error": err.Error(),
			}).Error("Equipment storage read failure in get_users_loadouts")
			continue
		}

		pack := GetStarterPack()
		loadout := PlayerLoadout{
			PetID:        pack.DefaultPet(),
			PetLevel:     1,
			ClassID:      pack.DefaultClass(),
			ClassLevel:   1,
			BackgroundID: pack.DefaultBackground(),
			ThemeID:      pack.DefaultPieceStyle(),
		}

		for _, obj := range objs {
			if obj == nil {
				continue
			}

			var data EquipmentData
			if err := json.Unmarshal([]byte(obj.Value), &data); err == nil {
				switch obj.Key {
				case storageKeyPet:
					loadout.PetID = data.ID
				case storageKeyClass:
					loadout.ClassID = data.ID
				case storageKeyBackground:
					if data.ID == 0 {
						loadout.BackgroundID = pack.DefaultBackground()
					} else {
						loadout.BackgroundID = data.ID
					}
				case storageKeyPieceStyle:
					if data.ID == 0 {
						loadout.ThemeID = pack.DefaultPieceStyle()
					} else {
						loadout.ThemeID = data.ID
					}
				}
			}
		}

		petKey := fmt.Sprintf("%s%d", ProgressionKeyPet, loadout.PetID)
		classKey := fmt.Sprintf("%s%d", ProgressionKeyClass, loadout.ClassID)

		progReads := []*runtime.StorageRead{
			{Collection: storageCollectionProgression, Key: petKey, UserID: userID},
			{Collection: storageCollectionProgression, Key: classKey, UserID: userID},
		}

		progObjs, err := nk.StorageRead(ctx, progReads)
		if err == nil {
			for _, pObj := range progObjs {
				if pObj == nil {
					continue
				}
				var prog ItemProgression
				if err := json.Unmarshal([]byte(pObj.Value), &prog); err == nil {
					if pObj.Key == petKey {
						loadout.PetLevel = prog.Level
						if loadout.PetLevel < 1 {
							loadout.PetLevel = 1
						}
						loadout.PetAbilityID = uint32(prog.EquippedAbility)
					} else if pObj.Key == classKey {
						loadout.ClassLevel = prog.Level
						if loadout.ClassLevel < 1 {
							loadout.ClassLevel = 1
						}
						loadout.ClassAbilityID = uint32(prog.EquippedAbility)
					}
				}
			}
		}

		loadouts[userID] = loadout
	}

	resp, err := json.Marshal(loadouts)
	if err != nil {
		logger.Error("Failed to marshal get_users_loadouts response: %v", err)
		return "", errors.ErrMarshal
	}

	return string(resp), nil
}

func RpcDeleteAccount(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, err := GetUserIDFromContext(ctx, logger)
	if err != nil {
		logger.Error("No user ID found in context for account deletion")
		return "", errors.ErrNoUserIdFound
	}

	if err := deleteAccountInternal(ctx, logger, db, nk, userID); err != nil {
		return "", err
	}

	return "{}", nil
}

func deleteAccountInternal(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, userID string) error {
	severedID := EnsureAnalyticsUID(ctx, db, nk, logger, userID)

	// 1. Preserve statutory financial/refund audit trail severed from PII under system NilUserID.
	if err := anonymizeIAPPurchasesForUser(ctx, logger, nk, userID); err != nil {
		logger.Error("Failed to anonymize IAP ledger during account deletion: %v", err)
		return errors.ErrInternalError
	}

	// 2. Remove public leaderboard entries before deleting the user record.
	for _, boardID := range AllLeaderboardIDs {
		if err := nk.LeaderboardRecordDelete(ctx, boardID, userID); err != nil {
			logger.Warn("Failed to delete leaderboard %s record during account deletion: %v", boardID, err)
		}
	}

	// 3. Remove all user storage (including system/analytics_uid) via Nakama runtime before AccountDeleteId.
	cursor := ""
	for {
		objs, nextCursor, listErr := nk.StorageList(ctx, userID, userID, "", 100, cursor)
		if listErr != nil {
			logger.Error("Failed to list user storage during erasure: %v", listErr)
			return errors.ErrInternalError
		}
		if len(objs) == 0 {
			break
		}
		deletes := make([]*runtime.StorageDelete, 0, len(objs))
		for _, o := range objs {
			deletes = append(deletes, &runtime.StorageDelete{Collection: o.Collection, Key: o.Key, UserID: userID})
		}
		if len(deletes) > 0 {
			if err := nk.StorageDelete(ctx, deletes); err != nil {
				logger.Error("Failed user storage erasure: %v", err)
				return errors.ErrInternalError
			}
		}
		if nextCursor == "" {
			break
		}
		cursor = nextCursor
	}

	// Purge expired weekly leaderboard buckets that Nakama's LeaderboardRecordDelete and AccountDeleteId FKs miss.
	if db != nil {
		if _, err := db.ExecContext(ctx, `DELETE FROM leaderboard_record WHERE owner_id = $1`, userID); err != nil {
			logger.Error("Failed SQL leaderboard_record erasure: %v", err)
			return errors.ErrInternalError
		}
	}

	// 4. Hard-delete Nakama account (users, devices, edges, notifications, storage cascade).
	if err := nk.AccountDeleteId(ctx, userID, false); err != nil {
		logger.Error("Failed to delete Nakama account: %v", err)
		return errors.ErrInternalError
	}

	EvictAnalyticsUID(userID)
	logger.Info("Account deleted and analytics bridge severed (%s).", severedID)
	return nil
}

func mergeCompiledInventoryWrites(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, userID string, mutator *InventoryMutator, pending *PendingWrites) error {
	invPending, err := mutator.CompileWrites(ctx, nk, logger, userID)
	if err != nil {
		logger.Error("Failed to compile progression claim writes: %v", err)
		return errors.ErrInternalError
	}
	if invPending != nil {
		pending.Merge(invPending)
	}
	return nil
}
