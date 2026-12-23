// Copyright (c) 2026 Uber Technologies, Inc.
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.

package observability

import (
	"bytes"
	"hash/maphash"
	"sync"
	"sync/atomic"
)

// edgeMap stores edges by key. Edges are never removed or replaced.
//
// Lookups read an open-addressing hash table without locking or writing to
// shared memory. The table is allocated when the middleware is built (see
// init) and new edges are added to it in place, so the memory a lookup reads
// is allocated at startup rather than during traffic. A Go map would have to
// be copied for every batch of new edges to stay safe for lock-free readers.
//
// New edges are added under mu. The key is copied into the table's arena and
// the slot is filled, then the slot is published by storing its edge
// atomically. Readers load the edge first, so they see either an empty slot or
// a complete one. When the slots or key arena run out of room, we publish a
// replacement and grow only the storage that needs it. A replaced table is
// never modified again.
//
// The zero value is ready to use. It must not be copied after first use.
type edgeMap struct {
	table atomic.Pointer[edgeTable]

	// mu serializes writers.
	mu sync.Mutex
}

type edgeTable struct {
	seed maphash.Seed
	mask uint64
	// slots and arena never change length, so readers can use them while a
	// writer fills free slots and free arena bytes.
	slots []edgeSlot
	arena []byte

	// Written and read under edgeMap.mu only.
	used      int // slots in use
	arenaUsed int // bytes of arena in use
}

type edgeSlot struct {
	edge atomic.Pointer[edge] // nil while the slot is free; stored last
	hash uint64
	off  int // key position in the arena
	n    int // key length
}

const _edgeKeyBytesHint = 128

// init allocates the table for about n edges. It is called when the
// middleware is built, so that lookups read memory allocated at startup.
func (m *edgeMap) init(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.table.Load() == nil {
		m.table.Store(newEdgeTable(maphash.MakeSeed(), n, n*_edgeKeyBytesHint))
	}
}

func newEdgeTable(seed maphash.Seed, edges, arenaBytes int) *edgeTable {
	slots := 8
	for slots < 2*edges {
		slots *= 2
	}
	return &edgeTable{
		seed:  seed,
		mask:  uint64(slots - 1),
		slots: make([]edgeSlot, slots),
		arena: make([]byte, arenaBytes),
	}
}

// getOrCreate returns the edge for key, creating it if absent. create runs
// once per key, with the map locked. It must return a non-nil edge and must
// not call back into this map. The caller may reuse key after this returns.
func (m *edgeMap) getOrCreate(key []byte, create func() *edge) *edge {
	if t := m.table.Load(); t != nil {
		if e := t.find(key, maphash.Bytes(t.seed, key)); e != nil {
			return e
		}
	}
	return m.getOrCreateSlow(key, create)
}

// find returns nil if key is not in the table. The table always has a free
// slot, so the probe ends.
func (t *edgeTable) find(key []byte, h uint64) *edge {
	for i := h & t.mask; ; i = (i + 1) & t.mask {
		s := &t.slots[i]
		e := s.edge.Load()
		if e == nil {
			return nil
		}
		if s.hash == h && bytes.Equal(t.arena[s.off:s.off+s.n], key) {
			return e
		}
	}
}

func (m *edgeMap) getOrCreateSlow(key []byte, create func() *edge) *edge {
	m.mu.Lock()
	defer m.mu.Unlock()

	t := m.table.Load()
	if t == nil {
		t = newEdgeTable(maphash.MakeSeed(), _defaultGraphSize, _defaultGraphSize*_edgeKeyBytesHint)
		m.table.Store(t)
	}
	h := maphash.Bytes(t.seed, key)
	// Another goroutine may have added the edge while we waited.
	if e := t.find(key, h); e != nil {
		return e
	}

	e := create()
	if t.used == len(t.slots)/2 || len(key) > len(t.arena)-t.arenaUsed {
		t = t.grow(len(key))
		t.insert(key, h, e)
		m.table.Store(t)
		return e
	}
	t.insert(key, h, e)
	return e
}

// grow returns a copy of t with room for one more key of n bytes.
// A single long key must not cause the arena to double on every slot resize.
func (t *edgeTable) grow(n int) *edgeTable {
	arena := len(t.arena)
	if n > arena-t.arenaUsed {
		arena = max(2*arena, t.arenaUsed+n)
	}
	nt := newEdgeTable(t.seed, t.used+1, arena)
	for i := range t.slots {
		s := &t.slots[i]
		if e := s.edge.Load(); e != nil {
			nt.insert(t.arena[s.off:s.off+s.n], s.hash, e)
		}
	}
	return nt
}

// insert adds a key that is not in t. The caller holds edgeMap.mu and has
// checked that t has room.
func (t *edgeTable) insert(key []byte, h uint64, e *edge) {
	off := t.arenaUsed
	copy(t.arena[off:], key)
	t.arenaUsed += len(key)
	for i := h & t.mask; ; i = (i + 1) & t.mask {
		s := &t.slots[i]
		if s.edge.Load() != nil {
			continue
		}
		s.hash = h
		s.off = off
		s.n = len(key)
		s.edge.Store(e) // publish
		t.used++
		return
	}
}
