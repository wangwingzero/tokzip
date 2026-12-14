package protocol

import (
	"container/list"
	"maps"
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

func (cache *ChunkCache) Capacity() int64 {
	return cache.maxBytes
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
	ttl   time.Duration
	ll    *list.List
	items map[[32]byte]*list.Element
}

type knownEntry struct {
	key       [32]byte
	expiresAt time.Time
}

func NewKnownSet(maxEntries int) *KnownSet {
	return NewKnownSetWithTTL(maxEntries, 0)
}

func NewKnownSetWithTTL(maxEntries int, ttl time.Duration) *KnownSet {
	return &KnownSet{
		max:   maxEntries,
		ttl:   ttl,
		ll:    list.New(),
		items: make(map[[32]byte]*list.Element),
	}
}

func (known *KnownSet) Has(key [32]byte) bool {
	known.mu.Lock()
	defer known.mu.Unlock()
	element, ok := known.items[key]
	if !ok {
		return false
	}
	if known.ttl > 0 && !time.Now().Before(element.Value.(*knownEntry).expiresAt) {
		known.remove(element)
		return false
	}
	known.ll.MoveToFront(element)
	return true
}

func (known *KnownSet) Mark(key [32]byte) {
	if known.max <= 0 {
		return
	}
	known.mu.Lock()
	defer known.mu.Unlock()
	var expiresAt time.Time
	if known.ttl > 0 {
		expiresAt = time.Now().Add(known.ttl)
	}
	if element, ok := known.items[key]; ok {
		element.Value.(*knownEntry).expiresAt = expiresAt
		known.ll.MoveToFront(element)
		return
	}
	known.items[key] = known.ll.PushFront(&knownEntry{key: key, expiresAt: expiresAt})
	if known.ll.Len() > known.max {
		known.remove(known.ll.Back())
	}
}

func (known *KnownSet) remove(element *list.Element) {
	delete(known.items, element.Value.(*knownEntry).key)
	known.ll.Remove(element)
}

func (known *KnownSet) ForgetAll() {
	known.mu.Lock()
	defer known.mu.Unlock()
	known.ll.Init()
	known.items = make(map[[32]byte]*list.Element)
}

func (known *KnownSet) Forget(keys [][32]byte) {
	known.mu.Lock()
	defer known.mu.Unlock()
	for _, key := range keys {
		if element, ok := known.items[key]; ok {
			known.remove(element)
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

func (cache *RecipeCache) Get(id [32]byte) ([][32]byte, bool) {
	cache.mu.Lock()
	element, ok := cache.items[id]
	if !ok {
		cache.mu.Unlock()
		return nil, false
	}
	node := element.Value.(*recipeNode)
	if cache.ttl > 0 && !time.Now().Before(node.expiresAt) {
		delete(cache.items, id)
		cache.ll.Remove(element)
		cache.mu.Unlock()
		return nil, false
	}
	cache.ll.MoveToFront(element)
	hashes := node.entry.Hashes
	cache.mu.Unlock()
	return append([][32]byte(nil), hashes...), true
}

func (r *RecipeCache) Put(id [32]byte, hashes [][32]byte) {
	if len(hashes) == 0 || r.max <= 0 {
		return
	}
	cp := make([][32]byte, len(hashes))
	copy(cp, hashes)
	r.mu.Lock()
	defer r.mu.Unlock()
	exp := time.Time{}
	if r.ttl > 0 {
		exp = time.Now().Add(r.ttl)
	}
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

func (cache *RecipeCache) snapshot(minLen int) []RecipeEntry {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entries := make([]RecipeEntry, 0, cache.ll.Len())
	now := time.Now()
	for element := cache.ll.Front(); element != nil; {
		next := element.Next()
		node := element.Value.(*recipeNode)
		if cache.ttl > 0 && !now.Before(node.expiresAt) {
			delete(cache.items, node.entry.ID)
			cache.ll.Remove(element)
		} else if len(node.entry.Hashes) >= minLen {
			entries = append(entries, node.entry)
		}
		element = next
	}
	return entries
}

func sharedPrefix(left, right [][32]byte) int {
	limit := min(len(left), len(right))
	for index := range limit {
		if left[index] != right[index] {
			return index
		}
	}
	return limit
}

// FindBestPrefix searches cached recipes for the longest shared prefix >= minPrefix with target.
func (cache *RecipeCache) FindBestPrefix(target [][32]byte, minPrefix int) (baseID [32]byte, prefixLen int) {
	if len(target) < minPrefix {
		return baseID, 0
	}
	for _, entry := range cache.snapshot(minPrefix) {
		if len(entry.Hashes) <= prefixLen {
			continue
		}
		common := sharedPrefix(target, entry.Hashes)
		if common >= minPrefix && common > prefixLen {
			prefixLen = common
			baseID = entry.ID
			if prefixLen == len(target) {
				break
			}
		}
	}
	return baseID, prefixLen
}

type suffixState struct {
	length   int
	link     int
	firstEnd int
	key      [32]byte
	next     int
	branches map[[32]byte]int
}

func (state *suffixState) transition(hash [32]byte) int {
	if state.key == hash {
		return state.next
	}
	return state.branches[hash]
}

func (state *suffixState) setTransition(hash [32]byte, next int) {
	if state.next == 0 || state.key == hash {
		state.key, state.next = hash, next
		return
	}
	if state.branches == nil {
		state.branches = make(map[[32]byte]int)
	}
	state.branches[hash] = next
}

type suffixAutomaton []suffixState

func indexRecipe(target [][32]byte) suffixAutomaton {
	states := make(suffixAutomaton, 1, 2*len(target))
	states[0].link = -1
	last := 0
	for end, hash := range target {
		current := len(states)
		states = append(states, suffixState{length: end + 1, firstEnd: end})
		parent := last
		for parent >= 0 && states[parent].transition(hash) == 0 {
			states[parent].setTransition(hash, current)
			parent = states[parent].link
		}
		if parent >= 0 {
			next := states[parent].transition(hash)
			if states[parent].length+1 == states[next].length {
				states[current].link = next
			} else {
				clone := states[next]
				clone.length = states[parent].length + 1
				clone.branches = maps.Clone(clone.branches)
				split := len(states)
				states = append(states, clone)
				for parent >= 0 && states[parent].transition(hash) == next {
					states[parent].setTransition(hash, split)
					parent = states[parent].link
				}
				states[next].link, states[current].link = split, split
			}
		}
		last = current
	}
	return states
}

func (states suffixAutomaton) longestRun(source [][32]byte) (dstStart, srcStart, matchLen int) {
	state, length := 0, 0
	for end, hash := range source {
		next := states[state].transition(hash)
		for next == 0 && state != 0 {
			state = states[state].link
			length = states[state].length
			next = states[state].transition(hash)
		}
		if next == 0 {
			continue
		}
		state = next
		length++
		dst := states[state].firstEnd + 1 - length
		if length > matchLen || (length == matchLen && dst < dstStart) {
			dstStart, srcStart, matchLen = dst, end+1-length, length
		}
	}
	return dstStart, srcStart, matchLen
}

// FindBestRun finds the longest contiguous subslice [srcStart : srcStart+matchLen] in any cached
// recipe that matches target[dstStart : dstStart+matchLen], allowing differing prefix chunks (e.g., requestId).
func (cache *RecipeCache) FindBestRun(target [][32]byte, minLen int) (baseID [32]byte, dstStart, srcStart, matchLen int) {
	minLen = max(minLen, 1)
	if len(target) < minLen {
		return baseID, 0, 0, 0
	}
	var index suffixAutomaton
	for _, entry := range cache.snapshot(minLen) {
		limit := min(len(entry.Hashes), len(target))
		if limit <= matchLen {
			continue
		}
		dst, src, length := 0, 0, limit
		if sharedPrefix(target, entry.Hashes) != limit {
			if index == nil {
				index = indexRecipe(target)
			}
			dst, src, length = index.longestRun(entry.Hashes)
		}
		if length >= minLen && length > matchLen {
			baseID, dstStart, srcStart, matchLen = entry.ID, dst, src, length
			if matchLen == len(target) {
				break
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
