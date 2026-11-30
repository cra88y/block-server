package items

import (
	"context"
	"testing"
	"time"

	"block-server/errors"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
)

func settledFixture(userID string, settledAgo time.Duration) (*fakeNakama, context.Context) {
	nk := newFakeNakama()
	nk.accounts[userID] = &api.Account{User: &api.User{Id: userID, Metadata: `{}`}, Wallet: `{}`}
	now := time.Now()
	seedJSON(nk, userID, storageCollectionActiveMatch, storageKeyCurrentMatch, ActiveMatch{
		MatchID: "m-settled", StartTime: now.Add(-2 * time.Minute).UnixMilli(), SettledAt: now.Add(-settledAgo).UnixMilli(),
	})
	seedJSON(nk, userID, storageCollectionProgression, ProgressionKeyDailyJourney, DailyJourney{
		ExchangesLeft: 3, ResetUnix: now.UTC().Unix(),
	})
	return nk, context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, userID)
}

const settledRoundPayload = `{"match_id":"m-settled","round_number":2,"survived":true,"duration_ms":20000}`

func TestRoundReportInFlightAtSubmitStillBanks(t *testing.T) {
	nk, ctx := settledFixture("user-settled-1", 5*time.Second)
	if _, err := RpcReportRoundResult(ctx, &stubLogger{}, nil, nk, settledRoundPayload); err != nil {
		t.Fatalf("a report landing just after submit must bank, got %v", err)
	}
	var dj DailyJourney
	readJSON(t, nk, "user-settled-1", storageCollectionProgression, ProgressionKeyDailyJourney, &dj)
	if dj.RoundTokens != GetEconomyConfig().TokensPerSoloRound {
		t.Fatalf("expected late round credited to the balance, got %+v", dj)
	}
	var lock ActiveMatch
	readJSON(t, nk, "user-settled-1", storageCollectionActiveMatch, storageKeyCurrentMatch, &lock)
	if len(lock.Rounds) != 1 || lock.SettledAt == 0 {
		t.Fatalf("expected round recorded on the still-settled lock (idempotency key), got %+v", lock)
	}
}

func TestRoundReportAfterSettledWindowIsRefused(t *testing.T) {
	nk, ctx := settledFixture("user-settled-2", time.Minute)
	if _, err := RpcReportRoundResult(ctx, &stubLogger{}, nil, nk, settledRoundPayload); err != errors.ErrMatchSettled {
		t.Fatalf("expected ErrMatchSettled once the window closes, got %v", err)
	}
}

func TestSettledMatchIsNeverStale(t *testing.T) {
	nk := newFakeNakama()
	seedJSON(nk, "u", storageCollectionActiveMatch, storageKeyCurrentMatch, ActiveMatch{
		MatchID: "m", StartTime: time.Now().Add(-2 * time.Hour).UnixMilli(), SettledAt: time.Now().UnixMilli(),
	})
	if _, err := validateActiveMatch(context.Background(), nk, &stubLogger{}, "u", "m"); err != errors.ErrMatchSettled {
		t.Fatalf("settled must win over stale, or submit would notify the opponent of a stale match; got %v", err)
	}
}

func TestProcessMatchRewardsAbortsOnDailyJourneyReadError(t *testing.T) {
	nk, ctx := settledFixture("user-settled-3", 0)
	before := nk.storage[storageMapKey("user-settled-3", storageCollectionProgression, ProgressionKeyDailyJourney)].Value
	nk.readErrAfter[storageCollectionProgression+"|"+ProgressionKeyDailyJourney] = 0
	req := &MatchResultRequest{MatchID: "m-settled"}
	if _, err := processMatchRewards(ctx, nk, &stubLogger{}, "user-settled-3", req, true, &ActiveMatch{MatchID: "m-settled"}); err == nil {
		t.Fatal("expected an error: continuing would overwrite the journey with zero values")
	}
	if after := nk.storage[storageMapKey("user-settled-3", storageCollectionProgression, ProgressionKeyDailyJourney)].Value; after != before {
		t.Fatalf("daily journey was modified on read error:\n before %s\n after  %s", before, after)
	}
}

func TestProcessMatchRewardsSettlesLockInRewardCommit(t *testing.T) {
	userID := "user-settled-4"
	nk := newFakeNakama()
	nk.accounts[userID] = &api.Account{User: &api.User{Id: userID, Metadata: `{}`}, Wallet: `{}`}
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, userID)
	match := ActiveMatch{MatchID: "m4", StartTime: time.Now().Add(-time.Minute).UnixMilli(),
		Rounds: []RoundRecord{{RoundNumber: 1, TokensGranted: 1}, {RoundNumber: 2, TokensGranted: 2}}}
	seedJSON(nk, userID, storageCollectionActiveMatch, storageKeyCurrentMatch, match)
	match.Version = "v1"

	if err := LoadGameData(); err != nil {
		t.Fatal(err)
	}
	req := &MatchResultRequest{MatchID: "m4"}
	for id := range GameData.Pets {
		req.EquippedPetID = id
		break
	}
	for id := range GameData.Classes {
		req.EquippedClassID = id
		break
	}
	result, err := processMatchRewards(ctx, nk, &stubLogger{}, userID, req, true, &match)
	if err != nil {
		t.Fatalf("processMatchRewards: %v", err)
	}
	var lock ActiveMatch
	readJSON(t, nk, userID, storageCollectionActiveMatch, storageKeyCurrentMatch, &lock)
	if lock.SettledAt == 0 || len(lock.Rounds) != 2 {
		t.Fatalf("expected lock settled with its rounds intact, got %+v", lock)
	}
	if result.Meta == nil || result.Meta.TokensEarned == nil || *result.Meta.TokensEarned != 3 {
		t.Fatalf("expected TokensEarned derived from rounds (3), got %+v", result.Meta)
	}
}

func TestConsensusReplaysCallersOwnVerdictAfterFailedRewardCommit(t *testing.T) {
	nk := newFakeNakama()
	active := &ActiveMatch{MatchID: "m-cas", OpponentID: "user-a", StartTime: time.Now().Add(-time.Minute).UnixMilli()}
	seedJSON(nk, systemUserID, storageCollectionSettlement, "m-cas", MatchSettlement{
		MatchID: "m-cas", Status: ConsensusResultOk, WinnerID: "user-b",
		SubmitterA: MatchResultRecord{UserID: "user-a"}, SubmitterB: &MatchResultRecord{UserID: "user-b", ClaimedWin: true},
	})
	_, result, err := resolveMatchConsensus(context.Background(), nk, &stubLogger{}, "user-b", active, &MatchResultRequest{MatchID: "m-cas", Won: true})
	if err != nil || result != ConsensusResultOk {
		t.Fatalf("second submitter's retry must keep its ok verdict, got %v %v", result, err)
	}
	_, result, _ = resolveMatchConsensus(context.Background(), nk, &stubLogger{}, "user-a", &ActiveMatch{MatchID: "m-cas", OpponentID: "user-b"}, &MatchResultRequest{MatchID: "m-cas"})
	if result != ConsensusResultResolved {
		t.Fatalf("the other submitter still resolves as late, got %v", result)
	}
}
