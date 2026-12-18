// Package synth holds synthetic benchmarks that exercise Hotsym's edge cases.
// The ./... pattern skips testdata, so name the package explicitly:
//
//	hotsym run --pkg ./testdata/synth
//
// To simulate a masked regression, raise targetSteps on the head commit.
package synth

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// heavyBaseline and targetWork do the same work per step, so with these values
// heavyBaseline takes 80% of BenchmarkMaskedRegression. Doubling targetSteps
// slows the benchmark by 20%, all of it due to targetWork.
const (
	heavySteps  = 4000
	targetSteps = 1000
)

// Results are stored here so that the compiler cannot discard the work.
var (
	sinkUint64 uint64
	sinkInt    int
	sinkString string
	sinkBytes  []byte
	sinkNode   *node
)

type node struct {
	next  *node
	value int
}

// mix advances a xorshift generator. Each step depends on the previous one, so
// the loop can be neither vectorized nor reduced to a formula.
func mix(x uint64, steps int) uint64 {
	for range steps {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
	}
	return x
}

// The next two functions repeat the loop of mix rather than call it. Profiles
// would otherwise credit the flat cost of both to mix. Inlining is disabled to
// give each its own stack frame.

//go:noinline
func heavyBaseline(x uint64) uint64 {
	for range heavySteps {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
	}
	return x
}

//go:noinline
func targetWork(x uint64) uint64 {
	for range targetSteps * 3 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
	}
	return x
}

// pseudoRandomInts returns the same n values on every call.
func pseudoRandomInts(n int) []int {
	values := make([]int, n)
	x := uint64(1)
	for i := range values {
		x = mix(x, 1)
		values[i] = int(x % 100_000)
	}
	return values
}

// --- Edge cases ---

// BenchmarkZeroAlloc reports 0 B/op and 0 allocs/op, for which log-ratios are
// undefined and Hotsym must compare raw differences.
func BenchmarkZeroAlloc(b *testing.B) {
	var buf [64]byte
	x := uint64(1)
	for b.Loop() {
		x = mix(x, 50)
		binary.LittleEndian.PutUint64(buf[:], x)
		x += uint64(buf[0])
	}
	sinkUint64 = x
}

// BenchmarkReadFixture fails unless the test binary runs in this directory.
func BenchmarkReadFixture(b *testing.B) {
	for b.Loop() {
		data, err := os.ReadFile("testdata/fixture.json")
		if err != nil {
			b.Fatal(err)
		}
		sinkBytes = data
	}
}

// BenchmarkMaskedRegression hides targetWork behind a larger, unchanged cost.
// Ranking by head cost alone would blame heavyBaseline. Only the difference
// between base and head singles out targetWork.
func BenchmarkMaskedRegression(b *testing.B) {
	x := uint64(1)
	for b.Loop() {
		x = heavyBaseline(x)
		x = targetWork(x)
	}
	sinkUint64 = x
}

// BenchmarkSubSizes has sub-benchmarks whose names end like the GOMAXPROCS
// suffix that Go appends, and must not be merged with each other.
func BenchmarkSubSizes(b *testing.B) {
	for _, size := range []int{16, 32} {
		b.Run("size-"+strconv.Itoa(size), func(b *testing.B) {
			for b.Loop() {
				sinkBytes = make([]byte, size)
			}
		})
	}
}

// --- Lightweight CPU and memory benchmarks ---

func BenchmarkSumInts(b *testing.B) {
	values := pseudoRandomInts(1024)
	for b.Loop() {
		sum := 0
		for _, v := range values {
			sum += v
		}
		sinkInt = sum
	}
}

func BenchmarkSortInts(b *testing.B) {
	values := pseudoRandomInts(256)
	scratch := make([]int, len(values))
	for b.Loop() {
		copy(scratch, values)
		slices.Sort(scratch)
	}
	sinkInt = scratch[0]
}

func BenchmarkBinarySearch(b *testing.B) {
	values := pseudoRandomInts(1024)
	targets := slices.Clone(values[:64])
	slices.Sort(values)
	for b.Loop() {
		found := 0
		for _, t := range targets {
			if _, ok := slices.BinarySearch(values, t); ok {
				found++
			}
		}
		sinkInt = found
	}
}

func BenchmarkSHA256(b *testing.B) {
	data := bytes.Repeat([]byte("hotsym"), 170)
	for b.Loop() {
		sum := sha256.Sum256(data)
		sinkUint64 = binary.LittleEndian.Uint64(sum[:])
	}
}

func BenchmarkCRC32(b *testing.B) {
	data := bytes.Repeat([]byte("hotsym"), 680)
	for b.Loop() {
		sinkUint64 = uint64(crc32.ChecksumIEEE(data))
	}
}

func BenchmarkStringBuilder(b *testing.B) {
	for b.Loop() {
		var sb strings.Builder
		for i := range 64 {
			sb.WriteString(strconv.Itoa(i))
		}
		sinkString = sb.String()
	}
}

func BenchmarkAppendGrowth(b *testing.B) {
	for b.Loop() {
		var buf []byte
		for i := range 1024 {
			buf = append(buf, byte(i))
		}
		sinkBytes = buf
	}
}

func BenchmarkLinkedList(b *testing.B) {
	for b.Loop() {
		var head *node
		for i := range 32 {
			head = &node{next: head, value: i}
		}
		sinkNode = head
	}
}

func BenchmarkJSONMarshal(b *testing.B) {
	value := struct {
		Name   string `json:"name"`
		Values []int  `json:"values"`
	}{"synth", pseudoRandomInts(16)}
	for b.Loop() {
		data, err := json.Marshal(value)
		if err != nil {
			b.Fatal(err)
		}
		sinkBytes = data
	}
}
