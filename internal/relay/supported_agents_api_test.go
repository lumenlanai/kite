package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// /v1/agents/supported 把登记表里的图标与动作带给网页，网页按它给会话行首画智能体标识。
func TestSupportedAgentsCarryLooks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/agents/supported", nil)
	newTestApp().getSupportedAgents(c)
	var body struct {
		Agents []supportedAgentPublicView `json:"agents"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	got := map[string]supportedAgentPublicView{}
	for _, a := range body.Agents {
		got[a.Vendor] = a
	}
	for _, spec := range wire.SupportedVendors {
		v := got[spec.Vendor]
		if v.Icon != spec.Icon || v.IconMono != spec.IconMono || v.IconDark != spec.IconDark || v.Motion != spec.Motion {
			t.Errorf("%s：接口 %+v 与登记表 %+v 不一致", spec.Vendor, v, spec)
		}
	}
	if got["claude-code"].Icon == "" || got["claude-code"].Motion == "" {
		t.Fatalf("claude-code 应带图标与动作：%+v", got["claude-code"])
	}
}
