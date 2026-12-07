package daemon

import "github.com/godbus/dbus/v5"

var keyringProbe = func() error {
	_, err := dbus.SessionBus()
	return err
}
