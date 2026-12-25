package relay

import (
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// logConvShape 记下对话记录形态诊断。认不出但已忽略的记录类型不影响显示，只记 info；
// 会让对话降级的才是警告。
func (a *App) logConvShape(ev wire.ConvShape) {
	level := zap.InfoLevel
	if ev.Fatal {
		level = zap.WarnLevel
	}
	a.log.Log(level, "relay: 对话记录形态不符", zap.String("session", ev.SessionID), zap.String("vendor", ev.Vendor), zap.String("version", ev.Version),
		zap.String("recordType", ev.RecordType), zap.String("field", ev.Field), zap.Bool("fatal", ev.Fatal), zap.Int("count", ev.Count))
}
