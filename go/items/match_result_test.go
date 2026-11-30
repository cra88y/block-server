package items

import "testing"

func TestClampMatchDurationSec(t *testing.T) {
	active := &ActiveMatch{StartTime: 1_000_000}
	now := int64(1_060_000) // 60s elapsed

	if got := clampMatchDurationSec(active, 0, now); got != 60 {
		t.Fatalf("missing client duration should fallback to server 60s, got %d", got)
	}
	if got := clampMatchDurationSec(active, 45, now); got != 45 {
		t.Fatalf("active play with pause (45s <= 60s) should be preserved, got %d", got)
	}
	if got := clampMatchDurationSec(active, 3600, now); got != 60 {
		t.Fatalf("spoofed client duration (3600s > 60s) must clamp to 60s, got %d", got)
	}
	if got := clampMatchDurationSec(nil, -5, now); got != 0 {
		t.Fatalf("negative duration without active match must clamp to 0, got %d", got)
	}
}

func TestRoundDurationPlausible(t *testing.T) {
	start := int64(1_000_000)
	earned := RoundRecord{TokensGranted: 1}
	died := RoundRecord{TokensGranted: 0}

	cases := []struct {
		name     string
		rounds   []RoundRecord
		clientMs int64
		elapsed  int64
		want     bool
	}{
		{"honest first round", nil, 20_000, 20_000, true},
		{"omitted client duration fails closed", nil, 0, 60_000, false},
		{"client duration under floor", nil, 14_999, 60_000, false},
		{"late match-start notify absorbed", nil, 15_000, 11_000, true},
		{"instant forged report", nil, 15_000, 500, false},
		{"third earning round needs 45s minus tolerance", []RoundRecord{earned, earned}, 15_000, 39_000, false},
		{"third earning round at 40s passes", []RoundRecord{earned, earned}, 15_000, 40_000, true},
		{"quick death does not raise the bar", []RoundRecord{died}, 16_000, 24_000, true},
	}
	for _, c := range cases {
		active := &ActiveMatch{StartTime: start, Rounds: c.rounds}
		if got := roundDurationPlausible(active, c.clientMs, start+c.elapsed); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
