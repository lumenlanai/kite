package notify

import "testing"

// 登记过的每个通知类型都有归属：只有运营公告进 system，其余都进某个具体分类，没有「兜底 system」。
func TestEveryRegisteredTypeHasADestination(t *testing.T) {
	for _, typ := range []string{"bot.missed", "bot.failed", "bot.paused", "bot.result"} {
		target := TargetFor(typ, "notice", []byte(`{"botId":"bot_1","runId":"br_1"}`))
		if target.Kind != "bot" || target.Route("") != "/automations?automation=bot_1&run=br_1" {
			t.Errorf("%s destination = %+v", typ, target)
		}
	}
	for typ := range TargetKinds {
		got := CategoryForType(typ)
		if IsAnnouncementType(typ) {
			if got != CategorySystem {
				t.Errorf("公告类型 %q 应进 system，得到 %q", typ, got)
			}
			continue
		}
		if got == CategorySystem || !got.Valid() {
			t.Errorf("类型 %q 落进了 %q", typ, got)
		}
		if got == CategoryOther {
			t.Errorf("登记过的类型 %q 不该进 other（该给它一个明确的分类）", typ)
		}
	}
}
