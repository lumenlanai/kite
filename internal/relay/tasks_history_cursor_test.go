package relay

import "testing"

// 历史游标换键之后：新游标记得出；旧版本（按 ended_at 编、没有标记）与坏串一律
// 当作「从头开始」，不报错。
func TestTaskHistoryCursorLegacyStartsFromFirstPage(t *testing.T) {
	if pos := decodeTaskHistoryCursor(""); pos != nil {
		t.Fatalf("空游标应是第一页，实际 %+v", pos)
	}
	legacy := encodeCursor(1700000000000000, "tk_old")
	if pos := decodeTaskHistoryCursor(legacy); pos != nil {
		t.Fatalf("旧游标应从头开始，实际解出 %+v", pos)
	}
	if pos := decodeTaskHistoryCursor("not-base64!!"); pos != nil {
		t.Fatalf("坏游标应从头开始，实际 %+v", pos)
	}
	fresh := encodeTaskHistoryCursor(1700000000000000, "tk_new")
	pos := decodeTaskHistoryCursor(fresh)
	if pos == nil || pos.Key != 1700000000000000 || pos.ID != "tk_new" {
		t.Fatalf("新游标解析 = %+v", pos)
	}
}
