package protocol

import (
	"encoding/binary"
	"fmt"
	"math/rand"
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

func makeHash(tag uint64, idx uint64) [32]byte {
	var h [32]byte
	binary.LittleEndian.PutUint64(h[0:8], tag)
	binary.LittleEndian.PutUint64(h[8:16], idx)
	return h
}

func makeRecipeID(idx uint64) [32]byte {
	var id [32]byte
	binary.LittleEndian.PutUint64(id[0:8], idx)
	return id
}

func makeSubagentPoolFixture(totalRecipes, projects, subagentsPerProject, prefixLen, tailLen int) (*RecipeCache, [32]byte, [][32]byte, int, int, int) {
	cache := NewRecipeCache(totalRecipes, time.Hour)
	projectPrefixes := make([][][32]byte, projects)
	for p := range projects {
		prefix := make([][32]byte, prefixLen)
		for i := range prefixLen {
			prefix[i] = makeHash(uint64(1000+p), uint64(i))
		}
		projectPrefixes[p] = prefix
	}

	var wantID [32]byte
	var target [][32]byte
	var wantDst, wantSrc, wantLen int
	targetProject := 3
	targetSubagent := 42

	idSeq := uint64(1)
	// First 10 * 100 = 1,000 subagent recipes.
	for p := range projects {
		prefix := projectPrefixes[p]
		for s := range subagentsPerProject {
			id := makeRecipeID(idSeq)
			idSeq++
			recipe := make([][32]byte, 0, prefixLen+tailLen)
			recipe = append(recipe, prefix...)
			for i := range tailLen {
				recipe = append(recipe, makeHash(uint64(100000+p*1000+s), uint64(i)))
			}
			cache.Put(id, recipe)
			if p == targetProject && s == targetSubagent {
				wantID = id
				// Mutate index 0 (requestId change) and append 8 new tail chunks so
				// FindBestRun must hit the anchor index and run suffixAutomaton.
				target = make([][32]byte, 0, len(recipe)+8)
				target = append(target, recipe...)
				target[0] = makeHash(999999, 0)
				for i := range 8 {
					target = append(target, makeHash(999999, uint64(i+1)))
				}
				wantDst = 1
				wantSrc = 1
				wantLen = len(recipe) - 1
			}
		}
	}
	// Remaining recipes simulate earlier/other project turns sharing project prefixes.
	for int(idSeq-1) < totalRecipes {
		p := int(idSeq) % projects
		id := makeRecipeID(idSeq)
		idSeq++
		recipe := make([][32]byte, 0, prefixLen+tailLen)
		recipe = append(recipe, projectPrefixes[p]...)
		for i := range tailLen {
			recipe = append(recipe, makeHash(uint64(5000000+idSeq), uint64(i)))
		}
		cache.Put(id, recipe)
	}
	return cache, wantID, target, wantDst, wantSrc, wantLen
}

func TestRecipeCacheAnchorIndexLargePool(test *testing.T) {
	test.Run("parent-match-2048-recipes", func(t *testing.T) {
		cache, wantID, target, wantDst, wantSrc, wantLen := makeSubagentPoolFixture(2048, 10, 100, 128, 32)
		if cache.Len() != 2048 {
			t.Fatalf("cache len = %d, want 2048", cache.Len())
		}
		base, dst, src, length := cache.FindBestRun(target, 4)
		if base != wantID || dst != wantDst || src != wantSrc || length != wantLen {
			t.Fatalf("got base=%x dst=%d src=%d len=%d; want base=%x dst=%d src=%d len=%d",
				base[:8], dst, src, length, wantID[:8], wantDst, wantSrc, wantLen)
		}

		// Also verify a shifted slice starting at non-4-aligned offset (src=3, dst=2) matches exact parent.
		parent, ok := cache.Get(wantID)
		if !ok {
			t.Fatal("expected parent recipe in cache")
		}
		shifted := make([][32]byte, 0, 2+14)
		shifted = append(shifted, makeHash(888, 1), makeHash(888, 2))
		shifted = append(shifted, parent[len(parent)-15:len(parent)-1]...) // unique tail, offset % 4 != 0
		base, dst, src, length = cache.FindBestRun(shifted, 4)
		if base != wantID || dst != 2 || src != len(parent)-15 || length != 14 {
			t.Fatalf("shifted tail got base=%x dst=%d src=%d len=%d; want base=%x dst=2 src=%d len=14",
				base[:8], dst, src, length, wantID[:8], len(parent)-15)
		}

		// Unmatched target returns zero cleanly.
		miss := make([][32]byte, 16)
		for i := range miss {
			miss[i] = makeHash(77777777, uint64(i))
		}
		if base, dst, src, length := cache.FindBestRun(miss, 4); base != ([32]byte{}) || dst != 0 || src != 0 || length != 0 {
			t.Fatalf("miss returned (%x,%d,%d,%d), want zeros", base[:8], dst, src, length)
		}
	})

	test.Run("randomized-matches-bruteforce", func(t *testing.T) {
		rng := rand.New(rand.NewSource(42))
		const numRecipes = 128
		cache := NewRecipeCache(numRecipes, time.Hour)
		recipes := make([][][32]byte, numRecipes)
		ids := make([][32]byte, numRecipes)
		for i := range numRecipes {
			n := 12 + rng.Intn(20)
			seq := make([][32]byte, n)
			for j := range n {
				seq[j] = makeHash(uint64(i+1), uint64(j+1))
			}
			ids[i] = makeRecipeID(uint64(i + 1))
			recipes[i] = seq
			cache.Put(ids[i], seq)
		}

		for trial := range 64 {
			pick := rng.Intn(numRecipes)
			srcSeq := recipes[pick]
			runLen := 4 + rng.Intn(6) // includes lengths 4..9
			// Force all offsets mod 4 across trials.
			srcStart := trial % 4
			if srcStart+runLen > len(srcSeq) {
				srcStart = len(srcSeq) - runLen
			}
			dstPad := rng.Intn(5)
			target := make([][32]byte, 0, dstPad+runLen+3)
			for j := range dstPad {
				target = append(target, makeHash(900000+uint64(trial), uint64(j)))
			}
			target = append(target, srcSeq[srcStart:srcStart+runLen]...)
			for j := range 3 {
				target = append(target, makeHash(950000+uint64(trial), uint64(j)))
			}

			var wantDst, wantSrc, wantLen int
			for _, rec := range recipes {
				for d := range target {
					for s := range rec {
						l := 0
						for d+l < len(target) && s+l < len(rec) && target[d+l] == rec[s+l] {
							l++
						}
						if l > wantLen {
							wantDst, wantSrc, wantLen = d, s, l
						}
					}
				}
			}

			gotBase, gotDst, gotSrc, gotLen := cache.FindBestRun(target, 4)
			if gotBase == ([32]byte{}) || gotLen != wantLen || gotDst != wantDst || gotSrc != wantSrc {
				t.Fatalf("trial %d (srcOffset=%d, runLen=%d): got (%x,%d,%d,%d), want (%d,%d,%d)",
					trial, srcStart, runLen, gotBase[:8], gotDst, gotSrc, gotLen, wantDst, wantSrc, wantLen)
			}
		}

		// Verify minLen < 4 uses full scan accurately even with > 64 entries.
		target := append([][32]byte{makeHash(999, 1)}, recipes[17][2:5]...)
		gotBase, gotDst, gotSrc, gotLen := cache.FindBestRun(target, 3)
		if gotBase != ids[17] || gotDst != 1 || gotSrc != 2 || gotLen != 3 {
			t.Fatalf("minLen=3 got (%x,%d,%d,%d), want (%x,1,2,3)", gotBase[:8], gotDst, gotSrc, gotLen, ids[17][:8])
		}
	})

	test.Run("cleanup-no-anchor-leaks", func(t *testing.T) {
		// Put overwrite + Forget all (including duplicate stride-4 hashes).
		cache := NewRecipeCache(200, time.Hour)
		for i := range 120 {
			id := makeRecipeID(uint64(i + 1))
			seq := make([][32]byte, 12)
			for j := range seq {
				if i < 10 {
					seq[j] = makeHash(1, 0) // duplicate anchors at all stride-4 offsets
				} else {
					seq[j] = makeHash(uint64(i+1), uint64(j))
				}
			}
			cache.Put(id, seq)
		}
		if len(cache.anchors) == 0 {
			t.Fatal("expected non-empty anchor index")
		}
		// Overwrite ID 50 with completely disjoint hashes and confirm old anchors removed.
		oldAnchor := makeHash(50, 0)
		newSeq := make([][32]byte, 8)
		for j := range newSeq {
			newSeq[j] = makeHash(50000, uint64(j))
		}
		cache.Put(makeRecipeID(50), newSeq)
		if _, exists := cache.anchors[oldAnchor]; exists {
			t.Fatalf("stale anchor %x leaked after Put overwrite", oldAnchor[:8])
		}
		// Forget all entries -> anchor index must be completely empty.
		for i := range 120 {
			cache.Forget(makeRecipeID(uint64(i + 1)))
		}
		if len(cache.anchors) != 0 {
			t.Fatalf("anchors leaked after Forget all: len=%d", len(cache.anchors))
		}

		// Eviction removes old anchors, then Forget remaining leaves anchors empty.
		evictCache := NewRecipeCache(100, time.Hour)
		for i := range 200 {
			seq := make([][32]byte, 8)
			for j := range seq {
				seq[j] = makeHash(uint64(i+10), uint64(j))
			}
			evictCache.Put(makeRecipeID(uint64(i+10)), seq)
		}
		if _, exists := evictCache.anchors[makeHash(10, 0)]; exists {
			t.Fatal("evicted entry anchor still present")
		}
		for i := 100; i < 200; i++ {
			evictCache.Forget(makeRecipeID(uint64(i + 10)))
		}
		if len(evictCache.anchors) != 0 {
			t.Fatalf("anchors leaked after eviction + Forget remaining: len=%d", len(evictCache.anchors))
		}

		// Clear empties anchors.
		for i := range 80 {
			seq := make([][32]byte, 8)
			for j := range seq {
				seq[j] = makeHash(uint64(i+300), uint64(j))
			}
			evictCache.Put(makeRecipeID(uint64(i+300)), seq)
		}
		evictCache.Clear()
		if len(evictCache.anchors) != 0 || evictCache.Len() != 0 {
			t.Fatalf("Clear left state: len=%d anchors=%d", evictCache.Len(), len(evictCache.anchors))
		}

		// TTL expiry via Get.
		ttlGet := NewRecipeCache(10, time.Nanosecond)
		for i := range 10 {
			ttlGet.Put(makeRecipeID(uint64(i+1)), [][32]byte{makeHash(uint64(i+1), 0), makeHash(uint64(i+1), 1), makeHash(uint64(i+1), 2), makeHash(uint64(i+1), 3)})
		}
		time.Sleep(2 * time.Millisecond)
		for i := range 10 {
			if _, ok := ttlGet.Get(makeRecipeID(uint64(i + 1))); ok {
				t.Fatal("expected TTL expiry in Get")
			}
		}
		if len(ttlGet.anchors) != 0 {
			t.Fatalf("anchors leaked after TTL expiry in Get: len=%d", len(ttlGet.anchors))
		}

		// TTL expiry via snapshot (FindBestPrefix).
		ttlSnap := NewRecipeCache(10, time.Nanosecond)
		for i := range 10 {
			ttlSnap.Put(makeRecipeID(uint64(i+1)), [][32]byte{makeHash(uint64(i+1), 0), makeHash(uint64(i+1), 1), makeHash(uint64(i+1), 2), makeHash(uint64(i+1), 3)})
		}
		time.Sleep(2 * time.Millisecond)
		if _, plen := ttlSnap.FindBestPrefix([][32]byte{makeHash(1, 0), makeHash(1, 1), makeHash(1, 2), makeHash(1, 3)}, 4); plen != 0 {
			t.Fatal("expected TTL expiry in FindBestPrefix")
		}
		if len(ttlSnap.anchors) != 0 {
			t.Fatalf("anchors leaked after TTL expiry in snapshot: len=%d", len(ttlSnap.anchors))
		}

		// TTL expiry via candidateSnapshot (FindBestRun with > 64 entries and minLen >= 4).
		ttlCand := NewRecipeCache(100, time.Nanosecond)
		shared := makeHash(4242, 0)
		for i := range 100 {
			ttlCand.Put(makeRecipeID(uint64(i+1)), [][32]byte{
				shared,
				makeHash(uint64(i+1), 1),
				makeHash(uint64(i+1), 2),
				makeHash(uint64(i+1), 3),
				makeHash(uint64(i+1), 4),
			})
		}
		time.Sleep(2 * time.Millisecond)
		target := [][32]byte{shared, makeHash(1, 1), makeHash(1, 2), makeHash(1, 3)}
		if _, _, _, length := ttlCand.FindBestRun(target, 4); length != 0 {
			t.Fatal("expected TTL expiry in candidateSnapshot")
		}
		if len(ttlCand.anchors) != 0 {
			t.Fatalf("anchors leaked after TTL expiry in candidateSnapshot: len=%d", len(ttlCand.anchors))
		}
	})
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

func BenchmarkFindBestRun2048Recipes1000Subagents(bench *testing.B) {
	cache, wantID, target, wantDst, wantSrc, wantLen := makeSubagentPoolFixture(2048, 10, 100, 128, 32)
	bench.ReportAllocs()
	bench.ResetTimer()
	for range bench.N {
		base, dst, src, length := cache.FindBestRun(target, 4)
		if base != wantID || dst != wantDst || src != wantSrc || length != wantLen {
			bench.Fatalf("got (%x,%d,%d,%d), want (%x,%d,%d,%d)",
				base[:8], dst, src, length, wantID[:8], wantDst, wantSrc, wantLen)
		}
	}
}
