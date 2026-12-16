//go:build race

package relaytest

// raceBuild 表示当前二进制带竞态检测编译；AuditKinds 据此让 go list 复用同一份编译结果。
const raceBuild = true
