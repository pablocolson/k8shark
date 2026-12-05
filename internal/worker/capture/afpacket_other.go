//go:build !linux

package capture

import (
	"errors"
	"log/slog"
)

// ErrUnsupported is returned when live capture is requested on a non-Linux host.
var ErrUnsupported = errors.New("live capture is only supported on linux; use --demo")

func newLive(iface string, snaplen int, ports Ports, log *slog.Logger) (PacketSource, error) {
	return nil, ErrUnsupported
}
