//go:build darwin

package daemon

import (
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
)

func init() {
	registerAdminTemplate(adminTemplate{
		name:      "diag_whoami",
		platforms: []string{"darwin"},
		derive:    func(map[string]string) (adminDerived, error) { return adminDerived{}, nil },
		script:    "id -u",
		timeout:   10 * time.Second,
		summary: map[string]string{
			"zh": agenttext.T(agenttext.ZH, "admin_run.diag_whoami", nil),
			"en": agenttext.T(agenttext.EN, "admin_run.diag_whoami", nil),
		},
		initiators: adminWeb | adminAgent,
	})
}
