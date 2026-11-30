package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"block-server/errors"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
)

type RoundRecord struct {
	MatchID       string `json:"match_id"`
	RoundNumber   int    `json:"round_number"`
	PlayerWon     bool   `json:"player_won"`
	TokensGranted int    `json:"tokens_granted"` // what was actually banked; returned on idempotent replay
	DurationMs    int64  `json:"duration_ms"`    // anti-cheat telemetry
	Score         int    `json:"score"`          // anti-cheat height telemetry
	PiecesPlaced  int    `json:"pieces_placed"`  // anti-cheat pieces telemetry
	GrantedAt     int64  `json:"granted_at"`     // unix ms, audit trail
}

// Sent by the client after each round. IsSolo is derived server-side.
// Survived is the primary gate for earning tokens.
type RoundResultRequest struct {
	MatchID      string `json:"match_id"`
	RoundNumber  int    `json:"round_number"`  // 1-indexed; rounds outside TokenRoundCap earn 0
	PlayerWon    bool   `json:"player_won"`    // 1v1 only: true if player won the round
	Survived     bool   `json:"survived"`      // true if player's health > 0 at round end
	DurationMs   int64  `json:"duration_ms"`   // used for min duration check
	Score        int    `json:"score"`         // height telemetry
	PiecesPlaced int    `json:"pieces_placed"` // pieces telemetry
}

// RoundResultResponse is returned to the client to enable display reconciliation.
type RoundResultResponse struct {
	TokensGranted  int  `json:"tokens_granted"`
	RunningBalance int  `json:"running_balance"` // Server-authoritative running balance of Tokens
	ExchangesLeft  int  `json:"exchanges_left"`  // if 0, client should clamp future grant predictions
	Acknowledged   bool `json:"acknowledged"`    // true = new record banked; false = idempotent replay
}

// Banks tokens for a completed round. Idempotent by (match_id, round_number).
// Bank-only; token-to-lootbox exchange fires at match end.
func RpcReportRoundResult(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok {
		return "", errors.ErrNoUserIdFound
	}

	var req RoundResultRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		logger.Error("Failed to unmarshal round result: %v", err)
		return "", errors.ErrUnmarshal
	}

	if req.MatchID == "" || req.RoundNumber < 1 {
		return "", errors.ErrInvalidInput
	}

	// Reject rounds that are too short to be legitimate gameplay.
	const minRoundDurationMs = 15000 // 15 seconds
	if req.DurationMs > 0 && req.DurationMs < minRoundDurationMs {
		logger.Info("Round %d too short (%dms) for user %s — tokens set to 0",
			req.RoundNumber, req.DurationMs, userID)
		// Still record the round for cross-validation, but don't bank tokens
		req.Survived = false
	}

	// ErrMatchTooShort is acceptable here — a round can complete before minMatchDurationMs.
	activeMatch, err := validateActiveMatch(ctx, nk, logger, userID, req.MatchID)
	if err != nil && err != errors.ErrMatchTooShort {
		logger.Warn("Session validation failed for user %s: %v", userID, err)
		return "", err
	}
	if activeMatch == nil {
		return "", errors.ErrNoActiveMatch
	}

	// --- Idempotency check: return existing grant if already recorded ---
	for _, round := range activeMatch.Rounds {
		if round.RoundNumber == req.RoundNumber {
			logger.Info("Idempotent replay for user %s match %s round %d (granted %d tokens previously)",
				userID, req.MatchID, req.RoundNumber, round.TokensGranted)
			return marshalRoundResponse(ctx, nk, logger, userID, round.TokensGranted, false)
		}
	}

	cfg := GetEconomyConfig()
	isSolo := activeMatch.OpponentID == ""

	tokensGranted := 0
	if req.RoundNumber <= cfg.TokenRoundCap {
		if !req.Survived {
			// Died — no tokens regardless of mode
			tokensGranted = 0
		} else if isSolo {
			// Solo survived: 1 half-token
			tokensGranted = cfg.TokensPerSoloRound
		} else if req.PlayerWon {
			// 1v1 won: 2 half-tokens
			tokensGranted = cfg.TokensPerRoundWin
		} else {
			// 1v1 lost but survived: 1 half-token
			tokensGranted = cfg.TokensPerRoundLoss
		}
	}

	// Grant 0 if daily exchanges are exhausted.
	var dj DailyJourney
	var djObj *api.StorageObject
	var djErr error

	if tokensGranted > 0 {
		dj, djObj, djErr = getDailyJourneyState(ctx, logger, nk)
		if djErr == nil {
			if dj.ExchangesLeft <= 0 {
				tokensGranted = 0
				logger.Info("User %s has no exchanges left — round %d grants 0 tokens", userID, req.RoundNumber)
			}
		} else {
			logger.Warn("Could not read daily journey: %v", djErr)
		}
	}

	// Bank-only; exchange occurs at match conclusion.
	record := RoundRecord{
		MatchID:       req.MatchID,
		RoundNumber:   req.RoundNumber,
		PlayerWon:     req.PlayerWon,
		TokensGranted: tokensGranted,
		DurationMs:    req.DurationMs,
		Score:         req.Score,
		PiecesPlaced:  req.PiecesPlaced,
		GrantedAt:     time.Now().UnixMilli(),
	}

	activeMatch.Rounds = append(activeMatch.Rounds, record)
	activeMatch.TokensBanked += tokensGranted

	activeMatchBytes, err := json.Marshal(activeMatch)
	if err != nil {
		return "", errors.ErrMarshal
	}

	pending := NewPendingWrites()
	pending.AddStorageWrite(&runtime.StorageWrite{
		Collection:      storageCollectionActiveMatch,
		Key:             storageKeyCurrentMatch,
		UserID:          userID,
		Value:           string(activeMatchBytes),
		Version:         activeMatch.Version, // OCC protection
		PermissionRead:  0,
		PermissionWrite: 0,
	})
	if tokensGranted > 0 && djErr == nil {
		dj.RoundTokens += tokensGranted
		djBytes, _ := json.Marshal(dj)

		version := ""
		if djObj != nil {
			version = djObj.GetVersion()
		}

		pending.AddStorageWrite(&runtime.StorageWrite{
			Collection:      storageCollectionProgression,
			Key:             ProgressionKeyDailyJourney,
			UserID:          userID,
			Value:           string(djBytes),
			Version:         version,
			PermissionRead:  2,
			PermissionWrite: 0,
		})
	}

	if err := CommitPendingWrites(ctx, nk, logger, pending); err != nil {
		LogCriticalAlert(ctx, logger, "Commit failed for user round result", err, map[string]interface{}{
			"actor":       ResolveAnalyticsUID(userID),
			"roundNumber": req.RoundNumber,
		})
		return "", errors.ErrRoundCommit
	}

	logger.Info("Banked %d tokens for actor %s match %s round %d (won=%v, solo=%v)",
		tokensGranted, ResolveAnalyticsUID(userID), req.MatchID, req.RoundNumber, req.PlayerWon, isSolo)

	return marshalRoundResponse(ctx, nk, logger, userID, tokensGranted, true)
}

// Reads current token state and builds the response for both new and replayed grants.
func marshalRoundResponse(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, userID string, tokensGranted int, acknowledged bool) (string, error) {
	runningBalance := 0
	exchangesLeft := 0

	dj, _, err := getDailyJourneyState(ctx, logger, nk)
	if err == nil {
		runningBalance = dj.RoundTokens
		exchangesLeft = dj.ExchangesLeft
	} else {
		logger.Warn("Could not read daily journey for response: %v", err)
	}

	resp := RoundResultResponse{
		TokensGranted:  tokensGranted,
		RunningBalance: runningBalance,
		ExchangesLeft:  exchangesLeft,
		Acknowledged:   acknowledged,
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return "", errors.ErrMarshal
	}
	return string(b), nil
}
