package main

import (
	"encoding/binary"
	"strings"
	"syscall"
	"unsafe"
)

var hubGetExtendedTCPTable = syscall.NewLazyDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

func hubConnectionCounts(processNames []string, proxyPort, upstreamPort int) (proxy, upstream *int) {
	if !hubValidPort(proxyPort) && !hubValidPort(upstreamPort) {
		return nil, nil
	}
	owners := hubProcessIDs(processNames)
	if len(owners) == 0 || hubGetExtendedTCPTable.Find() != nil {
		return nil, nil
	}
	const tcpTableOwnerPIDConnections = 4
	table := make([]byte, 16<<10)
	for attempt := 0; attempt < 3; attempt++ {
		size := uint32(len(table))
		result, _, _ := hubGetExtendedTCPTable.Call(
			uintptr(unsafe.Pointer(&table[0])), uintptr(unsafe.Pointer(&size)),
			0, syscall.AF_INET, tcpTableOwnerPIDConnections, 0,
		)
		if result == 0 && size <= uint32(len(table)) {
			return hubCountTCPRows(table[:size], owners, proxyPort, upstreamPort)
		}
		if syscall.Errno(result) != syscall.ERROR_INSUFFICIENT_BUFFER || size > 32<<20 {
			return nil, nil
		}
		table = make([]byte, size+4096)
	}
	return nil, nil
}

func hubValidPort(port int) bool {
	return port > 0 && port <= 65535
}

func hubProcessIDs(processNames []string) map[uint32]bool {
	names := make(map[string]bool)
	for _, name := range processNames {
		name = strings.ToLower(name)
		if strings.HasSuffix(name, ".exe") && !strings.ContainsAny(name, `\/:*?`) {
			names[name] = true
		}
	}
	if len(names) == 0 {
		return nil
	}
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer syscall.CloseHandle(snapshot)
	owners := make(map[uint32]bool)
	var entry syscall.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	err = syscall.Process32First(snapshot, &entry)
	for err == nil {
		if names[strings.ToLower(syscall.UTF16ToString(entry.ExeFile[:]))] {
			owners[entry.ProcessID] = true
		}
		err = syscall.Process32Next(snapshot, &entry)
	}
	if err != syscall.ERROR_NO_MORE_FILES {
		return nil
	}
	return owners
}

func hubCountTCPRows(table []byte, owners map[uint32]bool, proxyPort, upstreamPort int) (proxy, upstream *int) {
	const rowSize, established, loopback = 24, 5, 0x7f000001
	if len(table) < 4 {
		return nil, nil
	}
	count := binary.LittleEndian.Uint32(table)
	if count > uint32((len(table)-4)/rowSize) {
		return nil, nil
	}
	if hubValidPort(proxyPort) {
		proxy = new(int)
	}
	if hubValidPort(upstreamPort) {
		upstream = new(int)
	}
	rows := table[4:]
	for range count {
		row := rows[:rowSize]
		rows = rows[rowSize:]
		if !owners[binary.LittleEndian.Uint32(row[20:])] || binary.LittleEndian.Uint32(row) != established || binary.BigEndian.Uint32(row[12:]) != loopback {
			continue
		}
		port := int(binary.BigEndian.Uint16(row[16:]))
		if proxy != nil && port == proxyPort {
			*proxy++
		}
		if upstream != nil && port == upstreamPort {
			*upstream++
		}
	}
	return proxy, upstream
}
