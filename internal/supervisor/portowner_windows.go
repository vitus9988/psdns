//go:build windows

package supervisor

import (
	"encoding/binary"
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The socket owner tables are only exposed by iphlpapi; x/sys has no wrapper.
// NewLazySystemDLL loads strictly from System32, never from the working
// directory or PATH.
var (
	modIphlpapi             = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedUDPTable = modIphlpapi.NewProc("GetExtendedUdpTable")
	procGetExtendedTCPTable = modIphlpapi.NewProc("GetExtendedTcpTable")
)

const (
	udpTableOwnerPID         = 1 // UDP_TABLE_OWNER_PID
	tcpTableOwnerPIDListener = 3 // TCP_TABLE_OWNER_PID_LISTENER (listening sockets only)
)

// ownerTable describes one owner-PID table layout (iprtrmib.h / udpmib.h /
// tcpmib.h). Each table is a DWORD row count followed by fixed-size rows; the
// offsets locate the local address, the local port (a DWORD whose first two
// bytes hold the port in network byte order) and the owning PID inside a row.
type ownerTable struct {
	proc    *windows.LazyProc
	class   uintptr
	family  uint32
	rowSize int
	addrOff int
	addrLen int
	portOff int
	pidOff  int
}

var (
	udp4Table = ownerTable{procGetExtendedUDPTable, udpTableOwnerPID, windows.AF_INET, 12, 0, 4, 4, 8}             // MIB_UDPROW_OWNER_PID
	udp6Table = ownerTable{procGetExtendedUDPTable, udpTableOwnerPID, windows.AF_INET6, 28, 0, 16, 20, 24}         // MIB_UDP6ROW_OWNER_PID
	tcp4Table = ownerTable{procGetExtendedTCPTable, tcpTableOwnerPIDListener, windows.AF_INET, 24, 4, 4, 8, 20}    // MIB_TCPROW_OWNER_PID
	tcp6Table = ownerTable{procGetExtendedTCPTable, tcpTableOwnerPIDListener, windows.AF_INET6, 56, 0, 16, 20, 52} // MIB_TCP6ROW_OWNER_PID
)

// portOwner names the process holding addr on network ("udp"/"tcp"; anything
// else checks UDP then TCP) for a bind-conflict message, e.g.
// "dnscrypt-proxy.exe, PID 11816, SecretDNS.exe 에서 실행됨". It is best-effort:
// any failure — including a host name instead of an IP — yields "", and the
// caller falls back to a generic message.
func portOwner(network, addr string) string {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 {
		return ""
	}
	ip := net.IPv4zero
	if host != "" {
		if ip = net.ParseIP(host); ip == nil {
			return "" // resolving a name here would mean a DNS query from an error path
		}
	}

	var protos []string
	switch strings.TrimRight(network, "46") {
	case "udp":
		protos = []string{"udp"}
	case "tcp":
		protos = []string{"tcp"}
	default:
		protos = []string{"udp", "tcp"}
	}
	for _, proto := range protos {
		if pid, ok := findPortPID(proto, ip, uint16(port)); ok {
			return describeProcess(pid)
		}
	}
	return ""
}

// findPortPID returns the PID of a socket that conflicts with binding ip:port.
// A socket bound to the exact address or to the wildcard conflicts, as does —
// for an IPv4 request — a dual-stack socket bound to [::], which reserves the
// port on both stacks.
func findPortPID(proto string, ip net.IP, port uint16) (uint32, bool) {
	t4, t6 := udp4Table, udp6Table
	if proto == "tcp" {
		t4, t6 = tcp4Table, tcp6Table
	}
	if v4 := ip.To4(); v4 != nil {
		if pid, ok := scanOwnerTable(t4, port, func(local net.IP) bool {
			return local.Equal(v4) || local.IsUnspecified() || v4.IsUnspecified()
		}); ok {
			return pid, true
		}
		return scanOwnerTable(t6, port, func(local net.IP) bool { return local.IsUnspecified() })
	}
	v6 := ip.To16()
	return scanOwnerTable(t6, port, func(local net.IP) bool {
		return local.Equal(v6) || local.IsUnspecified() || v6.IsUnspecified()
	})
}

// scanOwnerTable fetches table t and returns the owning PID of the first row on
// port whose local address satisfies match.
func scanOwnerTable(t ownerTable, port uint16, match func(net.IP) bool) (uint32, bool) {
	buf, err := extendedTable(t)
	if err != nil || len(buf) < 4 {
		return 0, false
	}
	n := int(binary.LittleEndian.Uint32(buf[:4]))
	for i := 0; i < n; i++ {
		off := 4 + i*t.rowSize
		if off+t.rowSize > len(buf) {
			break
		}
		row := buf[off : off+t.rowSize]
		if binary.BigEndian.Uint16(row[t.portOff:t.portOff+2]) != port {
			continue
		}
		local := net.IP(row[t.addrOff : t.addrOff+t.addrLen])
		if match(local) {
			return binary.LittleEndian.Uint32(row[t.pidOff : t.pidOff+4]), true
		}
	}
	return 0, false
}

// extendedTable calls GetExtended{Udp,Tcp}Table, growing the buffer when the
// table changed size between the sizing call and the read.
func extendedTable(t ownerTable) ([]byte, error) {
	if err := t.proc.Find(); err != nil {
		return nil, err
	}
	var size uint32
	var buf []byte
	for attempt := 0; attempt < 3; attempt++ {
		var p *byte
		if len(buf) > 0 {
			p = &buf[0]
		}
		r, _, _ := t.proc.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&size)), 0, uintptr(t.family), t.class, 0)
		switch syscall.Errno(r) {
		case 0:
			if p == nil {
				return nil, nil // empty table on the sizing call
			}
			return buf, nil
		case windows.ERROR_INSUFFICIENT_BUFFER:
			buf = make([]byte, size)
		default:
			return nil, syscall.Errno(r)
		}
	}
	return nil, windows.ERROR_INSUFFICIENT_BUFFER
}

type procInfo struct {
	name   string
	parent uint32
}

// describeProcess renders pid as "name, PID n[, parent 에서 실행됨]". The parent
// is the part a user can act on when the holder is a helper spawned by another
// app (dnscrypt-proxy.exe under SecretDNS.exe): closing the helper alone just
// gets it restarted. Generic launchers add nothing and are left out.
func describeProcess(pid uint32) string {
	procs := processTable()
	self, ok := procs[pid]
	if !ok || self.name == "" {
		return fmt.Sprintf("PID %d", pid)
	}
	desc := fmt.Sprintf("%s, PID %d", self.name, pid)
	if parent, ok := procs[self.parent]; ok && self.parent != pid && parent.name != "" &&
		!isGenericLauncher(parent.name) && startedBefore(self.parent, pid) {
		desc += ", " + parent.name + " 에서 실행됨"
	}
	return desc
}

// processTable snapshots the running processes. Toolhelp needs no access to the
// processes themselves, so it names elevated ones too.
func processTable() map[uint32]procInfo {
	procs := map[uint32]procInfo{}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return procs
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		procs[e.ProcessID] = procInfo{name: windows.UTF16ToString(e.ExeFile[:]), parent: e.ParentProcessID}
	}
	return procs
}

func isGenericLauncher(name string) bool {
	switch strings.ToLower(name) {
	case "explorer.exe", "services.exe", "svchost.exe":
		return true
	}
	return false
}

// startedBefore guards against PID reuse: Windows keeps a child's parent PID
// after the parent exits, and that PID may since belong to an unrelated
// process. The parent is credited only when it provably started before the
// child; when either start time is unreadable it is not.
func startedBefore(parent, child uint32) bool {
	p, ok := processStart(parent)
	if !ok {
		return false
	}
	c, ok := processStart(child)
	if !ok {
		return false
	}
	return p <= c
}

// processStart returns pid's creation time (Unix nanoseconds). Limited query
// access is granted even for elevated processes, which is the common case here.
func processStart(pid uint32) (int64, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return 0, false
	}
	return creation.Nanoseconds(), true
}
