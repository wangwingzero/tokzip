package protocol

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func recipeLetters(text string) [][32]byte {
	hashes := make([][32]byte, len(text))
	for index := range hashes {
		hashes[index][0] = text[index]
	}
	return hashes
}

func TestFindBestRunOverlappingStarts(test *testing.T) {
	cache := NewRecipeCache(1, time.Hour)
	cache.Put([32]byte{2}, recipeLetters("ABXBCDE"))
	base, dst, src, length := cache.FindBestRun(recipeLetters("ABCDE"), 4)
	if base != [32]byte{2} || dst != 1 || src != 3 || length != 4 {
		test.Fatalf("got base %d, dst %d, src %d, length %d; want 2, 1, 3, 4", base[0], dst, src, length)
	}
}

func TestRecipeCacheMatchPriorityAndExpiry(test *testing.T) {
	cache := NewRecipeCache(3, time.Hour)
	cache.Put([32]byte{1}, recipeLetters("YABCD"))
	cache.Put([32]byte{2}, recipeLetters("ABCDF"))
	cache.Put([32]byte{3}, recipeLetters("ABC"))
	target := recipeLetters("ABCDE")
	if base, _, _, length := cache.FindBestRun(target, 4); base != [32]byte{2} || length != 4 {
		test.Fatalf("equal matches should prefer most recent base 2, got %d length %d", base[0], length)
	}
	if _, _, _, length := cache.FindBestRun(target, 5); length != 0 {
		test.Fatal("accepted a run below the requested minimum")
	}
	expiring := NewRecipeCache(1, time.Nanosecond)
	expiring.Put([32]byte{1}, target)
	time.Sleep(time.Millisecond)
	if _, _, _, length := expiring.FindBestRun(target, 4); length != 0 {
		test.Fatal("matched an expired recipe")
	}
	if _, length := expiring.FindBestPrefix(target, 4); length != 0 {
		test.Fatal("matched an expired prefix")
	}
}

func TestKnownSetTTLAndLRU(test *testing.T) {
	first, second, third := [32]byte{1}, [32]byte{2}, [32]byte{3}
	expiring := NewKnownSetWithTTL(2, time.Nanosecond)
	expiring.Mark(first)
	time.Sleep(time.Millisecond)
	if expiring.Has(first) {
		test.Fatal("expired hash should be sent again")
	}
	for _, known := range []*KnownSet{NewKnownSet(2), NewKnownSetWithTTL(2, time.Hour)} {
		known.Mark(first)
		known.Mark(second)
		if !known.Has(first) {
			test.Fatal("fresh hash not found")
		}
		known.Mark(third)
		if known.Has(second) || !known.Has(first) || !known.Has(third) {
			test.Fatal("eviction did not preserve the two most recently used hashes")
		}
		known.Forget([][32]byte{first})
		if known.Has(first) || !known.Has(third) {
			test.Fatal("forget removed the wrong hashes")
		}
		known.ForgetAll()
		if known.Has(third) {
			test.Fatal("forgotten hashes must be sent again")
		}
	}
}

func TestChunkCacheCapacityIndependentOfUsage(test *testing.T) {
	cache := NewChunkCache(8, time.Hour)
	cache.Put([32]byte{1}, []byte("first"))
	cache.Put([32]byte{2}, []byte("second"))
	if count, used := cache.Stats(); count != 1 || used != 6 || cache.Capacity() != 8 {
		test.Fatalf("cache after eviction: entries=%d used=%d capacity=%d", count, used, cache.Capacity())
	}
}

func TestFindBestRunExhaustive(test *testing.T) {
	var sequences []string
	for mask := 1; mask < 128; mask++ {
		var text string
		for bits := mask; bits > 1; bits >>= 1 {
			text += string(rune('A' + bits&1))
		}
		sequences = append(sequences, text)
	}
	for _, source := range sequences {
		cache := NewRecipeCache(1, 0)
		cache.Put([32]byte{1}, recipeLetters(source))
		for _, target := range sequences {
			var wantDst, wantSrc, wantLen int
			for dst := range target {
				for src := range source {
					length := 0
					for dst+length < len(target) && src+length < len(source) && target[dst+length] == source[src+length] {
						length++
					}
					if length > wantLen {
						wantDst, wantSrc, wantLen = dst, src, length
					}
				}
			}
			_, dst, src, length := cache.FindBestRun(recipeLetters(target), 1)
			if dst != wantDst || src != wantSrc || length != wantLen {
				test.Fatalf("source %q target %q: got (%d,%d,%d); want (%d,%d,%d)", source, target, dst, src, length, wantDst, wantSrc, wantLen)
			}
		}
	}
}

func TestFindBestRunConcurrentUpdates(test *testing.T) {
	cache := NewRecipeCache(4, time.Hour)
	target := recipeLetters("ZABCDEF")
	var group sync.WaitGroup
	for worker := range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			for turn := range 100 {
				key := [32]byte{byte(worker + 1)}
				cache.Put(key, recipeLetters("XABCDEF"))
				if copyOfHashes, found := cache.Get(key); found {
					copyOfHashes[1][0] = 'Y'
				}
				base, dst, src, length := cache.FindBestRun(target, 4)
				if base != [32]byte{} && (dst != 1 || src != 1 || length != 6) {
					test.Errorf("invalid concurrent result (%d, %d, %d)", dst, src, length)
					return
				}
				if turn%25 == 0 {
					cache.Clear()
				} else {
					cache.Forget(key)
				}
			}
		}()
	}
	group.Wait()
}

func BenchmarkFindBestRun(bench *testing.B) {
	for _, size := range []int{256, 1024, 4096} {
		bench.Run(fmt.Sprintf("repeated-%d", size), func(bench *testing.B) {
			cache := NewRecipeCache(1, time.Hour)
			target := make([][32]byte, size)
			cache.Put([32]byte{1}, target)
			target[0][0] = 1
			bench.ReportAllocs()
			bench.ResetTimer()
			for range bench.N {
				if _, _, _, length := cache.FindBestRun(target, 4); length != size-1 {
					bench.Fatalf("got length %d, want %d", length, size-1)
				}
			}
		})
	}
}
