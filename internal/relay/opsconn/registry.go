package opsconn

import "github.com/lumenlanai/kite/internal/relay/opscatalog"

func For(entry opscatalog.Entry, do Requester) Connector {
	tr := transport{do: do, entry: entry}
	switch entry.ID {
	case "cloudflare":
		return cloudflare{tr}
	case "postmark":
		return postmark{tr}
	case "aliyun":
		return aliyun{tr}
	case "volcengine":
		return volcengine{tr}
	case "github":
		return github{tr}
	}
	return nil
}

func Installed(id, tool string) (installed, reconciles bool) {
	switch id {
	case "aliyun", "volcengine":
		switch tool {
		case "ensure_network", "start_server", "stop_server", "create_server", "release_server":
			return true, true
		default:
			return true, false
		}
	case "postmark", "cloudflare", "github":
		return true, false
	}
	return false, false
}
