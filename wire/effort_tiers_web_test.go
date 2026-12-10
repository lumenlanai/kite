package wire

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestEffortTiersMatchWeb(t *testing.T) {
	raw, err := os.ReadFile("../web/src/wire/effortTiers.ts")
	if err != nil {
		t.Fatal(err)
	}
	source := regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*`).ReplaceAllString(string(raw), "")
	rows := regexp.MustCompile(`\{\s*key:\s*'([^']+)',\s*aliases:\s*\[([^\]]*)\]\s*\}`).FindAllStringSubmatch(source, -1)
	if len(rows) != len(EffortTiers) {
		t.Fatalf("effortTiers.ts defines %d tiers, Go defines %d", len(rows), len(EffortTiers))
	}
	for i, tier := range EffortTiers {
		got := strings.Split(strings.ReplaceAll(rows[i][2], "'", ""), ",")
		for j := range got {
			got[j] = strings.TrimSpace(got[j])
		}
		if want := append([]string{tier.ID}, tier.Aliases...); rows[i][1] != tier.ID || !slices.Equal(got, want) {
			t.Errorf("tier %d: web = %q %q, Go = %q %q", i, rows[i][1], got, tier.ID, want)
		}
	}
}
