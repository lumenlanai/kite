package sessiontools

// 桌面设备工具的名字。清单（说明文字）归公网插件，经 ext.ToolHooks.DesktopTools 提供；这里只留判断用的名字。
const (
	ListDevices     = "kite_list_devices"
	PairDevice      = "kite_pair_device"
	UpdateDevice    = "kite_update_device"
	RevokeDevice    = "kite_revoke_device"
	PingDevice      = "kite_ping_device"
	GetDeviceUsage  = "kite_get_device_usage"
	SetDeviceVolume = "kite_set_device_volume"
)

// IsDesktop reports whether name (after alias resolution) is a desktop device tool.
func IsDesktop(name string) bool {
	switch Canonical(name) {
	case ListDevices, PairDevice, UpdateDevice, RevokeDevice, PingDevice, GetDeviceUsage, SetDeviceVolume:
		return true
	}
	return false
}

// IsDesktopRead reports whether name is one of the read-only desktop device tools.
func IsDesktopRead(name string) bool {
	switch Canonical(name) {
	case ListDevices, GetDeviceUsage:
		return true
	}
	return false
}
