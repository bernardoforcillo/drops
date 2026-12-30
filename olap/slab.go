package olap

// A slab is an append-only list stored in fixed chunks. Growing it does not
// copy existing entries, so a large list never holds two copies of itself.
// The first chunk grows on demand to keep small inputs small.
const (
	slabBits  = 10
	slabChunk = 1 << slabBits
)

type slab[T any] struct {
	chunks [][]T
	n      int
}

func (s *slab[T]) push(value T) int {
	at := s.n
	if at&(slabChunk-1) == 0 {
		var chunk []T
		if at > 0 {
			chunk = make([]T, 0, slabChunk)
		}
		s.chunks = append(s.chunks, chunk)
	}
	last := &s.chunks[at>>slabBits]
	*last = append(*last, value)
	s.n++
	return at
}

// The pointer is valid until the next push.
func (s *slab[T]) at(i int) *T {
	return &s.chunks[i>>slabBits][i&(slabChunk-1)]
}
