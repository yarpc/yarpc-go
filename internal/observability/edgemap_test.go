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
	"fmt"
	"hash/maphash"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lookup returns the edge for key, or nil. For tests.
func (m *edgeMap) lookup(key []byte) *edge {
	t := m.table.Load()
	if t == nil {
		return nil
	}
	return t.find(key, maphash.Bytes(t.seed, key))
}

// newTestEdge returns a create function that counts its calls.
func newTestEdge(calls *int) func() *edge {
	return func() *edge {
		*calls++
		return &edge{}
	}
}

func TestEdgeMapGetOrCreate(t *testing.T) {
	var m edgeMap // the zero value works without init
	var calls int

	first := m.getOrCreate([]byte("a"), newTestEdge(&calls))
	require.NotNil(t, first)
	assert.Same(t, first, m.getOrCreate([]byte("a"), newTestEdge(&calls)), "found again")
	assert.Equal(t, 1, calls)

	second := m.getOrCreate([]byte("b"), newTestEdge(&calls))
	assert.NotSame(t, first, second)
	assert.Same(t, second, m.getOrCreate([]byte("b"), newTestEdge(&calls)))
	assert.Equal(t, 2, calls)
}

func TestEdgeMapInit(t *testing.T) {
	var m edgeMap
	m.init(10)
	tab := m.table.Load()
	require.NotNil(t, tab)
	assert.Len(t, tab.slots, 32, "room for 10 edges at half load")
	assert.Len(t, tab.arena, 10*_edgeKeyBytesHint)

	m.init(10)
	assert.Same(t, tab, m.table.Load(), "init twice keeps the table")
}

func TestEdgeMapCopiesKey(t *testing.T) {
	var m edgeMap
	var calls int
	key := []byte("a")
	e := m.getOrCreate(key, newTestEdge(&calls))
	key[0] = 'b'
	assert.Same(t, e, m.getOrCreate([]byte("a"), newTestEdge(&calls)))
	assert.Equal(t, 1, calls)
}

func TestEdgeMapGrows(t *testing.T) {
	var m edgeMap
	m.init(2)
	var calls int
	edges := make(map[string]*edge)
	tables := make(map[*edgeTable]map[string]*edge) // what each table held when replaced
	for i := 0; i < 1000; i++ {
		before := m.table.Load()
		k := fmt.Sprintf("key-%d-%s", i, strings.Repeat("x", i%300))
		edges[k] = m.getOrCreate([]byte(k), newTestEdge(&calls))
		if after := m.table.Load(); after != before {
			held := make(map[string]*edge, len(edges)-1)
			for kk, e := range edges {
				if kk != k {
					held[kk] = e
				}
			}
			tables[before] = held
		}
	}
	assert.Equal(t, 1000, calls)
	assert.NotEmpty(t, tables, "the table grew")
	for k, e := range edges {
		assert.Same(t, e, m.getOrCreate([]byte(k), newTestEdge(&calls)), k)
	}
	assert.Equal(t, 1000, calls, "no edge created twice")

	// A replaced table still answers for what it held, for readers that
	// loaded it before it was replaced.
	for tab, held := range tables {
		for k, e := range held {
			assert.Same(t, e, tab.find([]byte(k), maphash.String(tab.seed, k)), k)
		}
	}

	tab := m.table.Load()
	assert.LessOrEqual(t, 2*tab.used, len(tab.slots), "at most half full")
	assert.LessOrEqual(t, tab.arenaUsed, len(tab.arena))
}

func TestEdgeMapIndependentGrowth(t *testing.T) {
	var m edgeMap
	m.init(4)
	var calls int
	initial := m.table.Load()
	k := []byte(strings.Repeat("k", len(initial.arena)+1))
	e := m.getOrCreate(k, newTestEdge(&calls))
	long := m.table.Load()
	require.Len(t, long.slots, len(initial.slots), "long keys need bytes, not more slots")
	for i := 0; i < 4; i++ {
		m.getOrCreate([]byte{byte(i)}, newTestEdge(&calls))
	}
	grown := m.table.Load()
	assert.Greater(t, len(grown.slots), len(long.slots))
	assert.Len(t, grown.arena, len(long.arena), "slot growth must not inflate the key arena")
	assert.Same(t, e, m.lookup(k))
}

func TestEdgeTableHashCollision(t *testing.T) {
	tab := newEdgeTable(maphash.MakeSeed(), 4, 16)
	h := tab.mask // start at the last slot and wrap around
	a, b := &edge{}, &edge{}
	tab.insert([]byte("one"), h, a)
	tab.insert([]byte("two"), h, b)
	assert.Same(t, a, tab.find([]byte("one"), h))
	assert.Same(t, b, tab.find([]byte("two"), h))
	assert.Nil(t, tab.find([]byte("six"), h))
}

func TestEdgeMapConcurrent(t *testing.T) {
	const (
		goroutines = 32
		keys       = 500
	)
	var (
		m       edgeMap
		mu      sync.Mutex
		created = make(map[string]int)
		wg      sync.WaitGroup
		got     [goroutines][keys]*edge
	)
	m.init(4) // grow while readers run
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < keys; i++ {
				k := fmt.Sprintf("key-%d", (i+g*7)%keys)
				got[g][(i+g*7)%keys] = m.getOrCreate([]byte(k), func() *edge {
					mu.Lock()
					created[k]++
					mu.Unlock()
					return &edge{}
				})
			}
		}(g)
	}
	wg.Wait()
	assert.Len(t, created, keys)
	for k, n := range created {
		assert.Equal(t, 1, n, "%s created more than once", k)
	}
	for g := 1; g < goroutines; g++ {
		for i := 0; i < keys; i++ {
			assert.Same(t, got[0][i], got[g][i])
		}
	}
}

func TestEdgeMapGetOrCreateDoesNotAllocate(t *testing.T) {
	var m edgeMap
	m.init(8)
	key := []byte("caller\x00service\x00procedure")
	m.getOrCreate(key, func() *edge { return &edge{} })
	allocs := testing.AllocsPerRun(100, func() {
		m.getOrCreate(key, nil)
	})
	assert.Zero(t, allocs)
}

func BenchmarkEdgeMapGetOrCreate(b *testing.B) {
	var m edgeMap
	m.init(8)
	key := []byte("caller\x00service\x00procedure")
	m.getOrCreate(key, func() *edge { return &edge{} })
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			m.getOrCreate(key, nil)
		}
	})
}
