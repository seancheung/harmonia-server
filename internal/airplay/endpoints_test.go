package airplay

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func TestBrowseAdvertisedAddresses(t *testing.T) {
	now := time.Now()
	service := "Airport._airplay._tcp.local."
	cache := browseRecords{}
	lan := dnsRecord{name: "airport.local.", typ: 1, data: []byte{192, 168, 3, 94}, ttl: 30}
	link := dnsRecord{name: lan.name, typ: 1, data: []byte{169, 254, 50, 150}, ttl: 10}
	cache.update([]dnsRecord{
		{name: "_airplay._tcp.local.", typ: 12, target: service, ttl: 120},
		{name: "airport._airplay._tcp.local.", typ: 33, target: lan.name, port: 7000, ttl: 120},
		lan, link, lan,
	}, now)
	snapshot := func(at time.Time) Device {
		return cache.devices(at, func(string, uint16) {})["airport._airplay._tcp.local."]
	}
	d := snapshot(now)
	want := []netip.AddrPort{netip.MustParseAddrPort("192.168.3.94:7000"), netip.MustParseAddrPort("169.254.50.150:7000")}
	if !slices.Equal(d.Endpoints, want) || d.Address != "192.168.3.94" {
		t.Fatalf("bad first snapshot: %+v", d)
	}
	if got := snapshot(now.Add(11 * time.Second)).Endpoints; !slices.Equal(got, want[:1]) {
		t.Fatal("address expiration", got)
	}
	cache.update([]dnsRecord{link}, now.Add(12*time.Second))
	lan.ttl = 0
	cache.update([]dnsRecord{lan}, now.Add(13*time.Second))
	if got := snapshot(now.Add(13 * time.Second)).Endpoints; !slices.Equal(got, want[1:]) {
		t.Fatal("address goodbye", got)
	}
}

func TestEndpointOrderAcrossInterfaces(t *testing.T) {
	prefix := netip.MustParsePrefix("192.168.3.102/24")
	addr := netip.MustParseAddrPort
	a := Device{Type: "AirPlay 2", Endpoints: []netip.AddrPort{addr("10.0.0.1:7000"), addr("169.254.50.150:7000")}}
	b := Device{Type: "AirPlay 2", Endpoints: []netip.AddrPort{addr("192.168.3.94:7001"), a.Endpoints[0]}}
	for _, d := range []Device{preferDevice(a, b), preferDevice(b, a)} {
		orderEndpoints(&d, []netip.Prefix{prefix})
		want := []netip.AddrPort{b.Endpoints[0], a.Endpoints[0], a.Endpoints[1]}
		if !slices.Equal(d.Endpoints, want) || d.Address != "192.168.3.94" || d.Port != 7001 {
			t.Fatalf("order: %+v", d)
		}
	}
	b.Type = "AirPlay 1"
	if got := preferDevice(a, b); !slices.Equal(got.Endpoints, a.Endpoints) {
		t.Fatalf("mixed incompatible services: %+v", got)
	}
}

func TestEndpointFailurePolicy(t *testing.T) {
	first := netip.MustParseAddrPort("192.0.2.1:7000")
	next := netip.MustParseAddrPort("192.0.2.2:7001")
	d := Device{Endpoints: []netip.AddrPort{first, next}}
	for _, mode := range []string{"failure", "deadline", "cancel", "auth", "backoff"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
			defer cancel()
			calls := 0
			got, err := tryEndpoints(ctx, d, func(attempt context.Context, one Device) (string, error) {
				calls++
				if calls == 2 {
					if one.Port != 7001 || attempt.Err() != nil {
						t.Fatal("invalid recovery", one, attempt.Err())
					}
					return one.Address, nil
				}
				switch mode {
				case "auth":
					return "", ErrPairingRequired
				case "backoff":
					return "", errPairingRejected
				case "cancel":
					cancel()
					return "", ctx.Err()
				case "deadline":
					<-attempt.Done()
					return "", attempt.Err()
				default:
					return "", errors.New("connection failed during setup")
				}
			})
			switch mode {
			case "failure", "deadline":
				if err != nil || calls != 2 || got != next.Addr().String() {
					t.Fatalf("no fallback: %q, %v, attempts=%d", got, err, calls)
				}
			default:
				if err == nil || calls != 1 {
					t.Fatalf("unexpected retry: %v, attempts=%d", err, calls)
				}
			}
		})
	}
}

func TestAddressSetReplacement(t *testing.T) {
	now := time.Now()
	cache := browseRecords{}
	record := func(last byte) dnsRecord {
		return dnsRecord{name: "speaker.local.", typ: 1, ttl: 120, flush: true, data: []byte{192, 168, 1, last}}
	}
	cache.update([]dnsRecord{record(1), record(2)}, now)
	cache.update([]dnsRecord{record(2)}, now.Add(3*time.Second))
	cache.update([]dnsRecord{record(3)}, now.Add(3500*time.Millisecond))
	cache.devices(now.Add(5*time.Second), func(string, uint16) {})
	if len(cache) != 2 {
		t.Fatalf("unexpected RRset: %v", cache)
	}
	for _, key := range []string{"192.168.1.2", "192.168.1.3"} {
		if _, ok := cache[recordKey{name: "speaker.local.", typ: 1, target: key}]; !ok {
			t.Fatalf("lost refreshed address %s", key)
		}
	}
}
