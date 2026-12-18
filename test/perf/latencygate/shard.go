package latencygate

import (
	"fmt"
	"strconv"
)

// Shard is one slice of the corpus: the shapes whose position modulo Count is
// Index. A gate run is split over several jobs per ClickHouse server so its
// wall time stays within the merge lanes' budget; each job builds the same
// corpus and measures its own slice, and a shape's two builds always run in
// the same job. Taking every Count-th shape spreads each head's fixtures and
// the sentinels, the costliest shapes, over every slice.
type Shard struct {
	Index, Count int
}

// ShardFromEnv reads a shard from its index and count variables; both empty
// is the whole corpus.
func ShardFromEnv(index, count string) (Shard, error) {
	if index == "" && count == "" {
		return Shard{Index: 0, Count: 1}, nil
	}
	i, err1 := strconv.Atoi(index)
	n, err2 := strconv.Atoi(count)
	if err1 != nil || err2 != nil || n < 1 || i < 0 || i >= n {
		return Shard{}, fmt.Errorf("shard index %q of count %q: want 0 <= index < count", index, count)
	}
	return Shard{Index: i, Count: n}, nil
}

// Of is the shard's slice of shapes, in corpus order.
func (s Shard) Of(shapes []Shape) []Shape {
	var out []Shape
	for i, shape := range shapes {
		if i%s.Count == s.Index {
			out = append(out, shape)
		}
	}
	return out
}
