package items

import (
	"context"
	"testing"

	"block-server/notify"
)

// The sync script runs this as its gate: the embedded config must strict-decode and every reference must resolve.
func TestEmbeddedConfigLoads(t *testing.T) {
	if err := LoadShopData(); err != nil {
		t.Fatal(err)
	}
}

func walletTotals(pw *PendingWrites) map[string]int64 {
	out := map[string]int64{}
	for _, wu := range pw.WalletUpdates {
		for k, v := range wu.Changeset {
			out[k] += v
		}
	}
	return out
}

// Level trees and IAP share one granter; treats were silently dropped before it existed.
func TestLevelTreeGrantsTreatsAndLootboxes(t *testing.T) {
	if err := LoadShopData(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const user = "11111111-1111-4111-8111-111111111111"

	pw, _, err := PrepareLevelRewards(ctx, nil, &stubLogger{}, user, "class_chain", 1, storageKeyClass, 0, NewInventoryMutator())
	if err != nil {
		t.Fatal(err)
	}
	if got := walletTotals(pw); got["treats"] != 5 || got["gems"] != 75 {
		t.Fatalf("class_chain level 1 wallet = %v, want gems 75 treats 5", got)
	}
	if pw.Payload == nil || pw.Payload.Wallet == nil || pw.Payload.Wallet.Treats != 5 {
		t.Fatalf("payload must report treats, got %+v", pw.Payload)
	}

	pw, _, err = PrepareLevelRewards(ctx, nil, &stubLogger{}, user, "pet_premium", 1, storageKeyPet, 1, NewInventoryMutator())
	if err != nil {
		t.Fatal(err)
	}
	if len(pw.StorageWrites) != 1 || pw.StorageWrites[0].Collection != storageCollectionLootboxes {
		t.Fatalf("pet_premium level 1 must create one lootbox, got %d writes", len(pw.StorageWrites))
	}
	if len(pw.Payload.Lootboxes) != 1 || pw.Payload.Lootboxes[0].Tier != "standard" {
		t.Fatalf("payload lootboxes = %+v", pw.Payload.Lootboxes)
	}
}

// Revoke must take back every currency the grant gave, not only base gems.
func TestCurrencyTotalsInvertsGrant(t *testing.T) {
	got := CurrencyTotals([]Reward{
		{Type: RewardTypeCurrency, ID: "gems", Amount: 500},
		{Type: RewardTypeCurrency, ID: "gold", Amount: 1000},
		{Type: "pet", ItemID: 1},
		{Type: RewardTypeLootbox, ID: "premium", Amount: 2},
	})
	if got["gems"] != 500 || got["gold"] != 1000 || len(got) != 2 {
		t.Fatalf("CurrencyTotals = %v", got)
	}
}

// The purchase ceremony renders this payload; a bundle whose payload drops its contents shows the buyer nothing.
func TestIAPGrantPayloadCarriesEveryReward(t *testing.T) {
	if err := LoadShopData(); err != nil {
		t.Fatal(err)
	}
	for _, p := range GetShopConfig().IAPProducts {
		var items, boxes int
		for _, r := range p.Rewards {
			switch r.Type {
			case RewardTypeCurrency:
			case RewardTypeLootbox:
				boxes += r.Amount
			default:
				items++
			}
		}
		payload := notify.NewRewardPayload("iap")
		err := PrepareGrant("11111111-1111-4111-8111-111111111111", p.Rewards, "iap_grant", p.ProductID, "purchase", NewPendingWrites(), NewInventoryMutator(), payload)
		if err != nil {
			t.Fatal(err)
		}
		gotItems := 0
		if payload.Inventory != nil {
			gotItems = len(payload.Inventory.Items)
		}
		if gotItems != items || len(payload.Lootboxes) != boxes {
			t.Fatalf("%s payload: %d items, %d boxes; want %d, %d", p.ProductID, gotItems, len(payload.Lootboxes), items, boxes)
		}
	}
}
