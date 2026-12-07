//go:build windows

package daemon

import "os"

// Go's portable FileMode does not expose whether a Windows DACL grants another principal read
// access. Until the daemon has a reviewed ACL evaluator, fail closed before reading the bearer;
// returning unavailable is safer than treating synthesized 0666 bits as proof of confidentiality.
func safeKimiQuotaCredentialInfo(os.FileInfo) bool {
	return false
}
