package items

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"block-server/errors"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeNakama struct {
	runtime.NakamaModule
	storage           map[string]*api.StorageObject // key: userID|collection|key
	accounts          map[string]*api.Account
	deletedAccounts   []string
	deletedBoardRecs  []string
	appleValidateResp *api.ValidatePurchaseResponse
	appleValidateErr  error
	readErrAfter      map[string]int // key: collection|key -> successful reads remaining before returning error
	preMultiUpdate    func(f *fakeNakama)
}

func seedJSON(nk *fakeNakama, userID, collection, key string, v interface{}) {
	b, _ := json.Marshal(v)
	nk.storage[storageMapKey(userID, collection, key)] = &api.StorageObject{
		Collection: collection, Key: key, UserId: userID, Value: string(b), Version: "v1",
	}
}

func readJSON(t *testing.T, nk *fakeNakama, userID, collection, key string, v interface{}) {
	t.Helper()
	obj := nk.storage[storageMapKey(userID, collection, key)]
	if obj == nil {
		t.Fatalf("missing %s/%s", collection, key)
	}
	if err := json.Unmarshal([]byte(obj.Value), v); err != nil {
		t.Fatal(err)
	}
}

func newFakeNakama() *fakeNakama {
	return &fakeNakama{
		storage:      make(map[string]*api.StorageObject),
		accounts:     make(map[string]*api.Account),
		readErrAfter: make(map[string]int),
	}
}

func storageMapKey(userID, collection, key string) string {
	return userID + "|" + collection + "|" + key
}

func (f *fakeNakama) AccountGetId(_ context.Context, userID string) (*api.Account, error) {
	acc, ok := f.accounts[userID]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	return acc, nil
}

func (f *fakeNakama) AccountDeleteId(_ context.Context, userID string, _ bool) error {
	delete(f.accounts, userID)
	f.deletedAccounts = append(f.deletedAccounts, userID)
	return nil
}

func (f *fakeNakama) LeaderboardRecordDelete(_ context.Context, id, ownerID string) error {
	f.deletedBoardRecs = append(f.deletedBoardRecs, id+":"+ownerID)
	return nil
}

func (f *fakeNakama) StorageRead(_ context.Context, reads []*runtime.StorageRead) ([]*api.StorageObject, error) {
	var out []*api.StorageObject
	for _, r := range reads {
		ck := r.Collection + "|" + r.Key
		if rem, has := f.readErrAfter[ck]; has {
			if rem <= 0 {
				return nil, fmt.Errorf("injected storage read failure for %s", ck)
			}
			f.readErrAfter[ck] = rem - 1
		}
		if obj, ok := f.storage[storageMapKey(r.UserID, r.Collection, r.Key)]; ok {
			out = append(out, obj)
		}
	}
	return out, nil
}

func (f *fakeNakama) MultiUpdate(_ context.Context, _ []*runtime.AccountUpdate, storageWrites []*runtime.StorageWrite, _ []*runtime.StorageDelete, walletUpdates []*runtime.WalletUpdate, _ bool) ([]*api.StorageObjectAck, []*runtime.WalletUpdateResult, error) {
	if f.preMultiUpdate != nil {
		f.preMultiUpdate(f)
	}
	// Check OCC constraints before mutating state
	for _, w := range storageWrites {
		k := storageMapKey(w.UserID, w.Collection, w.Key)
		existing, exists := f.storage[k]
		if w.Version == "*" && exists {
			return nil, nil, fmt.Errorf("OCC version conflict on insert %s", k)
		}
		if w.Version != "" && w.Version != "*" && (!exists || existing.Version != w.Version) {
			return nil, nil, fmt.Errorf("OCC version mismatch %s", k)
		}
	}
	walletCopy := make(map[string]map[string]int64)
	for _, wu := range walletUpdates {
		acc, ok := f.accounts[wu.UserID]
		if !ok {
			return nil, nil, fmt.Errorf("account missing for %s", wu.UserID)
		}
		cur := make(map[string]int64)
		_ = json.Unmarshal([]byte(acc.Wallet), &cur)
		for c, delta := range wu.Changeset {
			cur[c] += delta
			if cur[c] < 0 {
				return nil, nil, &runtime.WalletNegativeError{}
			}
		}
		walletCopy[wu.UserID] = cur
	}

	var acks []*api.StorageObjectAck
	for _, w := range storageWrites {
		k := storageMapKey(w.UserID, w.Collection, w.Key)
		f.storage[k] = &api.StorageObject{
			Collection: w.Collection,
			Key:        w.Key,
			UserId:     w.UserID,
			Value:      w.Value,
			Version:    "v1",
		}
		acks = append(acks, &api.StorageObjectAck{Collection: w.Collection, Key: w.Key, UserId: w.UserID, Version: "v1"})
	}
	var walletResults []*runtime.WalletUpdateResult
	for _, wu := range walletUpdates {
		updated := walletCopy[wu.UserID]
		b, _ := json.Marshal(updated)
		f.accounts[wu.UserID].Wallet = string(b)
		walletResults = append(walletResults, &runtime.WalletUpdateResult{UserID: wu.UserID, Updated: updated})
	}
	return acks, walletResults, nil
}

func (f *fakeNakama) StorageWrite(_ context.Context, writes []*runtime.StorageWrite) ([]*api.StorageObjectAck, error) {
	var acks []*api.StorageObjectAck
	for _, w := range writes {
		k := storageMapKey(w.UserID, w.Collection, w.Key)
		f.storage[k] = &api.StorageObject{
			Collection: w.Collection,
			Key:        w.Key,
			UserId:     w.UserID,
			Value:      w.Value,
			Version:    "v1",
		}
		acks = append(acks, &api.StorageObjectAck{Collection: w.Collection, Key: w.Key, UserId: w.UserID, Version: "v1"})
	}
	return acks, nil
}

func (f *fakeNakama) StorageDelete(_ context.Context, deletes []*runtime.StorageDelete) error {
	for _, d := range deletes {
		delete(f.storage, storageMapKey(d.UserID, d.Collection, d.Key))
	}
	return nil
}

func (f *fakeNakama) StorageList(_ context.Context, _, userID, collection string, limit int, _ string) ([]*api.StorageObject, string, error) {
	var all []*api.StorageObject
	for _, obj := range f.storage {
		if obj.UserId == userID && (collection == "" || obj.Collection == collection) {
			all = append(all, obj)
		}
	}
	if limit > 0 && len(all) > limit {
		return all[:limit], "more", nil
	}
	return all, "", nil
}

func (f *fakeNakama) PurchaseValidateApple(_ context.Context, _, _ string, _ bool, _ ...string) (*api.ValidatePurchaseResponse, error) {
	return f.appleValidateResp, f.appleValidateErr
}

func makeTestReceiptJWS(appAccountToken, origTxID string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256"}`))
	payJSON, _ := json.Marshal(map[string]string{
		"appAccountToken":       appAccountToken,
		"originalTransactionId": origTxID,
	})
	pay := base64.RawURLEncoding.EncodeToString(payJSON)
	return hdr + "." + pay + ".c2ln"
}

func TestDeleteAccountInternalAnonymizesIAPAndErasesAllElse(t *testing.T) {
	nk := newFakeNakama()
	userID := "user-del-1"
	analyticsUID := "anon-uuid-999"
	CacheAnalyticsUID(userID, analyticsUID)
	t.Cleanup(func() { EvictAnalyticsUID(userID) })

	nk.accounts[userID] = &api.Account{User: &api.User{Id: userID}}
	grantJSON, _ := json.Marshal(IAPPurchaseGrant{
		OriginalTransactionId: "orig-tx-1",
		ProductId:             "gems_1",
		UserId:                userID,
		Jws:                   "secret-jws",
		Status:                "validated",
		GrantedAt:             1700000000,
	})
	_, _ = nk.StorageWrite(context.Background(), []*runtime.StorageWrite{
		{Collection: StorageCollectionIAPPurchases, Key: "orig-tx-1", UserID: userID, Value: string(grantJSON)},
		{Collection: storageCollectionInventory, Key: "pets", UserID: userID, Value: `{"items":[0]}`},
		{Collection: "future_collection_x", Key: "k1", UserID: userID, Value: `{"secret":"pii"}`},
	})

	if err := deleteAccountInternal(context.Background(), &stubLogger{}, nil, nk, userID); err != nil {
		t.Fatalf("deleteAccountInternal failed: %v", err)
	}

	if len(nk.deletedAccounts) != 1 || nk.deletedAccounts[0] != userID {
		t.Fatalf("expected Nakama account deletion, got %v", nk.deletedAccounts)
	}
	if len(nk.deletedBoardRecs) != len(AllLeaderboardIDs) {
		t.Fatalf("expected %d leaderboard deletions, got %d", len(AllLeaderboardIDs), len(nk.deletedBoardRecs))
	}
	if _, ok := nk.storage[storageMapKey(userID, "future_collection_x", "k1")]; ok {
		t.Fatal("expected set-complement deletion to remove unenumerated future collection")
	}
	anonObj, ok := nk.storage[storageMapKey("", StorageCollectionIAPPurchases, "orig-tx-1")]
	if !ok {
		t.Fatal("expected anonymized system IAP record to survive account deletion")
	}
	var anonGrant IAPPurchaseGrant
	_ = json.Unmarshal([]byte(anonObj.Value), &anonGrant)
	if anonGrant.UserId != "" || anonGrant.Jws != "" {
		t.Fatalf("expected PII stripped from anonymized grant, got %+v", anonGrant)
	}

	// Late Apple S2S refund against deleted user must transition anonymized record to revoked without error.
	if err := RevokeIAPPurchaseInternal(context.Background(), &stubLogger{}, nil, nk, userID, "orig-tx-1", "apple_s2s_refund"); err != nil {
		t.Fatalf("expected late anonymized revocation to succeed cleanly, got %v", err)
	}
	_ = json.Unmarshal([]byte(nk.storage[storageMapKey("", StorageCollectionIAPPurchases, "orig-tx-1")].Value), &anonGrant)
	if anonGrant.Status != "revoked" {
		t.Fatalf("expected anonymized grant status=revoked, got %q", anonGrant.Status)
	}
	if _, stillCached := analyticsUIDCache.Load(userID); stillCached {
		t.Fatal("expected analytics_uid cache eviction on delete")
	}
}

func TestRpcValidateIAPReceiptDeterminism(t *testing.T) {
	if err := LoadShopData(); err != nil {
		t.Fatalf("LoadShopData failed: %v", err)
	}
	nk := newFakeNakama()
	userID := "11111111-1111-4111-8111-111111111111"
	nk.accounts[userID] = &api.Account{User: &api.User{Id: userID, Metadata: `{}`}}
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, userID)

	// 1. Revoked existing grant finishes the transaction (ErrIAPRejected), never ErrInternalError (infinite retry).
	revokedJSON, _ := json.Marshal(IAPPurchaseGrant{
		OriginalTransactionId: "orig-revoked",
		ProductId:             "gems_1",
		UserId:                userID,
		Status:                "revoked",
	})
	_, _ = nk.StorageWrite(ctx, []*runtime.StorageWrite{{
		Collection: StorageCollectionIAPPurchases,
		Key:        "orig-revoked",
		UserID:     userID,
		Value:      string(revokedJSON),
	}})
	nk.appleValidateResp = &api.ValidatePurchaseResponse{
		ValidatedPurchases: []*api.ValidatedPurchase{{ProductId: "gems_1", TransactionId: "tx-1"}},
	}
	payloadRevoked, _ := json.Marshal(ValidateIAPPayload{
		ProductID:             "gems_1",
		JwsRepresentation:     makeTestReceiptJWS(userID, "orig-revoked"),
		TransactionId:         "tx-1",
		OriginalTransactionId: "orig-revoked",
	})
	if _, err := RpcValidateIAPReceipt(ctx, &stubLogger{}, nil, nk, string(payloadRevoked)); err != errors.ErrIAPRejected {
		t.Fatalf("expected ErrIAPRejected for revoked grant, got %v", err)
	}

	// 2. Mismatched appAccountToken must keep the transaction: it may be another account's purchase on this device.
	payloadMismatch, _ := json.Marshal(ValidateIAPPayload{
		ProductID:             "gems_1",
		JwsRepresentation:     makeTestReceiptJWS("22222222-2222-4222-8222-222222222222", "orig-other"),
		TransactionId:         "tx-2",
		OriginalTransactionId: "orig-other",
	})
	if _, err := RpcValidateIAPReceipt(ctx, &stubLogger{}, nil, nk, string(payloadMismatch)); err != errors.ErrIAPBindingMismatch {
		t.Fatalf("expected ErrIAPBindingMismatch for appAccountToken mismatch, got %v", err)
	}

	// 3. Refunded receipt flagged by Apple finishes the transaction.
	nk.appleValidateResp = &api.ValidatePurchaseResponse{
		ValidatedPurchases: []*api.ValidatedPurchase{{
			ProductId:     "gems_1",
			TransactionId: "tx-3",
			RefundTime:    &timestamppb.Timestamp{Seconds: 1700000500},
		}},
	}
	payloadRefund, _ := json.Marshal(ValidateIAPPayload{
		ProductID:             "gems_1",
		JwsRepresentation:     makeTestReceiptJWS(userID, "orig-refund-apple"),
		TransactionId:         "tx-3",
		OriginalTransactionId: "orig-refund-apple",
	})
	if _, err := RpcValidateIAPReceipt(ctx, &stubLogger{}, nil, nk, string(payloadRefund)); err != errors.ErrIAPRejected {
		t.Fatalf("expected ErrIAPRejected for Apple refunded purchase, got %v", err)
	}

	// 4. Freeze gate (ENABLE_IAP=false for non-admin) must return retryable code 14.
	t.Setenv("ENABLE_IAP", "false")
	if _, err := RpcValidateIAPReceipt(ctx, &stubLogger{}, nil, nk, string(payloadRefund)); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected retryable gate error when ENABLE_IAP=false, got %v", err)
	}
}

func TestScrubPayloadUserIDsUsesSeveredUID(t *testing.T) {
	CacheAnalyticsUID("raw-u1", "anon-u1")
	CacheAnalyticsUID("raw-u2", "anon-u2")
	t.Cleanup(func() {
		EvictAnalyticsUID("raw-u1")
		EvictAnalyticsUID("raw-u2")
	})

	scrubbed := scrubPayloadUserIDs(`{"action":"send_invite","from_user_id":"raw-u1","to_user_id":"raw-u2"}`)
	if strings.Contains(scrubbed, "raw-u1") || strings.Contains(scrubbed, "raw-u2") {
		t.Fatalf("expected raw peer IDs replaced with analytics UIDs, got %s", scrubbed)
	}
	if !strings.Contains(scrubbed, "anon-u1") || !strings.Contains(scrubbed, "anon-u2") {
		t.Fatalf("expected severed analytics UIDs in payload, got %s", scrubbed)
	}

	matchScrubbed := scrubPayloadUserIDs(`{"match_id":"m1","winner_id":"raw-u1","loser_id":"raw-u2","reporter_id":"raw-u1","opponent_id":"unknown"}`)
	if strings.Contains(matchScrubbed, "raw-u1") || strings.Contains(matchScrubbed, "raw-u2") {
		t.Fatalf("expected match payload user IDs scrubbed, got %s", matchScrubbed)
	}
	if !strings.Contains(matchScrubbed, `"winner_id":"anon-u1"`) || !strings.Contains(matchScrubbed, `"loser_id":"anon-u2"`) || !strings.Contains(matchScrubbed, `"opponent_id":"unknown"`) {
		t.Fatalf("unexpected scrubbed match payload: %s", matchScrubbed)
	}
}

func TestRpcPurchaseLootboxOCCIdempotency(t *testing.T) {
	if err := LoadShopData(); err != nil {
		t.Fatalf("LoadShopData failed: %v", err)
	}
	cfg := GetShopConfig()
	var chosenTier string
	var chosenPrice int
	for k, def := range cfg.LootboxTiers {
		if def.PriceGems > 0 {
			chosenTier = k
			chosenPrice = def.PriceGems
			break
		}
	}
	if chosenTier == "" {
		t.Fatal("expected at least one gem-purchasable lootbox tier in shop.json")
	}

	nk := newFakeNakama()
	userID := "user-lb-buy-1"
	startGems := int64(chosenPrice + 500)
	nk.accounts[userID] = &api.Account{
		User:   &api.User{Id: userID, Metadata: `{}`},
		Wallet: fmt.Sprintf(`{"gems":%d,"gold":0}`, startGems),
	}
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, userID)
	payload := fmt.Sprintf(`{"tier":%q,"request_id":"req-lb-idem-1"}`, chosenTier)

	resp1, err := RpcPurchaseLootbox(ctx, &stubLogger{}, nil, nk, payload)
	if err != nil {
		t.Fatalf("first RpcPurchaseLootbox failed: %v", err)
	}
	resp2, err := RpcPurchaseLootbox(ctx, &stubLogger{}, nil, nk, payload)
	if err != nil {
		t.Fatalf("idempotent RpcPurchaseLootbox replay failed: %v", err)
	}
	if resp1 != resp2 {
		t.Fatalf("expected identical replay response, got %s vs %s", resp1, resp2)
	}

	var w map[string]int64
	_ = json.Unmarshal([]byte(nk.accounts[userID].Wallet), &w)
	if w["gems"] != startGems-int64(chosenPrice) {
		t.Fatalf("expected gems=%d after 2 idempotent calls, got %d", startGems-int64(chosenPrice), w["gems"])
	}

	// Simulate concurrent race: another worker commits request_id into shop_history before our MultiUpdate.
	var cachedBox Lootbox
	_ = json.Unmarshal([]byte(resp1), &cachedBox)
	racePayload := fmt.Sprintf(`{"tier":%q,"request_id":"req-lb-race-1"}`, chosenTier)
	raceEntry, _ := json.Marshal(PurchaseLogEntry{
		RequestId: "req-lb-race-1",
		ItemId:    chosenTier + "_lootbox",
		Success:   true,
		Lootbox:   &cachedBox,
	})
	injected := false
	nk.preMultiUpdate = func(f *fakeNakama) {
		if !injected {
			injected = true
			f.storage[storageMapKey(userID, storageCollectionShopHistory, "req-lb-race-1")] = &api.StorageObject{
				Collection: storageCollectionShopHistory,
				Key:        "req-lb-race-1",
				UserId:     userID,
				Value:      string(raceEntry),
				Version:    "v1",
			}
		}
	}
	respRace, err := RpcPurchaseLootbox(ctx, &stubLogger{}, nil, nk, racePayload)
	if err != nil {
		t.Fatalf("expected OCC race replay to succeed via findCommittedPurchase, got %v", err)
	}
	if respRace != resp1 {
		t.Fatalf("expected OCC race fallback to return committed lootbox %s, got %s", resp1, respRace)
	}
}

func TestRpcOpenLootboxCreditsDuplicatesAndRejectsCompileErrors(t *testing.T) {
	if err := LoadShopData(); err != nil {
		t.Fatalf("LoadShopData failed: %v", err)
	}
	cfg := GetShopConfig()
	cfg.ItemPools["test_dup_pool"] = []PoolItem{{Type: "background", ID: 999}}
	cfg.DuplicateFallbacks["test_dup_pool"] = DuplicateFallback{Currency: "gems", Amount: 77}
	cfg.LootboxTiers["test_dup_tier"] = LootboxTierDef{
		DropTable: DropTable{
			Gold:      DropRange{Min: 25, Max: 25},
			ItemPools: []PoolRef{{Pool: "test_dup_pool", Chance: 1.0}},
		},
	}
	t.Cleanup(func() {
		delete(cfg.ItemPools, "test_dup_pool")
		delete(cfg.DuplicateFallbacks, "test_dup_pool")
		delete(cfg.LootboxTiers, "test_dup_tier")
	})

	nk := newFakeNakama()
	userID := "user-lb-open-1"
	nk.accounts[userID] = &api.Account{
		User:   &api.User{Id: userID, Metadata: `{}`},
		Wallet: `{"gems":10,"gold":5}`,
	}
	// Own item 999 so the guaranteed pool roll triggers DuplicateFallback -> +77 gems.
	invBytes, _ := json.Marshal(InventoryData{Items: []uint32{999}})
	_, _ = nk.StorageWrite(context.Background(), []*runtime.StorageWrite{{
		Collection: storageCollectionInventory,
		Key:        storageKeyBackground,
		UserID:     userID,
		Value:      string(invBytes),
	}})
	lb1Bytes, _ := json.Marshal(Lootbox{ID: "lb-dup-1", Tier: "test_dup_tier", Opened: false})
	_, _ = nk.StorageWrite(context.Background(), []*runtime.StorageWrite{{
		Collection: storageCollectionLootboxes,
		Key:        "lb-dup-1",
		UserID:     userID,
		Value:      string(lb1Bytes),
	}})

	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, userID)
	if _, err := RpcOpenLootbox(ctx, &stubLogger{}, nil, nk, `{"id":"lb-dup-1"}`); err != nil {
		t.Fatalf("RpcOpenLootbox duplicate test failed: %v", err)
	}
	var w map[string]int64
	_ = json.Unmarshal([]byte(nk.accounts[userID].Wallet), &w)
	if w["gold"] != 30 || w["gems"] != 87 {
		t.Fatalf("expected gold=30 (5+25) and gems=87 (10+77 duplicate fallback), got %+v", w)
	}

	// Second check: unowned item drop triggers CompileWrites; storage error must abort RPC.
	nk.storage[storageMapKey(userID, storageCollectionInventory, storageKeyBackground)].Value = `{"items":[]}`
	seedJSON(nk, userID, storageCollectionLootboxes, "lb-err-2", Lootbox{ID: "lb-err-2", Tier: "test_dup_tier", Opened: false})
	// Let getOwnedItemsForLootbox pass once, then fail inside mutator.CompileWrites.
	nk.readErrAfter[storageCollectionInventory+"|"+storageKeyBackground] = 1
	if _, err := RpcOpenLootbox(ctx, &stubLogger{}, nil, nk, `{"id":"lb-err-2"}`); err != errors.ErrInternalError {
		t.Fatalf("expected ErrInternalError when CompileWrites fails, got %v", err)
	}
}

func TestRpcReportRoundResultFailsClosedOnDailyJourneyReadError(t *testing.T) {
	nk := newFakeNakama()
	userID := "user-rr-1"
	nk.accounts[userID] = &api.Account{
		User:   &api.User{Id: userID, Metadata: `{}`},
		Wallet: `{"gems":0,"gold":0}`,
	}
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, userID)

	activeMatch := ActiveMatch{MatchID: "m-rr-1", StartTime: time.Now().Add(-30 * time.Second).UnixMilli()}
	seedJSON(nk, userID, storageCollectionActiveMatch, storageKeyCurrentMatch, activeMatch)
	seedJSON(nk, userID, storageCollectionProgression, ProgressionKeyDailyJourney, DailyJourney{ExchangesLeft: 5, RoundTokens: 2})
	nk.readErrAfter[storageCollectionProgression+"|"+ProgressionKeyDailyJourney] = 0

	payload := `{"match_id":"m-rr-1","round_number":1,"survived":true,"duration_ms":20000,"score":100,"pieces_placed":10}`
	if _, err := RpcReportRoundResult(ctx, &stubLogger{}, nil, nk, payload); err == nil {
		t.Fatal("expected a retryable error: recording the round would claim a grant the balance never received")
	}
	var after DailyJourney
	readJSON(t, nk, userID, storageCollectionProgression, ProgressionKeyDailyJourney, &after)
	if after.ExchangesLeft != 5 || after.RoundTokens != 2 {
		t.Fatalf("expected DailyJourney untouched on read error, got %+v", after)
	}
	var match ActiveMatch
	readJSON(t, nk, userID, storageCollectionActiveMatch, storageKeyCurrentMatch, &match)
	if len(match.Rounds) != 0 {
		t.Fatalf("expected round left unrecorded so a retry can bank it, got %+v", match)
	}
}

func TestRpcReportRoundResultAppliesDailyResetBeforeBanking(t *testing.T) {
	nk := newFakeNakama()
	userID := "user-rr-2"
	nk.accounts[userID] = &api.Account{User: &api.User{Id: userID, Metadata: `{}`}, Wallet: `{}`}
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, userID)

	yesterday := time.Now().UTC().Add(-36 * time.Hour).Unix()
	seedJSON(nk, userID, storageCollectionActiveMatch, storageKeyCurrentMatch, ActiveMatch{MatchID: "m-rr-2", StartTime: time.Now().Add(-30 * time.Second).UnixMilli()})
	seedJSON(nk, userID, storageCollectionProgression, ProgressionKeyDailyJourney, DailyJourney{ExchangesLeft: 0, RoundTokens: 5, ResetUnix: yesterday})

	payload := `{"match_id":"m-rr-2","round_number":1,"survived":true,"duration_ms":20000}`
	if _, err := RpcReportRoundResult(ctx, &stubLogger{}, nil, nk, payload); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var after DailyJourney
	readJSON(t, nk, userID, storageCollectionProgression, ProgressionKeyDailyJourney, &after)
	grant := GetEconomyConfig().TokensPerSoloRound
	if after.RoundTokens != grant || after.ExchangesLeft != GetEconomyConfig().TokenExchangesPerDay || after.ResetUnix <= yesterday {
		t.Fatalf("expected yesterday's exhausted state reset before banking %d tokens, got %+v", grant, after)
	}
}

func TestBoundedUIDCacheRotationAndPromotion(t *testing.T) {
	c := newBoundedUIDCache(2)
	c.Store("u1", "a1")
	c.Store("u2", "a2")
	c.Store("u3", "a3") // Rotates u1,u2 -> prev; u3 -> curr

	// Reading u1 from prev promotes it to curr so u1 survives the next rotation.
	if v, ok := c.Load("u1"); !ok || v != "a1" {
		t.Fatalf("expected promoted u1=a1, got %q (%v)", v, ok)
	}
	c.Store("u4", "a4") // Rotates curr(u3,u1) -> prev; u2 is dropped cleanly.
	if _, ok := c.Load("u2"); ok {
		t.Fatal("expected cold u2 to be evicted after second generation rotation")
	}
	if v, ok := c.Load("u1"); !ok || v != "a1" {
		t.Fatalf("expected promoted u1 to survive second rotation, got %q (%v)", v, ok)
	}
}

func TestRunMatchAsyncBackpressureAndTimeout(t *testing.T) {
	// 1. Saturate telemetry semaphore to verify telemetry drops immediately while critical work is unaffected.
	for i := 0; i < matchTelemetryMaxWorkers; i++ {
		matchTelemetrySem <- struct{}{}
	}
	defer func() {
		for len(matchTelemetrySem) > 0 {
			<-matchTelemetrySem
		}
	}()
	telemetryRan := false
	start := time.Now()
	runMatchAsync(&stubLogger{}, false, func(_ context.Context) {
		telemetryRan = true
	})
	if telemetryRan || time.Since(start) > 50*time.Millisecond {
		t.Fatalf("expected immediate non-blocking drop when telemetry saturated (ran=%v elapsed=%v)", telemetryRan, time.Since(start))
	}

	// 2. Verify critical lane executes cleanly even while telemetry lane is 100% saturated.
	done := make(chan bool, 1)
	runMatchAsync(&stubLogger{}, true, func(asyncCtx context.Context) {
		_, hasDeadline := asyncCtx.Deadline()
		done <- hasDeadline
	})
	select {
	case hasDeadline := <-done:
		if !hasDeadline {
			t.Fatal("expected async worker context to carry bounded deadline")
		}
	case <-time.After(time.Second):
		t.Fatal("expected critical async worker not to block on saturated telemetry lane")
	}
}

func TestRpcPurchaseLootboxWalletNegativeRace(t *testing.T) {
	if err := LoadShopData(); err != nil {
		t.Fatalf("LoadShopData failed: %v", err)
	}
	cfg := GetShopConfig()
	var lbTier string
	var lbPrice int
	for k, def := range cfg.LootboxTiers {
		if def.PriceGems > 0 {
			lbTier = k
			lbPrice = def.PriceGems
			break
		}
	}
	if lbTier == "" {
		t.Fatal("expected gem-purchasable lootbox tier")
	}

	nk := newFakeNakama()
	userID := "user-neg-race-1"
	nk.accounts[userID] = &api.Account{
		User:   &api.User{Id: userID, Metadata: `{}`},
		Wallet: fmt.Sprintf(`{"gems":%d}`, lbPrice),
	}
	// Simulate concurrent spend draining gems between pre-check and MultiUpdate.
	nk.preMultiUpdate = func(f *fakeNakama) {
		f.accounts[userID].Wallet = `{"gems":0}`
	}
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, userID)
	payload := fmt.Sprintf(`{"tier":%q,"request_id":"req-race-neg-1"}`, lbTier)
	if _, err := RpcPurchaseLootbox(ctx, &stubLogger{}, nil, nk, payload); err != errors.ErrInsufficientGems {
		t.Fatalf("expected ErrInsufficientGems on concurrent wallet overdraft rollback, got %v", err)
	}
}

func TestRpcPurchaseCrossItemRequestIDRejected(t *testing.T) {
	if err := LoadShopData(); err != nil {
		t.Fatalf("LoadShopData failed: %v", err)
	}
	cfg := GetShopConfig()
	var lbTier string
	for k, def := range cfg.LootboxTiers {
		if def.PriceGems > 0 {
			lbTier = k
			break
		}
	}
	if lbTier == "" || len(cfg.ShopItems) == 0 {
		t.Fatal("expected enabled lootbox tier and shop item in shop.json")
	}
	shopItemID, _, _ := resolveShopItem(&cfg.ShopItems[0])

	nk := newFakeNakama()
	userID := "user-cross-req-1"
	nk.accounts[userID] = &api.Account{
		User:   &api.User{Id: userID, Metadata: `{}`},
		Wallet: `{"gems":5000,"gold":5000}`,
	}
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, userID)

	// 1. Purchase lootbox with request_id "req-cross-1".
	lbPayload := fmt.Sprintf(`{"tier":%q,"request_id":"req-cross-1"}`, lbTier)
	if _, err := RpcPurchaseLootbox(ctx, &stubLogger{}, nil, nk, lbPayload); err != nil {
		t.Fatalf("initial lootbox purchase failed: %v", err)
	}

	// 2. Reusing "req-cross-1" for a shop item must fail deterministically instead of replaying lootbox entry.
	shopPayload := fmt.Sprintf(`{"shop_item_id":%q,"request_id":"req-cross-1"}`, shopItemID)
	if _, err := RpcPurchaseShopItem(ctx, &stubLogger{}, nil, nk, shopPayload); err != errors.ErrInvalidInput {
		t.Fatalf("expected ErrInvalidInput when reusing request_id across items, got %v", err)
	}
}

func TestRpcValidateIAPReceiptConcurrentOCCReplay(t *testing.T) {
	if err := LoadShopData(); err != nil {
		t.Fatalf("LoadShopData failed: %v", err)
	}
	nk := newFakeNakama()
	userID := "33333333-3333-4333-8333-333333333333"
	nk.accounts[userID] = &api.Account{
		User:   &api.User{Id: userID, Metadata: `{}`},
		Wallet: `{"gems":0}`,
	}
	nk.appleValidateResp = &api.ValidatePurchaseResponse{
		ValidatedPurchases: []*api.ValidatedPurchase{{ProductId: "gems_1", TransactionId: "tx-occ-1"}},
	}
	grantedJSON, _ := json.Marshal(IAPPurchaseGrant{
		OriginalTransactionId: "orig-occ-1",
		ProductId:             "gems_1",
		UserId:                userID,
		Status:                IAPStatusValidated,
	})
	nk.preMultiUpdate = func(f *fakeNakama) {
		f.storage[storageMapKey(userID, StorageCollectionIAPPurchases, "orig-occ-1")] = &api.StorageObject{
			Collection: StorageCollectionIAPPurchases,
			Key:        "orig-occ-1",
			UserId:     userID,
			Value:      string(grantedJSON),
			Version:    "v1",
		}
	}

	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, userID)
	payload, _ := json.Marshal(ValidateIAPPayload{
		ProductID:             "gems_1",
		JwsRepresentation:     makeTestReceiptJWS(userID, "orig-occ-1"),
		TransactionId:         "tx-occ-1",
		OriginalTransactionId: "orig-occ-1",
	})
	resp, err := RpcValidateIAPReceipt(ctx, &stubLogger{}, nil, nk, string(payload))
	if err != nil || resp != `{"success":true}` {
		t.Fatalf("expected concurrent OCC race replay to return success, got resp=%q err=%v", resp, err)
	}
}

type captureFieldLogger struct {
	stubLogger
	fields map[string]interface{}
}

func (c *captureFieldLogger) WithField(key string, value interface{}) runtime.Logger {
	if c.fields == nil {
		c.fields = make(map[string]interface{})
	}
	c.fields[key] = value
	return c
}

func TestEmitTelemetryRecordNormalizesEmptyPayload(t *testing.T) {
	l := &captureFieldLogger{}
	emitTelemetryRecord(l, "anon-1", "session_start", 1234.5, "", false)
	raw, ok := l.fields["payload"].(json.RawMessage)
	if !ok || string(raw) != "{}" {
		t.Fatalf("expected empty payload normalized to {}, got %T (%q)", l.fields["payload"], string(raw))
	}

	l2 := &captureFieldLogger{}
	emitTelemetryRecord(l2, "anon-1", "session_start", 1234.5, "{not-json", false)
	raw2, ok2 := l2.fields["payload"].(json.RawMessage)
	if !ok2 || string(raw2) != "{}" {
		t.Fatalf("expected invalid JSON payload normalized to {}, got %T (%q)", l2.fields["payload"], string(raw2))
	}
}
