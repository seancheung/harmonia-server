package airplay

import (
	"context"
	"maps"
	"net"
	"strings"
	"sync"
	"time"
)

type browseUpdate struct {
	iface      string
	devices    map[string]Device
	generation uint64
}

// Browse maintains a live DNS-SD view across active LAN interfaces.
func Browse(ctx context.Context, publish func(map[string]Device)) {
	type listener struct {
		cancel     context.CancelFunc
		generation uint64
		devices    map[string]Device
	}
	listeners := map[string]*listener{}
	updates := make(chan browseUpdate)
	var workers sync.WaitGroup
	var generation uint64
	var last map[string]Device
	snapshot := func() {
		devices := map[string]Device{}
		for _, l := range listeners {
			for id, d := range l.devices {
				if previous, ok := devices[id]; ok {
					d = preferDevice(previous, d)
				}
				devices[id] = d
			}
		}
		if !maps.Equal(last, devices) {
			last = maps.Clone(devices)
			publish(devices)
		}
	}
	reconcile := func() {
		interfaces, err := net.Interfaces()
		if err != nil {
			return
		}
		active := map[string]bool{}
		for _, iface := range interfaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagMulticast == 0 || iface.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
				continue
			}
			addrs, _ := iface.Addrs()
			for _, addr := range addrs {
				if ip, ok := addr.(*net.IPNet); ok && ip.IP.To4() != nil {
					active[iface.Name] = true
					break
				}
			}
			if !active[iface.Name] || listeners[iface.Name] != nil {
				continue
			}
			child, cancel := context.WithCancel(ctx)
			generation++
			gen := generation
			listeners[iface.Name] = &listener{cancel: cancel, generation: gen}
			workers.Add(1)
			go func() {
				defer workers.Done()
				send := func(devices map[string]Device) {
					select {
					case updates <- browseUpdate{iface.Name, devices, gen}:
					case <-child.Done():
					}
				}
				listenForDevices(child, &iface, send)
				send(nil)
			}()
		}
		for name, l := range listeners {
			if !active[name] {
				l.cancel()
				delete(listeners, name)
			}
		}
		snapshot()
	}
	reconcile()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	defer workers.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			reconcile()
		case u := <-updates:
			if l := listeners[u.iface]; l != nil && l.generation == u.generation {
				if u.devices == nil {
					l.cancel()
					delete(listeners, u.iface)
				} else {
					l.devices = u.devices
				}
				snapshot()
			}
		}
	}
}

type recordKey struct {
	name   string
	typ    uint16
	target string
}
type liveRecord struct {
	record  dnsRecord
	expires time.Time
}
type browseRecords map[recordKey]liveRecord

func (cache browseRecords) update(records []dnsRecord, now time.Time) {
	for _, r := range records {
		key := recordKey{name: r.name, typ: r.typ}
		switch r.typ {
		case 12:
			if r.name != "_airplay._tcp.local." && r.name != "_raop._tcp.local." {
				continue
			}
			key.target = strings.ToLower(r.target)
		case 16, 33:
			if !strings.HasSuffix(r.name, "._airplay._tcp.local.") && !strings.HasSuffix(r.name, "._raop._tcp.local.") {
				continue
			}
		case 1:
			if len(r.data) != 4 {
				continue
			}
		default:
			continue
		}
		if r.ttl == 0 {
			delete(cache, key)
		} else {
			cache[key] = liveRecord{r, now.Add(time.Duration(r.ttl) * time.Second)}
		}
	}
}

func (cache browseRecords) devices(now time.Time, ask func(string, uint16)) map[string]Device {
	for k, v := range cache {
		if !now.Before(v.expires) {
			delete(cache, k)
		}
	}
	services := map[string]*discoveredService{}
	hosts := map[string]string{}
	for k, v := range cache {
		if k.typ != 12 {
			continue
		}
		records := []dnsRecord{v.record}
		for _, typ := range []uint16{33, 16} {
			entry, ok := cache[recordKey{name: k.target, typ: typ}]
			if !ok {
				ask(v.record.target, typ)
				continue
			}
			records = append(records, entry.record)
			if typ == 33 {
				host := strings.ToLower(entry.record.target)
				if a, ok := cache[recordKey{name: host, typ: 1}]; ok {
					records = append(records, a.record)
				} else {
					ask(host, 1)
				}
			}
		}
		applyRecords(records, services, hosts, func(string, uint16) {})
	}
	result := map[string]Device{}
	for _, d := range devicesFromServices(services, hosts) {
		result[d.ID] = d
	}
	return result
}

func listenForDevices(ctx context.Context, iface *net.Interface, publish func(map[string]Device)) {
	group := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	conn, err := net.ListenMulticastUDP("udp4", iface, group)
	if err != nil {
		return
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if enableMulticastLoopback(conn) != nil {
		return
	}
	cache := browseRecords{}
	asked := map[recordKey]time.Time{}
	var nextQuery time.Time
	var last map[string]Device
	buffer := make([]byte, 65535)
	for ctx.Err() == nil {
		now := time.Now()
		ask := func(name string, typ uint16) {
			key := recordKey{name: name, typ: typ}
			if now.Sub(asked[key]) < time.Second {
				return
			}
			asked[key] = now
			packet := query(name, typ)
			packet[len(packet)-2] = 0 // Request multicast replies on the shared mDNS port.
			conn.WriteToUDP(packet, group)
		}
		if !now.Before(nextQuery) {
			clear(asked)
			ask("_airplay._tcp.local.", 12)
			ask("_raop._tcp.local.", 12)
			nextQuery = now.Add(30 * time.Second)
		}
		devices := cache.devices(now, ask)
		if !maps.Equal(last, devices) {
			last = devices
			publish(devices)
		}
		conn.SetReadDeadline(now.Add(time.Second))
		n, _, err := conn.ReadFromUDP(buffer)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if n < 12 || buffer[2]&0x80 == 0 {
			continue
		}
		records, err := dnsRecords(buffer[:n])
		if err == nil {
			cache.update(records, time.Now())
		}
	}
}
