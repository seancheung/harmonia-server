package airplay

import (
	"testing"
	"time"
)

func TestBrowseDeviceLifetime(t *testing.T) {
	now := time.Now()
	service := "AABBCCDDEEFF@Kitchen._raop._tcp.local."
	ptr := dnsRecord{name: "_raop._tcp.local.", typ: 12, target: service, ttl: 120}
	records := browseRecords{}
	ask := func(string, uint16) {}
	records.update([]dnsRecord{
		{name: "aabbccddeeff@kitchen._raop._tcp.local.", typ: 33, target: "speaker.local.", port: 5000, ttl: 120},
		{name: "speaker.local.", typ: 1, data: []byte{192, 168, 1, 2}, ttl: 10},
	}, now)
	if len(records.devices(now, ask)) != 0 {
		t.Fatal("unadvertised device")
	}
	records.update([]dnsRecord{ptr}, now)
	if d := records.devices(now, ask)["aa:bb:cc:dd:ee:ff"]; d.Name != "Kitchen" || d.Address != "192.168.1.2" {
		t.Fatalf("incomplete device: %+v", d)
	}
	ptr.ttl = 0
	records.update([]dnsRecord{ptr}, now)
	if len(records.devices(now, ask)) != 0 {
		t.Fatal("goodbye did not remove device")
	}
	ptr.ttl = 120
	records.update([]dnsRecord{ptr}, now)
	if len(records.devices(now.Add(10*time.Second), ask)) != 0 {
		t.Fatal("expired address still advertised")
	}
}
