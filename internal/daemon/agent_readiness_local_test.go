package daemon

import (
	"fmt"
	"os"
)

const localReadinessKey = "local-fixture-key"

// readinessFakeLocalBalance 让测试二进制自己充当「余额探测的伙伴进程」：看到的环境里有本机密钥才回有余额的应答，
// 并把「看到了」写到约定文件里，供用例断言伙伴进程确实拿到了该变量。
func readinessFakeLocalBalance() bool {
	if os.Getenv("KITE_READINESS_LOCAL_BALANCE") != "1" {
		return false
	}
	if seen := os.Getenv("KITE_READINESS_LOCAL_SEEN"); seen != "" {
		_ = os.WriteFile(seen, []byte(os.Getenv("DEEPSEEK_API_KEY")), 0o600)
	}
	if os.Getenv("DEEPSEEK_API_KEY") != localReadinessKey {
		fmt.Print(`{"status":401,"body":"{}"}`)
		return true
	}
	// 与 TestDeepSeekReadinessBalanceResponses「positive」同一份应答。
	fmt.Print(`{"status":200,"body":"{\"is_available\":true,\"balance_infos\":[{\"currency\":\"CNY\",\"total_balance\":\"0.01\"}]}"}`)
	return true
}
