package protocol

import (
	"container/list"
	"sync"
	"time"
)

type ChunkCache struct {
	mu       sync.Mutex
	maxBytes int64
	ttl      time.Duration
	curBytes int64
	ll       *list.List
	items    map[[32]byte]*list.Element
}

type cacheEntry struct {
	key       [32]byte
	data      []byte
	expiresAt time.Time
}

func NewChunkCache(maxBytes int64, ttl time.Duration) *ChunkCache {
	return &ChunkCache{
		maxBytes: maxBytes,
		ttl:      ttl,
		ll:       list.New(),
		items:    make(map[[32]byte]*list.Element),
	}
}

func (c *ChunkCache) Get(key [32]byte) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	ent := el.Value.(*cacheEntry)
	if c.ttl > 0 && time.Now().After(ent.expiresAt) {
		c.removeElement(el)
		return nil, false
	}
	c.ll.MoveToFront(el)
	return ent.data, true
}

func (c *ChunkCache) Put(key [32]byte, data []byte) {
	if int64(len(data)) > c.maxBytes || len(data) == 0 {
		return
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	_ = c.PutOwned(key, cp)
}

// PutOwned inserts an already-owned immutable byte slice into the cache without copying.
// If key already exists, it refreshes TTL/LRU and returns the existing canonical slice so
// the caller can drop its duplicate allocation immediately.
func (c *ChunkCache) PutOwned(key [32]byte, data []byte) []byte {
	if int64(len(data)) > c.maxBytes || len(data) == 0 {
		return data
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	exp := time.Time{}
	if c.ttl > 0 {
		exp = time.Now().Add(c.ttl)
	}
	if el, ok := c.items[key]; ok {
		ent := el.Value.(*cacheEntry)
		ent.expiresAt = exp
		c.ll.MoveToFront(el)
		return ent.data
	}
	el := c.ll.PushFront(&cacheEntry{key: key, data: data, expiresAt: exp})
	c.items[key] = el
	c.curBytes += int64(len(data))
	c.evict()
	return data
}

func (c *ChunkCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	c.items = make(map[[32]byte]*list.Element)
	c.curBytes = 0
}

func (c *ChunkCache) Stats() (count int, curBytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len(), c.curBytes
}

func (c *ChunkCache) evict() {
	for c.curBytes > c.maxBytes && c.ll.Len() > 0 {
		c.removeElement(c.ll.Back())
	}
}

func (c *ChunkCache) removeElement(el *list.Element) {
	if el == nil {
		return
	}
	ent := el.Value.(*cacheEntry)
	delete(c.items, ent.key)
	c.curBytes -= int64(len(ent.data))
	c.ll.Remove(el)
}

// KnownSet tracks chunk hashes believed to exist in remote RAM LRU.
type KnownSet struct {
	mu    sync.Mutex
	max   int
	ll    *list.List
	items map[[32]byte]*list.Element
}

func NewKnownSet(maxEntries int) *KnownSet {
	return &KnownSet{
		max:   maxEntries,
		ll:    list.New(),
		items: make(map[[32]byte]*list.Element),
	}
}

func (k *KnownSet) Has(key [32]byte) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	el, ok := k.items[key]
	if !ok {
		return false
	}
	k.ll.MoveToFront(el)
	return true
}

func (k *KnownSet) Mark(key [32]byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if el, ok := k.items[key]; ok {
		k.ll.MoveToFront(el)
		return
	}
	el := k.ll.PushFront(key)
	k.items[key] = el
	for k.ll.Len() > k.max {
		back := k.ll.Back()
		if back == nil {
			break
		}
		delete(k.items, back.Value.([32]byte))
		k.ll.Remove(back)
	}
}

func (k *KnownSet) ForgetAll() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.ll.Init()
	k.items = make(map[[32]byte]*list.Element)
}

func (k *KnownSet) Forget(keys [][32]byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, key := range keys {
		if el, ok := k.items[key]; ok {
			delete(k.items, key)
			k.ll.Remove(el)
		}
	}
}

// RecipeEntry stores an ordered text recipe (array of 32-byte chunk hashes) by its RecipeID (SHA-256 of concatenated hashes).
type RecipeEntry struct {
	ID     [32]byte
	Hashes [][32]byte
}

// RecipeCache stores recent recipes for prefix/subslice-delta compression on both client and server.
type RecipeCache struct {
	mu    sync.Mutex
	max   int
	ttl   time.Duration
	ll    *list.List
	items map[[32]byte]*list.Element
}

type recipeNode struct {
	entry     RecipeEntry
	expiresAt time.Time
}

func NewRecipeCache(maxEntries int, ttl time.Duration) *RecipeCache {
	return &RecipeCache{
		max:   maxEntries,
		ttl:   ttl,
		ll:    list.New(),
		items: make(map[[32]byte]*list.Element),
	}
}

func (r *RecipeCache) Get(id [32]byte) ([][32]byte, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	el, ok := r.items[id]
	if !ok {
		return nil, false
	}
	nd := el.Value.(*recipeNode)
	if r.ttl > 0 && time.Now().After(nd.expiresAt) {
		delete(r.items, id)
		r.ll.Remove(el)
		return nil, false
	}
	r.ll.MoveToFront(el)
	cp := make([][32]byte, len(nd.entry.Hashes))
	copy(cp, nd.entry.Hashes)
	return cp, true
}

func (r *RecipeCache) Put(id [32]byte, hashes [][32]byte) {
	if len(hashes) == 0 || r.max <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	exp := time.Time{}
	if r.ttl > 0 {
		exp = time.Now().Add(r.ttl)
	}
	cp := make([][32]byte, len(hashes))
	copy(cp, hashes)
	if el, ok := r.items[id]; ok {
		nd := el.Value.(*recipeNode)
		nd.entry.Hashes = cp
		nd.expiresAt = exp
		r.ll.MoveToFront(el)
		return
	}
	el := r.ll.PushFront(&recipeNode{
		entry:     RecipeEntry{ID: id, Hashes: cp},
		expiresAt: exp,
	})
	r.items[id] = el
	for r.ll.Len() > r.max {
		back := r.ll.Back()
		if back == nil {
			break
		}
		delete(r.items, back.Value.(*recipeNode).entry.ID)
		r.ll.Remove(back)
	}
}

// FindBestPrefix searches cached recipes for the longest shared prefix >= minPrefix with target.
func (r *RecipeCache) FindBestPrefix(target [][32]byte, minPrefix int) (baseID [32]byte, prefixLen int) {
	if len(target) < minPrefix {
		return baseID, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for el := r.ll.Front(); el != nil; el = el.Next() {
		nd := el.Value.(*recipeNode)
		if r.ttl > 0 && now.After(nd.expiresAt) {
			continue
		}
		cand := nd.entry.Hashes
		limit := len(target)
		if len(cand) < limit {
			limit = len(cand)
		}
		if limit <= prefixLen || limit < minPrefix {
			continue
		}
		common := 0
		for common < limit && cand[common] == target[common] {
			common++
		}
		if common >= minPrefix && common > prefixLen {
			prefixLen = common
			baseID = nd.entry.ID
		}
	}
	return baseID, prefixLen
}

// FindBestRun finds the longest contiguous subslice [srcStart : srcStart+matchLen] in any cached
// recipe that matches target[dstStart : dstStart+matchLen], allowing differing prefix chunks (e.g., requestId).
func (r *RecipeCache) FindBestRun(target [][32]byte, minLen int) (baseID [32]byte, dstStart, srcStart, matchLen int) {
	if len(target) < minLen {
		return baseID, 0, 0, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for el := r.ll.Front(); el != nil; el = el.Next() {
		nd := el.Value.(*recipeNode)
		if r.ttl > 0 && now.After(nd.expiresAt) {
			continue
		}
		cand := nd.entry.Hashes
		if len(cand) < minLen || len(cand) <= matchLen {
			continue
		}
		idxMap := make(map[[32]byte][]int, len(cand))
		for si, h := range cand {
			idxMap[h] = append(idxMap[h], si)
		}
		for di := 0; di+minLen <= len(target); {
			starts, ok := idxMap[target[di]]
			if !ok {
				di++
				continue
			}
			bestHere := 0
			bestSi := 0
			for _, si := range starts {
				// Only extend from start of a run to avoid O(N^2) work
				if di > 0 && si > 0 && target[di-1] == cand[si-1] {
					continue
				}
				k := 1
				for di+k < len(target) && si+k < len(cand) && target[di+k] == cand[si+k] {
					k++
				}
				if k > bestHere {
					bestHere = k
					bestSi = si
				}
			}
			if bestHere >= minLen && bestHere > matchLen {
				matchLen = bestHere
				dstStart = di
				srcStart = bestSi
				baseID = nd.entry.ID
			}
			if bestHere > 1 {
				di += bestHere
			} else {
				di++
			}
		}
	}
	return baseID, dstStart, srcStart, matchLen
}

func (r *RecipeCache) Forget(id [32]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if el, ok := r.items[id]; ok {
		delete(r.items, id)
		r.ll.Remove(el)
	}
}

func (r *RecipeCache) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ll.Init()
	r.items = make(map[[32]byte]*list.Element)
}

func (r *RecipeCache) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ll.Len()
}
