package vault

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"slices"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// file_sum is FileSum of a file a kept title is bound to, else null. A
	// kept NZB is proven while its file has the sum it was checked with.
	store.Register("vault", 26, `ALTER TABLE vault_members ADD COLUMN file_sum BIGINT;`)
}

// FileSum is the position of the file with this name in rec's layout and the
// checksum of its description: the kind of layout, its name, its size, where
// its bytes are, and the articles of the volumes they are in. Two records with one sum have the
// same bytes in it. What a later play may learn about the same bytes (an
// episode number, the start of the file, a password, a volume seen whole) is
// no part of it. ok is false unless exactly one file has the name.
func FileSum(rec *Record, name string) (member int, sum int64, ok bool) {
	if rec == nil || rec.NZB == nil || rec.Layout == nil {
		return 0, 0, false
	}
	named := func(m Member) bool { return m.Name == name }
	member = slices.IndexFunc(rec.Layout.Members, named)
	if member < 0 || slices.ContainsFunc(rec.Layout.Members[member+1:], named) {
		return 0, 0, false
	}
	m := rec.Layout.Members[member]
	type article struct {
		Number int
		ID     string
		Others []string
	}
	volumes := map[int][]article{}
	for _, x := range m.Extents {
		if x.File < 0 || x.File >= len(rec.NZB.Files) || rec.NZB.Files[x.File] == nil {
			return 0, 0, false
		}
		if volumes[x.File] != nil {
			continue
		}
		list := []article{}
		for _, s := range rec.NZB.Files[x.File].Segments {
			list = append(list, article{s.Number, s.MessageID, s.Alternates})
		}
		volumes[x.File] = list
	}
	b, err := json.Marshal([]any{rec.Layout.Container, m.Name, m.Size, m.Stored, m.Extents, volumes})
	if err != nil {
		return 0, 0, false
	}
	h := sha256.Sum256(b)
	return member, int64(binary.LittleEndian.Uint64(h[:8])), true
}

// Keep adds the needed files of the old layout that l does not name, with
// their volumes: another play may have looked at one episode of a pack only.
// Two layouts of different containers have nothing in common.
func (l *Layout) Keep(old *Layout, needed []string) {
	if old == nil || old.Container != l.Container {
		return
	}
	for _, name := range needed {
		named := func(m Member) bool { return m.Name == name }
		i := slices.IndexFunc(old.Members, named)
		if i < 0 || slices.ContainsFunc(l.Members, named) {
			continue
		}
		m := old.Members[i]
		l.Members = append(slices.Clip(l.Members), m)
		for _, v := range old.Volumes {
			of := func(o VolumeLayout) bool { return o.File == v.File }
			if slices.ContainsFunc(m.Extents, func(x Extent) bool { return x.File == v.File }) && !slices.ContainsFunc(l.Volumes, of) {
				l.Volumes = append(slices.Clip(l.Volumes), v)
			}
		}
	}
}
