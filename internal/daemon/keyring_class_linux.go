package daemon

import (
	"errors"
	"strings"

	"github.com/godbus/dbus/v5"
	"github.com/zalando/go-keyring"
)

func classifyKeyringErr(err error) keyringClass {
	switch {
	case err == nil:
		return keyringOK
	case errors.Is(err, keyring.ErrNotFound):
		return keyringNotFound
	case errors.Is(err, errKeyringUnavailable), errors.Is(err, keyring.ErrUnsupportedPlatform), errors.Is(err, dbus.ErrClosed):
		return keyringUnavailable
	case errors.Is(err, errKeyringLocked), strings.HasPrefix(err.Error(), "failed to unlock correct collection"):
		return keyringLocked
	}
	var value dbus.Error
	var pointer *dbus.Error
	var name string
	if errors.As(err, &value) {
		name = value.Name
	} else if errors.As(err, &pointer) && pointer != nil {
		name = pointer.Name
	}
	switch name {
	case "org.freedesktop.Secret.Error.IsLocked":
		return keyringLocked
	case "org.freedesktop.DBus.Error.ServiceUnknown", "org.freedesktop.DBus.Error.NameHasNoOwner",
		"org.freedesktop.DBus.Error.NoServer", "org.freedesktop.DBus.Error.Disconnected",
		"org.freedesktop.DBus.Error.UnknownObject", "org.freedesktop.DBus.Error.UnknownMethod",
		"org.freedesktop.DBus.Error.AccessDenied", "org.freedesktop.DBus.Error.NoReply",
		"org.freedesktop.DBus.Error.TimedOut", "org.freedesktop.Secret.Error.NoSuchObject":
		return keyringUnavailable
	}
	if strings.HasPrefix(name, "org.freedesktop.DBus.Error.Spawn.") {
		return keyringUnavailable
	}
	return keyringOther
}
