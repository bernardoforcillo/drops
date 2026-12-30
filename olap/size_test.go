package olap

import (
	"math"
	"testing"
	"time"
)

type sizedRow struct {
	Name  string
	Small int8
	Big   int64
	Count uint64
	Ratio float64
	Half  float32
	OK    bool
	Inner struct{ Città string }
}

func checkSize[T any](t *testing.T, value T) {
	t.Helper()
	want, wantErr := charge(value)
	s := newSizer[T](nil)
	// The second call must not depend on the first.
	for range 2 {
		got, err := s.charge(value)
		if got != want || (err != nil) != (wantErr != nil) {
			t.Fatalf("%#v: got %d, %v, want %d, %v", value, got, err, want, wantErr)
		}
	}
}

func FuzzSizer(f *testing.F) {
	f.Add("plain", int8(-128), int64(math.MinInt64), uint64(math.MaxUint64), 0.1, float32(0.1), true)
	f.Add("<a&b>\"\\\n", int8(0), int64(10), uint64(9), 1e21, float32(1e-7), false)
	f.Add("è\u2028\xff\x7f", int8(-1), int64(-10), uint64(100), math.NaN(), float32(math.Inf(1)), true)
	f.Add("", int8(127), int64(math.MaxInt64), uint64(0), math.Copysign(0, -1), float32(1e-6), true)
	f.Fuzz(func(t *testing.T, name string, small int8, big int64, count uint64, ratio float64, half float32, ok bool) {
		row := sizedRow{Name: name, Small: small, Big: big, Count: count, Ratio: ratio, Half: half, OK: ok}
		row.Inner.Città = name
		checkSize(t, row)
		checkSize(t, ranked[string, float64]{Group: Group[string, float64]{Key: name, Value: ratio}, Ordinal: int(small)})
		checkSize(t, match[int64, sizedRow]{Key: big, Row: row})
	})
}

func TestSizerFallback(t *testing.T) {
	type tagged struct {
		A int `json:"renamed"`
	}
	type hidden struct {
		A int
		b string
	}
	checkSize(t, tagged{A: 12})
	checkSize(t, hidden{A: 12, b: "x"})
	checkSize(t, time.Unix(0, 0))
	checkSize(t, []int{1, 2, 3})
	checkSize(t, map[string]int{"a": 1})
	checkSize(t, struct{ P *int }{})
	checkSize[any](t, "text")
	checkSize[error](t, nil)
	checkSize(t, make(chan int))
	checkSize(t, struct{}{})
	if !newSizer[sizedRow](nil).flat {
		t.Fatal("scalar record is not sized directly")
	}
}

func TestSlab(t *testing.T) {
	var s slab[int]
	for i := range 3*slabChunk + 1 {
		if at := s.push(i); at != i {
			t.Fatal(at, i)
		}
	}
	for i := range s.n {
		if *s.at(i) != i {
			t.Fatal(i, *s.at(i))
		}
	}
}
