package dictionary

import (
	"testing"
)

func TestTagTable(t *testing.T) {
	entries := map[int]tagEntry{}
	for _, tag := range []int{-7, 0, 1, 8, 1 << 30, -(1 << 30)} {
		entries[tag] = tagEntry{slot: int32(tag & 0xff)}
	}
	// Tags sharing their low bits, as a crafted dictionary could choose.
	for i := range 1000 {
		entries[i<<20] = tagEntry{slot: int32(i)}
	}
	tt := newTagTable(entries)
	for tag, want := range entries {
		if e := tt.get(tag); e == nil || e.slot != want.slot || e.tag != tag {
			t.Fatalf("get(%d) = %+v, want slot %d", tag, e, want.slot)
		}
	}
	for _, tag := range []int{2, -1, 1<<30 + 1, 1001 << 20} {
		if e := tt.get(tag); e != nil {
			t.Errorf("get(%d) = %+v, want nil", tag, e)
		}
	}
	if e := newTagTable(nil); e.get(1) != nil {
		t.Error("empty table found a tag")
	}
}

// A table is not kept with a multiplier which clusters its tags.
func TestTagTable_Clustering(t *testing.T) {
	entries := map[int]tagEntry{}
	for i := range 4096 {
		entries[1000+i] = tagEntry{slot: int32(i)}
	}
	tt := newTagTable(entries)
	// This one maps consecutive tags to a few slots.
	const bad = 1<<50 + 1
	if tt.fill(entries, bad, true) {
		t.Error("a clustering multiplier was accepted")
	}
	// Unbounded, it still finds every tag.
	if !tt.fill(entries, bad, false) {
		t.Fatal("not filled")
	}
	for tag, want := range entries {
		if e := tt.get(tag); e == nil || e.slot != want.slot {
			t.Fatalf("get(%d) = %+v, want slot %d", tag, e, want.slot)
		}
	}
	for range 200 {
		tt := newTagTable(entries)
		probes := 0
		for tag := range entries {
			i := tt.index(tag)
			for probes++; tt.entries[i].tag != tag; probes++ {
				i = (i + 1) & (len(tt.entries) - 1)
			}
		}
		if probes > 2*len(entries) {
			t.Fatalf("%d probes to find %d tags, want at most twice as many", probes, len(entries))
		}
	}
}
