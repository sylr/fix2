package fix

import (
	"iter"
	"math/bits"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
)

// Group represents a single instance within a FIX repeating group.
type Group struct {
	fields []Field
}

// Get returns the value of the first field with the given tag, or nil if not found.
func (g *Group) Get(tag int) []byte {
	for i := range g.fields {
		if g.fields[i].Tag == tag {
			return g.fields[i].Value
		}
	}
	return nil
}

// Fields returns the fields in this group instance.
func (g *Group) Fields() []Field {
	return g.fields
}

// Groups extracts nested repeating group instances from this group entry.
// counterTag is the NUMINGROUP tag and childTags lists all tags belonging to
// the nested group. childTags[0] is the delimiter tag that starts each instance.
func (g *Group) Groups(counterTag int, childTags []int) []Group {
	if len(childTags) == 0 {
		return nil
	}
	delimTag := childTags[0]

	counterIdx := -1
	count := 0
	for i := range g.fields {
		if g.fields[i].Tag == counterTag {
			counterIdx = i
			count, _ = ParseInt(g.fields[i].Value)
			break
		}
	}
	if counterIdx < 0 || count == 0 {
		return nil
	}

	var groups []Group
	var cur []Field
	for i := counterIdx + 1; i < len(g.fields) && len(groups) < count; i++ {
		f := g.fields[i]
		if !slices.Contains(childTags, f.Tag) {
			break
		}
		if f.Tag == delimTag {
			if cur != nil {
				groups = append(groups, Group{fields: cur})
			}
			cur = []Field{f}
		} else if cur != nil {
			cur = append(cur, f)
		}
	}
	if cur != nil && len(groups) < count {
		groups = append(groups, Group{fields: cur})
	}
	return groups
}

// GroupSpec describes a repeating group for GroupsOf: its counter, the
// delimiter every entry starts with, the tags an entry holds directly and the
// groups it can contain. A tag the group does not hold ends an entry, and
// the group, unless Unknown reports it, as QuickFIX/J has it: FIX says
// nothing of where a tag the message does not define belongs, and taking it
// for the entry's keeps the entry's other fields in it. A group's fields can
// differ between messages, so generated code declares a spec tree per
// message group, from that message's own definition. A spec must not be
// changed or copied once used: large ones build an index of their tags on
// first use, which go vet's copylocks check guards.
type GroupSpec struct {
	Counter int          // NUMINGROUP tag
	Delim   int          // first tag of every entry
	Tags    []int        // tags an entry holds directly, Delim included
	Nested  []*GroupSpec // groups an entry can contain
	// Unknown reports whether the message does not define tag, which an
	// entry then keeps rather than ending at it; nil if none is kept. It
	// must report no tag the message defines, its header, trailer and
	// enclosing groups included: a nested entry would keep it.
	Unknown func(tag int) bool

	// index maps a tag to its position in Tags, or to -1-i for the counter of
	// Nested[i], for specs of at least indexedSpec tags and groups.
	index atomic.Pointer[tagIndex]
}

// indexedSpec is the number of tags and nested groups from which a spec
// looks tags up in an index rather than scanning: below it, scanning is as
// fast, and a crafted dictionary cannot make a wide group cost quadratic
// time per entry above it.
const indexedSpec = 16

// tagIndex maps tags to values, faster than a map: with open addressing and
// linear probing, at most half full, tags hashed by multiply-shift with a
// random odd multiplier, which a crafted dictionary cannot know, as the
// dictionary package's tagTable.
type tagIndex struct {
	slots []tagSlot
	shift uint
	mul   uint64
}

type tagSlot struct {
	tag, v int
	used   bool
}

// indexTries is the number of multipliers newTagIndex tries. One in some
// tens clusters even consecutive tags, up to hundreds of probes a lookup, for
// as long as the index lives: all of them doing so is out of the question.
const indexTries = 16

// newTagIndex returns the index of the tags and nested groups of s.
func newTagIndex(s *GroupSpec) *tagIndex {
	// The power of two at least twice their number: computed, as doubling an
	// int up to it could overflow and never end.
	n := len(s.Tags) + len(s.Nested)
	log := max(3, bits.Len(uint(max(n, 1)-1))+1)
	t := &tagIndex{slots: make([]tagSlot, 1<<log), shift: uint(64 - log)}
	for try := 1; ; try++ {
		if t.fill(s, rand.Uint64()|1, try < indexTries) {
			return t
		}
	}
}

// fill fills t with the tags and nested groups of s, hashed with mul. If
// bounded, it gives up, returning false, once they take more than two probes
// each on average.
func (t *tagIndex) fill(s *GroupSpec, mul uint64, bounded bool) bool {
	clear(t.slots)
	t.mul = mul
	probes := 2 * (len(s.Tags) + len(s.Nested))
	set := func(tag, v int) bool {
		i := int(uint64(tag) * t.mul >> t.shift)
		for probes--; t.slots[i].used && t.slots[i].tag != tag; probes-- {
			if bounded && probes < 0 {
				return false
			}
			i = (i + 1) & (len(t.slots) - 1)
		}
		t.slots[i] = tagSlot{tag: tag, v: v, used: true}
		return !bounded || probes >= 0
	}
	for k := len(s.Tags) - 1; k >= 0; k-- { // the first position wins
		if !set(s.Tags[k], k) {
			return false
		}
	}
	for c := len(s.Nested) - 1; c >= 0; c-- {
		if !set(s.Nested[c].Counter, -1-c) {
			return false
		}
	}
	return true
}

// get returns the value of tag, and whether it has one.
func (t *tagIndex) get(tag int) (int, bool) {
	for i := int(uint64(tag) * t.mul >> t.shift); ; i = (i + 1) & (len(t.slots) - 1) {
		if e := &t.slots[i]; !e.used {
			return 0, false
		} else if e.tag == tag {
			return e.v, true
		}
	}
}

// find returns the position of tag in s.Tags, or -1, and the index in
// s.Nested of the group whose counter is tag, or -1. A nested counter takes
// precedence.
func (s *GroupSpec) find(tag int) (k, child int) {
	if len(s.Tags)+len(s.Nested) < indexedSpec {
		if child = s.childIndex(tag); child >= 0 {
			return -1, child
		}
		return slices.Index(s.Tags, tag), -1
	}
	idx := s.index.Load()
	if idx == nil {
		s.index.CompareAndSwap(nil, newTagIndex(s))
		idx = s.index.Load()
	}
	switch v, ok := idx.get(tag); {
	case !ok:
		return -1, -1
	case v < 0:
		return -1, -1 - v
	default:
		return v, -1
	}
}

// GroupsOf extracts the entries of the group described by spec. Unlike
// Groups, it knows the group hierarchy: a nested group is consumed as a block
// of exactly as many entries as its counter says, so tags it shares with the
// enclosing group cannot end an entry early. Entries are sub-slices of the
// message's fields.
//
// others are the message's other groups: their entries are skipped while
// looking for spec's counter, which one of them may also hold in a nested
// group of the same name.
func (m *Message) GroupsOf(spec *GroupSpec, others ...*GroupSpec) []Group {
	return groupsOf(m.fields, spec, others)
}

// GroupsOf extracts the entries of a group nested in this entry; see
// Message.GroupsOf. others are typically the entry spec's other Nested
// groups.
func (g *Group) GroupsOf(spec *GroupSpec, others ...*GroupSpec) []Group {
	return groupsOf(g.fields, spec, others)
}

func groupsOf(fields []Field, spec *GroupSpec, others []*GroupSpec) []Group {
	return EntriesOf(fields, spec, others, func(g Group) Group { return g })
}

// EntriesOf is GroupsOf over fields, a message's or an entry's, with every
// entry passed through wrap: generated readers build their typed entries
// with it, without an intermediate []Group.
func EntriesOf[E any](fields []Field, spec *GroupSpec, others []*GroupSpec, wrap func(Group) E) []E {
	for i := 0; i < len(fields); {
		f := fields[i]
		if f.Tag == spec.Counter {
			count, err := ParseInt(f.Value)
			if err != nil || count <= 0 {
				return nil
			}
			return entries(spec, fields, i+1, count, wrap)
		}
		if o := groupSpecFor(others, f.Tag); o != nil {
			count, _ := ParseInt(f.Value)
			i = o.skip(fields, i+1, count)
			continue
		}
		i++
	}
	return nil
}

// entries reads up to count entries of s starting at fields[i] and returns
// them passed through wrap.
func entries[E any](s *GroupSpec, fields []Field, i, count int, wrap func(Group) E) []E {
	if i >= len(fields) || fields[i].Tag != s.Delim {
		return nil
	}
	// Every entry holds at least one field: the fields left bound a count
	// read off the wire.
	out := make([]E, 0, min(count, len(fields)-i))
	wide := s.wideScratch()
	defer releaseScratch(wide)
	for len(out) < count && i < len(fields) && fields[i].Tag == s.Delim {
		start := i
		i = s.entry(fields, i, wide)
		// Cap the capacity so appending to an entry cannot overwrite the
		// fields that follow it.
		out = append(out, wrap(Group{fields: fields[start:i:i]}))
	}
	return out
}

// entry consumes the entry whose delimiter is at fields[i] and returns the
// index just past it. FIX does not allow a tag twice in one entry, so a
// repeated tag ends it: the field belongs to the next entry or to the
// enclosing message. A tag s.Unknown reports may repeat.
//
// wide is the scratch of a spec of more than 256 tags and groups (see
// wideScratch), or nil; entry leaves its bitset zeroed.
func (s *GroupSpec) entry(fields []Field, i int, wide *scratch) int {
	// Tags seen in this entry, as bits indexed by position in s.Tags, then
	// nested counters by position in s.Nested: on the stack for groups of up
	// to 256 of them. A wider spec's bitset is shared by its entries, and
	// only the words an entry sets are cleared, so that many small entries
	// do not cost the spec's width each.
	var small [4]uint64
	seen := small[:]
	if wide != nil {
		seen = wide.seen
		wide.touched = wide.touched[:0]
	}
	end := len(fields)
	for first := true; i < len(fields); first = false {
		tag := fields[i].Tag
		if tag == s.Delim && !first {
			end = i // the next entry starts
			break
		}
		k, c := s.find(tag)
		switch {
		case c >= 0:
			// A nested counter, possibly the delimiter itself: it cannot
			// repeat within the entry either, then skip its entries by count.
			k = len(s.Tags) + c
		case k < 0 && !first && (s.Unknown == nil || !s.Unknown(tag)):
			end = i // not part of this group
		}
		if end != len(fields) {
			break
		}
		if k >= 0 {
			if seen[k/64]&(1<<(k%64)) != 0 {
				end = i // a tag cannot repeat within an entry
				break
			}
			if wide != nil && seen[k/64] == 0 {
				wide.touched = append(wide.touched, k/64)
			}
			seen[k/64] |= 1 << (k % 64)
		}
		if c >= 0 {
			count, _ := ParseInt(fields[i].Value)
			i = s.Nested[c].skip(fields, i+1, count)
			continue
		}
		i++
	}
	if i < end {
		end = i
	}
	if wide != nil {
		for _, w := range wide.touched {
			seen[w] = 0
		}
	}
	return end
}

// skip returns the index just past up to count entries starting at
// fields[i], like entries without building them.
func (s *GroupSpec) skip(fields []Field, i, count int) int {
	wide := s.wideScratch()
	defer releaseScratch(wide)
	for n := 0; n < count && i < len(fields) && fields[i].Tag == s.Delim; n++ {
		i = s.entry(fields, i, wide)
	}
	return i
}

// scratch is the state entries of a spec of more than 256 tags and nested
// groups share: their bitset, kept zeroed between entries, and the words of
// it the current entry set.
type scratch struct {
	seen    []uint64
	touched []int
}

// scratchPool holds scratches between uses.
var scratchPool sync.Pool

// wideScratch returns a scratch for the entries of a wide spec, or nil for
// a spec of at most 256 tags and nested groups, whose entries use a bitset
// on the stack. releaseScratch returns it to scratchPool.
func (s *GroupSpec) wideScratch() *scratch {
	n := (len(s.Tags) + len(s.Nested) + 63) / 64
	if n <= 4 {
		return nil
	}
	sc, _ := scratchPool.Get().(*scratch)
	if sc == nil {
		sc = new(scratch)
	}
	if cap(sc.seen) < n {
		sc.seen = make([]uint64, n)
	}
	sc.seen = sc.seen[:n]
	return sc
}

func releaseScratch(sc *scratch) {
	if sc != nil {
		scratchPool.Put(sc)
	}
}

// childIndex returns the index in s.Nested of the group whose counter is tag,
// or -1.
func (s *GroupSpec) childIndex(tag int) int {
	for i, n := range s.Nested {
		if n.Counter == tag {
			return i
		}
	}
	return -1
}

// Child returns the spec of the nested group whose counter is tag, or nil if
// there is none (including when s is nil).
func (s *GroupSpec) Child(counter int) *GroupSpec {
	if s == nil {
		return nil
	}
	for _, n := range s.Nested {
		if n.Counter == counter {
			return n
		}
	}
	return nil
}

// GetTopLevel returns the value of the first field with the given tag that is
// not inside one of the groups described by specs, or nil. Use it for a tag
// that a message holds both directly and inside a repeating group: Get would
// return whichever occurrence comes first.
func (m *Message) GetTopLevel(tag int, specs ...*GroupSpec) []byte {
	return getTopLevel(m.fields, tag, specs)
}

// GetTopLevel returns the value of the first field with the given tag in this
// entry that is not inside one of the nested groups described by specs, or
// nil; see Message.GetTopLevel.
func (g *Group) GetTopLevel(tag int, specs ...*GroupSpec) []byte {
	return getTopLevel(g.fields, tag, specs)
}

func getTopLevel(fields []Field, tag int, specs []*GroupSpec) []byte {
	for f := range topLevelFields(fields, specs, nil) {
		if f.Tag == tag {
			return f.Value
		}
	}
	return nil
}

// TopLevelFields returns an iterator over the message's fields that are not
// inside one of the groups described by specs. Group counters are top level;
// the entries they announce are skipped as blocks, as GroupsOf reads them.
func (m *Message) TopLevelFields(specs ...*GroupSpec) iter.Seq[Field] {
	return topLevelFields(m.fields, specs, nil)
}

// TopLevelFieldsFunc is TopLevelFields with the groups given by lookup,
// which returns the spec of the group whose counter is tag, or nil: for many
// groups, a lookup in a table is faster than scanning a list of specs.
func (m *Message) TopLevelFieldsFunc(lookup func(tag int) *GroupSpec) iter.Seq[Field] {
	return topLevelFields(m.fields, nil, lookup)
}

// TopLevelFields returns an iterator over the entry's fields that are not
// inside one of the nested groups described by specs; see
// Message.TopLevelFields.
func (g *Group) TopLevelFields(specs ...*GroupSpec) iter.Seq[Field] {
	return topLevelFields(g.fields, specs, nil)
}

// topLevelFields iterates over the fields outside the groups found by lookup
// or, if it is nil, in specs.
func topLevelFields(fields []Field, specs []*GroupSpec, lookup func(int) *GroupSpec) iter.Seq[Field] {
	return func(yield func(Field) bool) {
		for i := 0; i < len(fields); {
			f := fields[i]
			if !yield(f) {
				return
			}
			var spec *GroupSpec
			if lookup != nil {
				spec = lookup(f.Tag)
			} else {
				spec = groupSpecFor(specs, f.Tag)
			}
			if spec != nil {
				count, _ := ParseInt(f.Value)
				i = spec.skip(fields, i+1, count)
				continue
			}
			i++
		}
	}
}

// groupSpecFor returns the spec whose counter is tag, or nil.
func groupSpecFor(specs []*GroupSpec, tag int) *GroupSpec {
	for _, s := range specs {
		if s.Counter == tag {
			return s
		}
	}
	return nil
}
