package checks

import (
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// familyV4 and familyV6 are the netlink address-family selectors for the route
// query.
const (
	familyV4 = netlink.FAMILY_V4
	familyV6 = netlink.FAMILY_V6
)

// routeNexthopDead and routeNexthopLinkDown are the kernel next-hop flags that
// mark a route or multipath hop unusable.
const (
	routeNexthopDead     = unix.RTNH_F_DEAD
	routeNexthopLinkDown = unix.RTNH_F_LINKDOWN
)
