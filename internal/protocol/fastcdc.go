package protocol

import (
	"crypto/sha256"
)

const (
	MinChunkSize = 2 * 1024
	AvgChunkSize = 8 * 1024
	MaxChunkSize = 32 * 1024

	maskS uint64 = 0x0000d90003530000 // ~16KB -> avg ~8KB with normalized chunking
	maskL uint64 = 0x0000d90001030000
)

var gearTable [256]uint64

func init() {
	// Deterministic SplitMix64 table for reproducible FastCDC boundaries across Windows, macOS & Linux.
	var x uint64 = 0x9e3779b97f4a7c15
	for i := range gearTable {
		x += 0x9e3779b97f4a7c15
		z := x
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		gearTable[i] = z ^ (z >> 31)
	}
}

type Chunk struct {
	Hash [32]byte
	Data []byte
}

func ChunkBytes(data []byte) []Chunk {
	if len(data) == 0 {
		return nil
	}
	if len(data) <= MinChunkSize {
		return []Chunk{{Hash: sha256.Sum256(data), Data: data}}
	}

	var out []Chunk
	start := 0
	for start < len(data) {
		remaining := len(data) - start
		if remaining <= MinChunkSize {
			part := data[start:]
			out = append(out, Chunk{Hash: sha256.Sum256(part), Data: part})
			break
		}
		limit := remaining
		if limit > MaxChunkSize {
			limit = MaxChunkSize
		}
		normal := AvgChunkSize
		if normal > limit {
			normal = limit
		}

		var fp uint64
		cut := limit
		i := MinChunkSize
		for ; i < normal; i++ {
			fp = (fp << 1) + gearTable[data[start+i]]
			if (fp & maskS) == 0 {
				cut = i + 1
				break
			}
		}
		if cut == limit && i < limit {
			for ; i < limit; i++ {
				fp = (fp << 1) + gearTable[data[start+i]]
				if (fp & maskL) == 0 {
					cut = i + 1
					break
				}
			}
		}

		part := data[start : start+cut]
		out = append(out, Chunk{Hash: sha256.Sum256(part), Data: part})
		start += cut
	}
	return out
}
