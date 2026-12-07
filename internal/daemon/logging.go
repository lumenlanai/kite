package daemon

import (
	"io"
	"os"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// newFileLogger 构建一个把 production JSON 日志写进给定 io.Writer 的 zap.Logger。
//
// 用于 Windows 把 daemon 日志落持久文件（脱离控制台后 stderr 无人接）。编码 / 级别与 zap.NewProduction
// 对齐（JSON、Info 起、含 caller/stacktrace），只换 sink。w 实现 io.Writer 即可；不实现 Sync 时
// zapcore.AddSync 会补一个 no-op Sync（文件写已即时 flush，足够客户机排查）。
func newFileLogger(w io.Writer) *zap.Logger {
	cfg := zap.NewProductionEncoderConfig()
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(cfg),
		secretLogSink{w: zapcore.AddSync(w)}, // 密钥交付 ⑤：日志写出前过一遍出口守卫
		zap.NewAtomicLevelAt(zapcore.InfoLevel),
	)
	return zap.New(core, zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel))
}

// newStderrLogger 等价于 zap.NewProduction（JSON、Info 级、采样、Error 带栈），只是 writer 外面包了一层
// 密钥交付的出口守卫（secretLogSink）：日志里出现已交付给会话的值或其已知变形，写出之前就换成遮罩。
func newStderrLogger() *zap.Logger {
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
		secretLogSink{w: zapcore.Lock(os.Stderr)},
		zap.NewAtomicLevelAt(zapcore.InfoLevel),
	)
	core = zapcore.NewSamplerWithOptions(core, time.Second, 100, 100)
	return zap.New(core, zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel), zap.ErrorOutput(zapcore.Lock(os.Stderr)))
}
