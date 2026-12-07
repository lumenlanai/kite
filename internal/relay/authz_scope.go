package relay

// hasScope 报告 scope 集是否含 want（精确串匹配；无通配、无层级继承——.write 不隐含 .read）。
func hasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}
