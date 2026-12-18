package latencygate

import (
	"strconv"
	"testing"
)

func TestShard_EveryShapeLandsInExactlyOneSlice(t *testing.T) {
	var shapes []Shape
	for i := range 23 {
		shapes = append(shapes, Shape{ID: strconv.Itoa(i)})
	}
	const count = 6
	seen := map[string]int{}
	for i := range count {
		for _, s := range (Shard{Index: i, Count: count}).Of(shapes) {
			seen[s.ID]++
		}
	}
	for _, s := range shapes {
		if seen[s.ID] != 1 {
			t.Errorf("shape %s is in %d slices, want 1", s.ID, seen[s.ID])
		}
	}
}

func TestShardFromEnv(t *testing.T) {
	if s, err := ShardFromEnv("", ""); err != nil || s != (Shard{Index: 0, Count: 1}) {
		t.Fatalf("unset: %+v, %v; want the whole corpus", s, err)
	}
	if s, err := ShardFromEnv("2", "6"); err != nil || s != (Shard{Index: 2, Count: 6}) {
		t.Fatalf("2 of 6: %+v, %v", s, err)
	}
	for _, c := range [][2]string{{"6", "6"}, {"-1", "6"}, {"1", "0"}, {"x", "6"}, {"1", ""}} {
		if _, err := ShardFromEnv(c[0], c[1]); err == nil {
			t.Errorf("index %q of count %q accepted", c[0], c[1])
		}
	}
}
