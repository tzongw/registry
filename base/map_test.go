package base

import (
	"runtime"
	"testing"
	"unsafe"
)

type obj8 struct{ a uint64 }
type obj16 struct{ a, b uint64 }
type obj32 struct{ a, b, c, d uint64 }
type obj64 struct{ a, b, c, d, e, f, g, h uint64 }
type obj128 struct{ x [16]uint64 }
type obj256 struct{ x [32]uint64 }

func checkShardBalance[T any](t *testing.T, n int) {
	const shards = 32
	objs := make([]*T, n)
	for i := range objs {
		objs[i] = new(T)
	}
	m := NewMap[*T, struct{}](PointerHash[T], shards)
	for _, p := range objs {
		m.Store(p, struct{}{})
	}
	counts := make([]int, shards)
	for i := range m.shards {
		counts[i] = len(m.shards[i].m)
	}
	min, max, empty := n, 0, 0
	for _, c := range counts {
		if c < min {
			min = c
		}
		if c > max {
			max = c
		}
		if c == 0 {
			empty++
		}
	}
	avg := n / shards
	t.Logf("size=%d n=%d avg=%d min=%d max=%d empty=%d counts=%v",
		unsafe.Sizeof(*new(T)), n, avg, min, max, empty, counts)
	runtime.KeepAlive(objs)
	if empty > 0 {
		t.Errorf("size=%d: %d/%d shards empty", unsafe.Sizeof(*new(T)), empty, shards)
	}
	if max > 2*avg {
		t.Errorf("size=%d: max shard %d > 2x avg %d", unsafe.Sizeof(*new(T)), max, avg)
	}
}

func TestPointerHashShardBalance(t *testing.T) {
	const n = 32000
	t.Run("8B", func(t *testing.T) { checkShardBalance[obj8](t, n) })
	t.Run("16B", func(t *testing.T) { checkShardBalance[obj16](t, n) })
	t.Run("32B", func(t *testing.T) { checkShardBalance[obj32](t, n) })
	t.Run("64B", func(t *testing.T) { checkShardBalance[obj64](t, n) })
	t.Run("128B", func(t *testing.T) { checkShardBalance[obj128](t, n) })
	t.Run("256B", func(t *testing.T) { checkShardBalance[obj256](t, n) })
}

func goldenHash[T any](k *T) uint {
	return uint(uint(uintptr(unsafe.Pointer(k))) * 0x9E3779B97F4A7C15 >> 32)
}

var sink uint

func BenchmarkPointerHashShift(b *testing.B) {
	p := new(obj128)
	for b.Loop() {
		sink = PointerHash(p)
	}
}

func BenchmarkPointerHashGolden(b *testing.B) {
	p := new(obj128)
	for b.Loop() {
		sink = goldenHash(p)
	}
}
