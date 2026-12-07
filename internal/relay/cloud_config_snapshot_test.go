package relay

import (
	"testing"

	"github.com/lumenlanai/kite/relay/relaytest/testfixture"
)

func TestConfigKeySnapshot(t *testing.T) {
	writeSnapshot(t, "../../contracts/relay-core-config-keys.json", "UPDATE_CORE_CONFIG_KEYS", testfixture.ConfigKeys(t, ".", "relay"))
}
