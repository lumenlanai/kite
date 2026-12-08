//go:build darwin

package daemon

import "time"

func init() {
	registerAdminTemplate(adminTemplate{
		name:       "diag_whoami",
		platforms:  []string{"darwin"},
		derive:     func(map[string]string) (adminDerived, error) { return adminDerived{}, nil },
		script:     "id -u",
		timeout:    10 * time.Second,
		summary:    map[string]string{"zh": "读取管理员进程的用户编号", "en": "Read the administrator process user ID"},
		initiators: adminWeb | adminAgent,
	})
}
