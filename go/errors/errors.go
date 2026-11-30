// Package errors defines sentinel errors for all RPCs. Return these unwrapped — wrapping changes the gRPC code on the wire.
package errors

import "github.com/heroiclabs/nakama-common/runtime"

// gRPC status codes.
const (
	CodeInternal   = 13 // codes.Internal
	CodeInvalidArg = 3  // codes.InvalidArgument
	CodeForbidden  = 7  // codes.PermissionDenied
	// Not retryable by design: the client must re-sync before any retry can succeed. 14/13 map to HTTP 503/500,
	// which the client's HTTP layer retries until it throws "Exceeded max retry attempts" and drops the verdict.
	CodeFailedPrecondition = 9 // codes.FailedPrecondition
)

// Unified error definitions
var (
	// Internal errors (code 13)
	ErrInternalError        = runtime.NewError("internal server error", CodeInternal)
	ErrMarshal              = runtime.NewError("cannot marshal type", CodeInternal)
	ErrUnmarshal            = runtime.NewError("cannot unmarshal type", CodeInternal)
	ErrNoCategory           = runtime.NewError("invalid category", CodeInternal)
	ErrInvalidItem          = runtime.NewError("invalid item", CodeInternal)
	ErrInvalidLevelTree     = runtime.NewError("level tree doesnt exist", CodeInternal)
	ErrParse                = runtime.NewError("error parsing value", CodeInternal)
	ErrInventoryFailure     = runtime.NewError("inventory system error", CodeInternal)
	ErrInvalidConfig        = runtime.NewError("invalid item configuration", CodeInternal)
	ErrFailedGrantPetXP     = runtime.NewError("failed to grant pet XP", CodeInternal)
	ErrFailedCheckOwnership = runtime.NewError("failed to check pet ownership", CodeInternal)
	ErrCouldNotGetAccount   = runtime.NewError("could not get user account", CodeInternal)
	ErrCouldNotReadStorage  = runtime.NewError("could not read storage", CodeInternal)
	ErrCouldNotWriteStorage = runtime.NewError("could not write storage", CodeInternal)
	ErrCouldNotUnmarshal    = runtime.NewError("could not unmarshal storage data", CodeInternal)
	ErrCouldNotUpdateWallet = runtime.NewError("could not update wallet", CodeInternal)

	ErrEquipmentUnavailable   = runtime.NewError("equipment system unavailable", CodeInternal)
	ErrInventoryUnavailable   = runtime.NewError("inventory system unavailable", CodeInternal)
	ErrProgressionUnavailable = runtime.NewError("progression unavailable", CodeInternal)

	// Invalid argument errors (code 3)
	ErrNoInputAllowed = runtime.NewError("no input allowed", CodeInvalidArg)
	ErrNoUserIdFound  = runtime.NewError("no user ID in context", CodeInvalidArg)
	ErrInvalidInput   = runtime.NewError("invalid request", CodeInvalidArg)
	// The only error that tells the client to finish a StoreKit transaction without a grant; every other
	// failure keeps it for the sweep. Reserve it for verdicts no retry, account or catalog change can reverse.
	ErrIAPRejected = runtime.NewError("iap_rejected", CodeInvalidArg)
	// Client must update the app (version) or re-stamp its session with the live config (config) before retrying.
	ErrVersionMismatch = runtime.NewError("version_mismatch", CodeFailedPrecondition)
	ErrConfigMismatch  = runtime.NewError("config_mismatch", CodeFailedPrecondition)
	// The transaction is valid but bound to another account; the client keeps it unfinished so the owner can settle it.
	ErrIAPBindingMismatch      = runtime.NewError("iap_binding_mismatch", CodeInvalidArg)
	ErrNotOwned                = runtime.NewError("item not owned", CodeInvalidArg)
	ErrInvalidItemID           = runtime.NewError("invalid item ID", CodeInvalidArg)
	ErrItemNotFound            = runtime.NewError("item not found", CodeInvalidArg)
	ErrInvalidAbility          = runtime.NewError("invalid ability for item", CodeInvalidArg)
	ErrInvalidAbilityPet       = runtime.NewError("invalid ability for pet", CodeInvalidArg)
	ErrInvalidAbilityClass     = runtime.NewError("invalid ability for class", CodeInvalidArg)
	ErrNoAbilitiesAvailable    = runtime.NewError("no abilities available", CodeInvalidArg)
	ErrAbilityNotFound         = runtime.NewError("ability not found", CodeInvalidArg)
	ErrAbilityNotUnlocked      = runtime.NewError("ability not unlocked", CodeInvalidArg)
	ErrInsufficientPetTreats   = runtime.NewError("insufficient pet treats", CodeInvalidArg)
	ErrInvalidExperience       = runtime.NewError("invalid experience amount", CodeInvalidArg)
	ErrInvalidItemType         = runtime.NewError("invalid item type for experience", CodeInvalidArg)
	ErrCouldNotEquipAbility    = runtime.NewError("couldn't equip ability", CodeInvalidArg)
	ErrCouldNotEquipItem       = runtime.NewError("couldn't equip item", CodeInvalidArg)
	ErrCouldNotEquipClass      = runtime.NewError("couldn't equip class", CodeInvalidArg)
	ErrCouldNotEquipBackground = runtime.NewError("couldn't equip background", CodeInvalidArg)
	ErrCouldNotEquipStyle      = runtime.NewError("couldn't equip style", CodeInvalidArg)
	ErrInvalidPetID            = runtime.NewError("invalid pet ID", CodeInvalidArg)
	ErrInvalidLevelThresholds  = runtime.NewError("invalid level thresholds", CodeInvalidArg)
	ErrLootboxAlreadyOpened    = runtime.NewError("lootbox already opened", CodeInvalidArg)
	ErrRewardAlreadyClaimed    = runtime.NewError("reward already claimed or unavailable", CodeInvalidArg)

	// Social errors (code 3 → HTTP 400 → non-retryable)
	ErrInvalidInviteTarget = runtime.NewError("invite target user not found", CodeInvalidArg)
	ErrInviteMissingMatch  = runtime.NewError("match_id required for game invite", CodeInvalidArg)

	// Match validation errors (code 3 → HTTP 400 → client does NOT retry)
	// Using CodeInvalidArg instead of fmt.Errorf so the SDK treats these as non-retryable.
	ErrMatchTooShort     = runtime.NewError("match duration too short", CodeInvalidArg)
	ErrNoActiveMatch     = runtime.NewError("no active match found", CodeInvalidArg)
	ErrMatchSettled      = runtime.NewError("match already settled", CodeInvalidArg)
	ErrMatchIDMismatch   = runtime.NewError("match ID mismatch", CodeInvalidArg)
	ErrStaleMatchExpired = runtime.NewError("stale active match expired", CodeInvalidArg)

	// Forbidden errors (code 7)
	ErrItemNotOwnedForbidden = runtime.NewError("item not owned", CodeForbidden)
	ErrPetNotOwned           = runtime.NewError("pet not owned", CodeForbidden)
	ErrClassNotOwned         = runtime.NewError("class not owned", CodeForbidden)

	// Transaction / commit errors (code 13)
	ErrTransactionFailed = runtime.NewError("transaction failed", CodeInternal)
	ErrPrepareFailed     = runtime.NewError("prepare failed", CodeInternal)

	// Shop errors
	ErrShopNotConfigured  = runtime.NewError("shop not configured", CodeInternal)
	ErrLootboxOpenFailed  = runtime.NewError("lootbox open failed", CodeInternal)
	ErrMatchRewardCommit  = runtime.NewError("match reward commit failed", CodeInternal)
	ErrRoundCommit        = runtime.NewError("round result commit failed", CodeInternal)
	ErrLootboxWriteFailed = runtime.NewError("failed to write lootbox", CodeInternal)

	// Shop validation errors (code 3)
	ErrInvalidLootboxTier = runtime.NewError("invalid lootbox tier", CodeInvalidArg)
	ErrTierNotPurchasable = runtime.NewError("tier cannot be purchased", CodeInvalidArg)
	ErrInsufficientGems   = runtime.NewError("insufficient gems", CodeInvalidArg)
	ErrInsufficientGold   = runtime.NewError("insufficient gold", CodeInvalidArg)
	ErrItemAlreadyOwned   = runtime.NewError("item already owned", CodeInvalidArg)
	ErrItemNotAvailable   = runtime.NewError("item not currently available", CodeInvalidArg)
	ErrInvalidShopItem    = runtime.NewError("invalid shop item", CodeInvalidArg)
	ErrWrongItemType      = runtime.NewError("wrong item type for RPC", CodeInvalidArg)
)
