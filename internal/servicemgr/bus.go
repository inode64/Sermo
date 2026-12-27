package servicemgr

import (
	"context"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/godbus/dbus/v5"

	"sermo/internal/execx"
)

const (
	systemdDest      = "org.freedesktop.systemd1"
	managerPath      = dbus.ObjectPath("/org/freedesktop/systemd1")
	unitInterface    = systemdDest + ".Unit"
	serviceInterface = systemdDest + ".Service"
	systemBusSocket  = "/run/dbus/system_bus_socket"
	busReadTimeout   = 500 * time.Millisecond
)

// Keep injected runners, custom bus addresses and systemctl wrappers authoritative.
func nativeProperties(ctx context.Context, runner execx.Runner, unit string, properties ...string) (map[string]string, bool) {
	if _, ok := runner.(execx.CommandRunner); !ok || ctx.Err() != nil || os.Getenv("DBUS_SYSTEM_BUS_ADDRESS") != "" {
		return nil, false
	}
	path, err := (execx.OSLookup{}).LookPath(cmdSystemctl)
	if err != nil || (path != "/usr/bin/systemctl" && path != "/bin/systemctl") {
		return nil, false
	}
	return busProperties(ctx, systemBusSocket, systemdUnit(unit), properties...)
}

// A private socket bounds dialing, authentication and reads together. GetUnit
// only sees loaded units. Every inconclusive result falls back to systemctl.
func busProperties(ctx context.Context, socket, unit string, properties ...string) (map[string]string, bool) {
	ctx, cancel := context.WithTimeout(ctx, busReadTimeout)
	defer cancel()
	var dialer net.Dialer
	stream, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, false
	}
	conn, err := dbus.NewConn(stream, dbus.WithContext(ctx))
	if err != nil {
		_ = stream.Close()
		return nil, false
	}
	defer func() { _ = conn.Close() }()
	if conn.Auth(nil) != nil || conn.Hello() != nil {
		return nil, false
	}
	var path dbus.ObjectPath
	manager := conn.Object(systemdDest, managerPath)
	if err := manager.CallWithContext(ctx, systemdDest+".Manager.GetUnit", dbus.FlagNoAutoStart, unit).Store(&path); err != nil || !path.IsValid() {
		return nil, false
	}
	object := conn.Object(systemdDest, path)
	return readProperties(properties, func(iface, key string) (any, error) {
		var value dbus.Variant
		err := object.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", dbus.FlagNoAutoStart, iface, key).Store(&value)
		return value.Value(), err
	})
}

func readProperties(keys []string, get func(string, string) (any, error)) (map[string]string, bool) {
	values := make(map[string]string, len(keys))
	for _, key := range keys {
		iface := unitInterface
		if key == systemctlPropertyMainPID || key == systemctlPropertyCGroup {
			iface = serviceInterface
		}
		value, err := get(iface, key)
		if err != nil {
			return nil, false
		}
		switch v := value.(type) {
		case uint32:
			if key != systemctlPropertyMainPID {
				return nil, false
			}
			values[key] = strconv.FormatUint(uint64(v), 10)
		case string:
			if key == systemctlPropertyMainPID || (key != systemctlPropertyCGroup && v == "") {
				return nil, false
			}
			values[key] = v
		default:
			return nil, false
		}
	}
	return values, true
}
