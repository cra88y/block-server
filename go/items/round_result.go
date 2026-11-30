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

	// ErrMatchTooShort is acceptable here — a round can complete before minMatchDurationMs. A settled match
	// still accepts a report that was in flight at submit; its tokens exchange at the next match end.
	activeMatch, err := validateActiveMatch(ctx, nk, logger, userID, req.MatchID)
	if err == errors.ErrMatchSettled && time.Now().UnixMilli()-activeMatch.SettledAt <= lateRoundReportWindowMs {
		err = nil
	}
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

	// Only survived rounds can earn, so only they are gated; gating deaths would flood the signal with honest play.
	// The round is still recorded (idempotency key) but banks nothing. Emitted at the attempt, not after commit:
	// this is a detection signal, so analytics can alert on a rising rate without blocking anyone.
	if nowMs := time.Now().UnixMilli(); req.Survived && !roundDurationPlausible(activeMatch, req.DurationMs, nowMs) {
		EmitServerTelemetry(logger, userID, "round_rejected", map[string]interface{}{
			"reason":             "implausible_duration",
			"match_id":           req.MatchID,
			"round_number":       req.RoundNumber,
			"client_duration_ms": req.DurationMs,
			"server_elapsed_ms":  nowMs - activeMatch.StartTime,
			"is_solo":            activeMatch.OpponentID == "",
		})
		req.Survived = false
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

	var dj DailyJourney
	var djObj *api.StorageObject
	if tokensGranted > 0 {
		// Fail the RPC rather than record a grant the balance never received: the round stays unrecorded,
		// so the retry can still bank it.
		if dj, djObj, err = getDailyJourneyState(ctx, logger, nk); err != nil {
			return "", err
		}
		if dj.ExchangesLeft <= 0 {
			tokensGranted = 0
			logger.Info("User %s has no exchanges left — round %d grants 0 tokens", userID, req.RoundNumber)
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
	if tokensGranted > 0 {
		dj.RoundTokens += tokensGranted
		djBytes, _ := json.Marshal(dj)

		pending.AddStorageWrite(&runtime.StorageWrite{
			Collection:      storageCollectionProgression,
			Key:             ProgressionKeyDailyJourney,
			UserID:          userID,
			Value:           string(djBytes),
			Version:         storageVersionOrCreate(djObj),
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

const (
	minRoundDurationMs = 15000
	// Absorbs notify_match_start arriving late (fire-and-forget on the client), so StartTime trails real play.
	matchStartLagToleranceMs = 5000
	// Several times the client's 8s round-report timeout (which includes the SDK retry), and short enough that
	// a settled match can't be reopened for reports later.
	lateRoundReportWindowMs = 30000
)

// Client DurationMs alone is forgeable (omit it or send 0), so the server wall clock must also cover every
// token-earning round banked so far. Cumulative, so delayed or retried reports never penalize honest players:
// arriving late only adds elapsed time. Zero-token rounds (deaths, capped rounds) don't raise the bar.
func roundDurationPlausible(activeMatch *ActiveMatch, clientDurationMs int64, nowMs int64) bool {
	if clientDurationMs < minRoundDurationMs {
		return false
	}
	earningRounds := int64(1)
	for _, r := range activeMatch.Rounds {
		if r.TokensGranted > 0 {
			earningRounds++
		}
	}
	return nowMs-activeMatch.StartTime >= earningRounds*minRoundDurationMs-matchStartLagToleranceMs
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
