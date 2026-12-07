package convproj

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

type navFixtureHead struct {
	Head string `json:"head"`
	Cut  bool   `json:"cut"`
}
type navFixture struct {
	Items   []wire.ConvItem  `json:"items"`
	Weights []int64          `json:"weights"`
	Heads   []navFixtureHead `json:"heads"`
	Index   wire.ConvIndex   `json:"index"`
}

const navGoldenPath = "../../web/src/components/chat/testdata/nav-golden.json"

func makeNavFixture(items []wire.ConvItem) navFixture {
	f := navFixture{Items: items, Weights: []int64{}, Heads: []navFixtureHead{}}
	order := make([]*wire.ConvItem, len(items))
	for i := range items {
		order[i] = &items[i]
		f.Weights = append(f.Weights, NavWeight(&items[i]))
		h, c := NavHead(items[i].Text)
		f.Heads = append(f.Heads, navFixtureHead{h, c})
	}
	f.Index = BuildNavIndex(order, 0)
	return f
}
func TestNavGoldenFixture(t *testing.T) {
	raw, err := os.ReadFile(navGoldenPath)
	if err != nil {
		t.Fatal(err)
	}
	var f navFixture
	if err = json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	actual := makeNavFixture(f.Items)
	if !reflect.DeepEqual(f, actual) {
		t.Fatalf("navigation golden mismatch\ngot: %+v\nwant: %+v", actual, f)
	}
}
func TestGenNavGolden(t *testing.T) {
	if os.Getenv("KITE_GEN_NAV_GOLDEN") == "" {
		return
	}
	raw, err := os.ReadFile("../../web/src/api/chatFixtures/claude-e1c.json")
	if err != nil {
		t.Fatal(err)
	}
	var f webFixture
	if err = json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	items := append([]wire.ConvItem{}, f.Items[:10]...)
	items = append(items, wire.ConvItem{ID: "nav-terminal", Seq: int64(len(items) + 1), Kind: "user", Source: "terminal", Text: "终端发言"})
	items = append(items, wire.ConvItem{ID: "nav-session", Seq: int64(len(items) + 1), Kind: "user", Source: "terminal", Sender: &wire.ConvSender{Kind: "session"}, Text: "成员发言"})
	raw, err = json.MarshalIndent(makeNavFixture(items), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(navGoldenPath, append(raw, '\n'), 0644); err != nil {
		t.Fatal(err)
	}
}
