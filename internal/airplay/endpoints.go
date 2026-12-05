package airplay

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"time"
)

func lanPrefixes(interfaces []net.Interface) []netip.Prefix {
	var prefixes []netip.Prefix
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, addr := range addrs {
			if p, err := netip.ParsePrefix(addr.String()); err == nil && p.Addr().Is4() {
				prefixes = append(prefixes, p)
			}
		}
	}
	return prefixes
}

func orderEndpoints(device *Device, prefixes []netip.Prefix) {
	rank := func(ip netip.Addr) int {

		for _, p := range prefixes {
			if p.Contains(ip) {
				if ip.IsLinkLocalUnicast() {
					return 1
				}
				return 0
			}
		}
		if ip.IsLinkLocalUnicast() {
			return 3
		}
		return 2
	}
	slices.SortFunc(device.Endpoints, func(a, b netip.AddrPort) int {
		if n := cmp.Compare(rank(a.Addr()), rank(b.Addr())); n != 0 {
			return n
		}
		return a.Compare(b)
	})
	device.Endpoints = slices.Compact(device.Endpoints)
	if len(device.Endpoints) > 0 {
		first := device.Endpoints[0]
		device.Address, device.Port = first.Addr().String(), int(first.Port())
	}
}

// Each attempt establishes the complete operation on one endpoint, including
// the RTSP handshake. A TCP accept alone does not establish a working session.
func tryEndpoints[T any](ctx context.Context, device Device, open func(context.Context, Device) (T, error)) (T, error) {
	if len(device.Endpoints) == 0 {
		return open(ctx, device)
	}
	var failures []error
	var zero T
	for i, ep := range device.Endpoints {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		candidate := device
		candidate.Address, candidate.Port, candidate.Endpoints = ep.Addr().String(), int(ep.Port()), nil
		start := time.Now()
		attempt := ctx
		cancel := func() {}
		if deadline, ok := ctx.Deadline(); ok && i+1 < len(device.Endpoints) {
			// Reserve part of a bounded operation (e.g. a volume read) for
			// the other addresses if the first receiver never responds.
			attempt, cancel = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(device.Endpoints)-i))
		}
		value, err := open(attempt, candidate)
		cancel()
		TraceFrom(ctx).Log("endpoint", start, "endpoint=%s err=%v", ep, err)
		if err == nil {
			return value, nil
		}
		// Pairing challenges and explicit authentication denials apply to the receiver.
		if errors.Is(err, ErrPairingRequired) || errors.Is(err, errPairingRejected) {
			return zero, err
		}
		failures = append(failures, fmt.Errorf("%s: %w", ep, err))
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	return zero, errors.Join(failures...)
}
