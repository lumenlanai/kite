package configenv

import (
	"testing"
	"time"
)

func TestBooleanSyntaxAndDefaults(t *testing.T) {
	for _, tc := range []struct {
		input          string
		fallback, want bool
	}{
		{" yes ", false, true}, {" TRUE ", false, true}, {"1", false, true}, {"t", false, true},
		{" no ", true, false}, {" false ", true, false}, {"0", true, false}, {"f", true, false},
		{"", true, true}, {" \t", true, true}, {"invalid", true, true}, {"invalid", false, false},
	} {
		t.Run(tc.input, func(t *testing.T) {
			t.Setenv("KITE_CONFIG_TEST", tc.input)
			if got := Bool("KITE_CONFIG_TEST", tc.fallback); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}
func TestDurationAndCSVWhitespace(t *testing.T) {
	t.Setenv("KITE_CONFIG_TEST", " 2m ")
	if Duration("KITE_CONFIG_TEST", time.Second) != 2*time.Minute {
		t.Fatal("duration")
	}
	t.Setenv("KITE_CONFIG_TEST", "broken")
	if Duration("KITE_CONFIG_TEST", time.Second) != time.Second {
		t.Fatal("fallback")
	}
	got := SplitCSV(" a, , b ,")
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("%v", got)
	}
}
