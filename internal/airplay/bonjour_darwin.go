//go:build darwin && cgo

package airplay

/*
#include <dns_sd.h>
#include <stdint.h>
#include <stdlib.h>

extern void bonjourAnswer(uintptr_t, DNSServiceFlags, DNSServiceErrorType, uint16_t, void *);
static void answer(DNSServiceRef ref, DNSServiceFlags flags, uint32_t ifindex,
    DNSServiceErrorType err, const char *name, uint16_t type, uint16_t class_,
    uint16_t len, const void *data, uint32_t ttl, void *context) {
    bonjourAnswer((uintptr_t)context, flags, err, len, (void *)data);
}
static DNSServiceErrorType watch(DNSServiceRef shared, DNSServiceRef *ref,
    uint32_t ifindex, const char *name, uint16_t type, uintptr_t handle) {
    *ref = shared;
    return DNSServiceQueryRecord(ref, kDNSServiceFlagsShareConnection, ifindex,
        name, type, kDNSServiceClass_IN, answer, (void *)handle);
}
*/
import "C"

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"reflect"
	"runtime/cgo"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() { systemBrowse = browseBonjour }

type bonjourState struct {
	records browseRecords
	err     error
}
type bonjourWatch struct {
	key    recordKey
	state  *bonjourState
	ref    C.DNSServiceRef
	handle cgo.Handle
}

// Bonjour returns uncompressed DNS wire RDATA. Escape individual labels when
// querying them again: a literal dot in a speaker name is not a label separator.
func bonjourTarget(data []byte) (string, string) {
	var labels, escaped []string
	for len(data) > 0 {
		n := int(data[0])
		data = data[1:]
		if n == 0 {
			return strings.Join(labels, ".") + ".", strings.Join(escaped, ".") + "."
		}
		if n > 63 || n > len(data) {
			break
		}
		label := string(data[:n])
		data = data[n:]
		labels = append(labels, label)
		escaped = append(escaped, strings.ReplaceAll(strings.ReplaceAll(label, `\`, `\\`), ".", `\.`))
	}
	return "", ""
}

//export bonjourAnswer
func bonjourAnswer(handle C.uintptr_t, flags C.DNSServiceFlags, code C.DNSServiceErrorType, length C.uint16_t, data unsafe.Pointer) {
	w := cgo.Handle(handle).Value().(*bonjourWatch)
	if code != 0 {
		if code != C.kDNSServiceErr_NoSuchRecord {
			w.state.err = fmt.Errorf("Bonjour query %s: %d", w.key.name, code)
		}
		return
	}
	r := dnsRecord{name: w.key.name, typ: w.key.typ, data: C.GoBytes(data, C.int(length))}
	if flags&C.kDNSServiceFlagsAdd != 0 {
		// The daemon maintains TTLs and sends explicit remove callbacks. A cached
		// record may be renewed without another add callback.
		r.ttl = ^uint32(0)
	}
	switch r.typ {
	case 12:
		r.target, _ = bonjourTarget(r.data)
		if r.target == "" {
			return
		}
	case 33:
		if len(r.data) < 7 {
			return
		}
		r.port = int(binary.BigEndian.Uint16(r.data[4:6]))
		r.target, _ = bonjourTarget(r.data[6:])
		if r.target == "" {
			return
		}
	}
	w.state.records.update([]dnsRecord{r}, time.Now())
}

func browseBonjour(ctx context.Context, iface *net.Interface, publish func(map[string]Device)) error {
	var shared C.DNSServiceRef
	if code := C.DNSServiceCreateConnection(&shared); code != 0 {
		return fmt.Errorf("Bonjour connection: %d", code)
	}
	defer C.DNSServiceRefDeallocate(shared)
	state := bonjourState{records: browseRecords{}}
	watches := map[recordKey]*bonjourWatch{}
	remove := func(k recordKey, w *bonjourWatch) {
		C.DNSServiceRefDeallocate(w.ref)
		w.handle.Delete()
		delete(watches, k)
		for record := range state.records {
			if record.name == k.name && record.typ == k.typ {
				delete(state.records, record)
			}
		}
	}
	defer func() {
		for k, w := range watches {
			remove(k, w)
		}
	}()
	fd := []unix.PollFd{{Fd: int32(C.DNSServiceRefSockFD(shared)), Events: unix.POLLIN}}
	var last map[string]Device
	for ctx.Err() == nil {
		wanted := map[recordKey]string{}
		for _, name := range []string{"_airplay._tcp.local.", "_raop._tcp.local."} {
			wanted[recordKey{name: name, typ: 12}] = name
		}
		for k, ptr := range state.records {
			if k.typ != 12 {
				continue
			}
			_, instance := bonjourTarget(ptr.record.data)
			for _, typ := range []uint16{16, 33} {
				wanted[recordKey{name: k.target, typ: typ}] = instance
			}
			if srv, ok := state.records[recordKey{name: k.target, typ: 33}]; ok {
				_, host := bonjourTarget(srv.record.data[6:])
				wanted[recordKey{name: strings.ToLower(srv.record.target), typ: 1}] = host
			}
		}
		for k, w := range watches {
			if _, ok := wanted[k]; !ok {
				remove(k, w)
			}
		}
		for k, name := range wanted {
			if watches[k] != nil {
				continue
			}
			w := &bonjourWatch{key: k, state: &state}
			w.handle = cgo.NewHandle(w)
			cName := C.CString(name)
			var ref C.DNSServiceRef
			code := C.watch(shared, &ref, C.uint32_t(iface.Index), cName, C.uint16_t(k.typ), C.uintptr_t(w.handle))
			C.free(unsafe.Pointer(cName))
			if code != 0 {
				w.handle.Delete()
				return fmt.Errorf("Bonjour watch %s: %d", name, code)
			}
			w.ref = ref
			watches[k] = w
		}
		devices := state.records.devices(time.Now(), func(string, uint16) {})
		if !reflect.DeepEqual(devices, last) {
			last = devices
			publish(devices)
		}
		// ProcessResult blocks if the shared descriptor is not readable. Poll so
		// cancellation can release all watches even on a completely quiet network.
		for ctx.Err() == nil {
			n, err := unix.Poll(fd, 250)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				return err
			}
			if n > 0 {
				break
			}
		}
		if ctx.Err() != nil {
			break
		}
		if code := C.DNSServiceProcessResult(shared); code != 0 {
			return fmt.Errorf("Bonjour response: %d", code)
		}
		if state.err != nil {
			return state.err
		}
	}
	return nil
}
