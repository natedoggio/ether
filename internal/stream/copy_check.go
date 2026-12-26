package stream

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/vault"
)

// ErrNoSavedLayout means a saved posting does not say which articles its
// member uses, so the member cannot be checked by itself.
var ErrNoSavedLayout = errors.New("stream: saved posting has no usable layout for this member")

// MemberCheck says how to check one member of a saved posting.
type MemberCheck struct {
	// Member is one of the record's Layout.Members.
	Member vault.Member
	// Whole asks for every article of the member, the sample first. Otherwise
	// only the sample is asked for: the one playback checks before it starts.
	Whole bool
	// Few asks for the first, the middle and the last article alone.
	Few bool
	// Round moves the evenly spread part of the sample, so that repeated
	// checks come to ask for every article. Round 0 is playback's sample.
	Round int
	// First is an article to ask for before all others, by body: a read missed it,
	// or a check. Whether it belongs to the member the record says, as of any other:
	// the read can have been of another member. One the member does not use is left out.
	First *MissingArticle
	// EveryProvider and Playing are those of core.CopyCheck.
	EveryProvider bool
	Playing       func() bool
}

// MemberResult is what a MemberCheck found.
type MemberResult struct {
	Verdict core.CopyVerdict
	// Asked counts the articles a provider answered for.
	Asked int
	// Missing is the article that is gone, with CopyMissing. With CopyUnclear
	// it is one that is gone but may belong to something else.
	Missing *MissingArticle
	// Damaged says of it that a provider has it, and nobody can read it.
	Damaged bool
	// Why says what kept an unclear check from an answer.
	Why error
	// Providers is the fingerprint of the providers that were asked; empty
	// when none was needed.
	Providers string
}

// MissingArticle names one article of a posting.
type MissingArticle struct {
	File int    // index in NZB.Files
	Part int    // 1-based
	ID   string // "" when the NZB does not list the part
}

// is reports whether a is this part of a file: by its ID where it has one, which
// is all that a read says of it.
func (a MissingArticle) is(file, part int, id string) bool {
	if a.ID != "" {
		return a.ID == id
	}
	return a.File == file && a.Part == part
}

// CheckMember asks whether one member of a saved posting is still there. It
// uses the articles the member's bytes are in, over all its volumes, and the
// first article of each of those volumes, which holds the archive header: not
// the other members, and not the recovery files. Playback from a saved layout
// reads no header of another member either: it rereads only the start of a
// volume, up to the first file header.
//
// The listed sizes say only roughly where in a volume an article lies. One
// that may hold the member's bytes but need not is asked for as well, and
// when it is gone the check stays unclear. A part the NZB does not list is
// missing without a question.
//
// An error means the check cannot be made at all; what providers fail to
// answer is an unclear verdict instead. The caller sets the time limit with
// ctx: there is none here. The check also ends with the engine, whose Close
// waits for it.
func (e *Engine) CheckMember(ctx context.Context, rec *vault.Record, check MemberCheck) (MemberResult, error) {
	ctx, leave, err := e.enter(ctx)
	if err != nil {
		return MemberResult{}, err
	}
	defer leave()

	if rec == nil || rec.NZB == nil || rec.Layout == nil {
		return MemberResult{}, ErrNoSavedLayout
	}
	if rec.NZB.HasExecutablePayload() {
		return MemberResult{}, core.ErrNotMediaFile
	}
	checker, ok := e.fetcher.(core.CopyChecker)
	if !ok {
		return MemberResult{}, fmt.Errorf("stream: usenet check unavailable: %w", core.ErrSourceUnavailable)
	}
	vols, err := memberArticles(rec, check.Member)
	if err != nil {
		return MemberResult{}, err
	}
	var hole *MissingArticle // not listed, but perhaps not the member's
	at := make(map[slotRef]memberPart)
	for _, v := range vols {
		for _, p := range v.unlisted {
			gone := &MissingArticle{File: v.idx, Part: p.part}
			if p.sure {
				return MemberResult{Verdict: core.CopyMissing, Missing: gone}, nil
			}
			hole = cmp.Or(hole, gone)
		}
		for i, p := range v.parts {
			at[slotRef{v.postedFile, i}] = p
		}
	}
	refs, body := e.memberSample(vols, check.Round)
	if check.Whole {
		refs = withHead(refs, postedFiles(vols), math.MaxInt)
	}
	if check.Few {
		all := withHead(nil, postedFiles(vols), math.MaxInt)
		refs, body = slices.Compact([]slotRef{all[0], all[len(all)/2], all[len(all)-1]}), nil
	}
	if want := check.First; want != nil {
		var first int
		if refs, first = askFirst(refs, at, *want); first >= 0 {
			moved := map[int]bool{0: true}
			for i := range body {
				switch { // those before it are one place further now
				case i < first:
					moved[i+1] = true
				case i > first:
					moved[i] = true
				}
			}
			body = moved
		}
	}
	articles := make([]core.CopyArticle, len(refs))
	for i, ref := range refs {
		s := ref.pf.slots[ref.slot]
		articles[i] = core.CopyArticle{IDs: append([]string{s.msgID}, s.alts...), Groups: ref.pf.groups, Doubtful: !at[ref].sure, Body: body[i]}
	}
	got := checker.CheckCopy(ctx, core.CopyCheck{Articles: articles, EveryProvider: check.EveryProvider, Playing: check.Playing})
	res := MemberResult{Verdict: got.Verdict, Asked: got.Asked, Damaged: got.Damaged, Why: got.Why, Providers: got.Providers}
	if got.Missing >= 0 {
		ref := refs[got.Missing]
		res.Missing = &MissingArticle{File: ref.pf.idx, Part: at[ref].part, ID: ref.pf.slots[ref.slot].msgID}
	}
	if hole != nil && got.Verdict != core.CopyMissing {
		res.Verdict, res.Missing = core.CopyUnclear, cmp.Or(res.Missing, hole)
		// Whatever the providers say of the others, this stays open.
		if res.Why == nil || ctx.Err() == nil && !errors.Is(res.Why, core.ErrPlaybackFirst) {
			res.Why = core.ErrCopyPartUnlisted
		}
	}
	return res, nil
}

// askFirst puts the article want before the others and says where it was, -1
// when the member does not use it. at has every article the member uses, also
// those that are not in refs.
func askFirst(refs []slotRef, at map[slotRef]memberPart, want MissingArticle) ([]slotRef, int) {
	for ref, p := range at {
		if !want.is(ref.pf.idx, p.part, ref.pf.slots[ref.slot].msgID) {
			continue
		}
		i := slices.Index(refs, ref)
		if i < 0 { // the sample does not have it
			i = len(refs)
			refs = append(slices.Clip(refs), ref)
		}
		return slices.Concat([]slotRef{ref}, refs[:i], refs[i+1:]), i
	}
	return refs, -1
}

// MemberNeeds reports whether member m of rec is read from article a, or may
// be. An error means that the record does not say.
func MemberNeeds(rec *vault.Record, m vault.Member, a MissingArticle) (bool, error) {
	if rec == nil || rec.NZB == nil || rec.Layout == nil {
		return false, ErrNoSavedLayout
	}
	vols, err := memberArticles(rec, m)
	if err != nil {
		return false, err
	}
	for _, v := range vols {
		for i, p := range v.parts {
			if a.is(v.idx, p.part, v.slots[i].msgID) {
				return true, nil
			}
		}
		if slices.ContainsFunc(v.unlisted, func(p memberPart) bool { return a.is(v.idx, p.part, "") }) {
			return true, nil
		}
	}
	return false, nil
}

// memberVolume is the part of one posted file a member uses. Its slots are
// the listed articles that hold the member's bytes, or may, and the first one.
type memberVolume struct {
	*postedFile
	parts    []memberPart // of each slot
	unlisted []memberPart // the same of parts the NZB does not list
}

type memberPart struct {
	part int  // 1-based, in the file
	sure bool // it certainly belongs to the member
}

func postedFiles(vols []memberVolume) []*postedFile {
	out := make([]*postedFile, len(vols))
	for i, v := range vols {
		out[i] = v.postedFile
	}
	return out
}

// memberArticles maps a member's extents to articles, volume by volume.
func memberArticles(rec *vault.Record, m vault.Member) ([]memberVolume, error) {
	bad := func(what string) error { return fmt.Errorf("%w: %s", ErrNoSavedLayout, what) }
	if !m.Stored || len(m.Extents) == 0 || m.Size <= 0 {
		return nil, bad("no stored member")
	}
	files := make([]*nzb.File, len(rec.NZB.Files))
	for i, f := range rec.NZB.Files {
		if f == nil {
			return nil, ErrCorrupt
		}
		own := *f
		files[i] = &own
	}
	nzb.MergeReposts(files, nzb.RepostRepresentatives(files))
	volumes := make(map[int]vault.VolumeLayout, len(rec.Layout.Volumes))
	for _, v := range rec.Layout.Volumes {
		if v.File < 0 || v.File >= len(files) || v.Size <= 0 {
			return nil, bad("invalid volume")
		}
		volumes[v.File] = v
	}
	extents := map[int][]vault.Extent{}
	var order []int
	var total int64
	for _, x := range m.Extents {
		if x.File < 0 || x.File >= len(files) || x.Offset < 0 || x.Size <= 0 || x.Size > m.Size-total || x.Offset > math.MaxInt64-x.Size {
			return nil, bad("invalid extent")
		}
		total += x.Size
		if files[x.File].SegmentCount() == 0 {
			return nil, bad("volume without articles")
		}
		if v, ok := volumes[x.File]; ok && x.Offset+x.Size > v.Size {
			return nil, bad("extent past its volume")
		}
		if extents[x.File] == nil {
			order = append(order, x.File)
		}
		extents[x.File] = append(extents[x.File], x)
	}
	if total != m.Size {
		return nil, bad("extents do not add up")
	}
	// A corrected part count is no longer the subject's own.
	counted := len(rec.NZB.Meta[nzb.MetaCorrectedPartCounts]) == 0
	vols := make([]memberVolume, len(order))
	for i, idx := range order {
		f, v := files[idx], volumes[idx]
		if v.Size == 0 { // as playback assumes
			for _, x := range extents[idx] {
				v.Size = max(v.Size, x.Offset+x.Size)
			}
		}
		full := newPostedFile(idx, f, 0, nil)
		n := len(full.slots)
		lo, hi := partStarts(f, v, counted && f.ExpectedSegments == n)
		vol := memberVolume{postedFile: &postedFile{idx: idx, file: f, groups: f.Groups}}
		// The bounds take the parts to be cut to one size. Where one could be
		// off by a little, the member may reach into the part next to it.
		near := make([]bool, n+1)
		for k := range n {
			for _, x := range extents[idx] {
				if lo[k] < x.Offset+x.Size && hi[k+1] > x.Offset {
					near[max(k-1, 0)], near[min(k+1, n-1)] = true, true
				}
			}
		}
		if evenParts(f) {
			clear(near)
		}
		for k := range n + 1 {
			p := memberPart{part: k + 1, sure: k == 0}
			mine := k == 0 || near[k]
			for _, x := range extents[idx] {
				if k == n {
					// What the listed parts cannot fill was posted in more. That
					// is certain when the listed size agrees with a known one.
					mine = mine || hi[n] < v.Size && lo[n] < x.Offset+x.Size
					p.sure = p.sure || v.Verified && v.HeadSize > 0 && hi[n] < x.Offset+x.Size
					continue
				}
				mine = mine || lo[k] < x.Offset+x.Size && hi[k+1] > x.Offset
				p.sure = p.sure || hi[k] < x.Offset+x.Size && lo[k+1] > x.Offset
			}
			switch {
			case !mine:
			case k == n || full.slots[k].msgID == "":
				vol.unlisted = append(vol.unlisted, p)
			default:
				vol.slots, vol.parts = append(vol.slots, full.slots[k]), append(vol.parts, p)
			}
		}
		vols[i] = vol
	}
	return vols, nil
}

// evenParts reports that all parts of f but the last are listed with one size.
// That of an encoded article depends on its bytes, so parts cut to one size
// hardly ever are, and where each begins is then known only about.
func evenParts(f *nzb.File) bool {
	size := int64(0)
	for _, s := range f.Segments {
		if s.Number >= f.SegmentCount() {
			continue
		}
		if s.Bytes <= 0 || size != 0 && s.Bytes != size {
			return false
		}
		size = s.Bytes
	}
	return true
}

// partStarts bounds where each part of a volume begins, lo to hi, and at
// index SegmentCount where the listed parts end. The bounds count from both
// ends when the list is known to be whole, else only its start is certain.
//
// A listed size is that of the encoded article: the part is no larger, and
// smaller by what line ends, escapes and headers add, about 3% and here at
// most a sixteenth and 1 KiB. The parts of a volume are cut to one size but
// for the last, so the sizes listed for the others have to agree within a
// sixteenth, and bound each other. If they do not, or the volume's own first
// article disproves its size, none of them says anything. Where the size of
// that first article is known no part is larger, unless a listed size
// disproves that.
//
// Known limit: with neither that size nor a part count in the subject, a list
// that leaves out a few parts at the end looks whole.
func partStarts(f *nzb.File, v vault.VolumeLayout, whole bool) (lo, hi []int64) {
	n := f.SegmentCount()
	encoded := make([]int64, n) // 0: says nothing
	var smallest, largest int64
	for _, s := range f.Segments {
		i := s.Number - 1
		if i < 0 || i >= n || s.Bytes <= 0 {
			continue
		}
		if encoded[i] = s.Bytes; i < n-1 {
			largest = max(largest, s.Bytes)
			if smallest == 0 || s.Bytes < smallest {
				smallest = s.Bytes
			}
		}
	}
	least := func(encoded int64) int64 { return max(1, encoded-encoded/16-1024) }
	head := int64(v.HeadSize)
	agree := largest-smallest <= largest/16 &&
		(head == 0 || encoded[0] == 0 || least(encoded[0]) <= head && head <= encoded[0])
	most := v.Size // of any part
	if head > 0 && least(max(largest, encoded[n-1])) <= head {
		most = min(most, head)
	}

	bounds := func(sizes bool, most int64) bool {
		size := func(i int) (int64, int64) {
			switch {
			case !sizes || encoded[i] == 0:
				return 1, most
			case i == n-1:
				return min(least(encoded[i]), most), min(encoded[i], most)
			}
			return min(least(smallest), most), min(largest, most)
		}
		lo, hi = make([]int64, n+1), make([]int64, n+1)
		for i := range n {
			least, most := size(i)
			lo[i+1], hi[i+1] = lo[i]+least, min(hi[i]+most, v.Size)
			if lo[i+1] > v.Size {
				return false
			}
		}
		if whole {
			if hi[n] < v.Size {
				return false
			}
			lo[n] = v.Size
		}
		for i := n - 1; i >= 0; i-- {
			least, most := size(i)
			lo[i], hi[i] = max(lo[i], lo[i+1]-most), min(hi[i], hi[i+1]-least)
		}
		return true
	}
	if agree && bounds(true, most) || bounds(false, most) || bounds(false, v.Size) {
		return lo, hi
	}
	for i := range n + 1 { // more parts than bytes
		lo[i], hi[i] = 0, v.Size
	}
	return lo, hi
}

// memberSample is playback's health sample of the member with its evenly
// spread part moved on by round, and which of them get a body read as well.
func (e *Engine) memberSample(vols []memberVolume, round int) (refs []slotRef, body map[int]bool) {
	files := postedFiles(vols)
	refs, spread := e.selectHealthSamples(files, 0)
	body = bodyProbeSlots(spread)
	if round <= 0 {
		return refs, body
	}
	var all []slotRef
	at := make(map[slotRef]int)
	for _, pf := range files {
		for i := range pf.slots {
			at[slotRef{pf, i}] = len(all)
			all = append(all, slotRef{pf, i})
		}
	}
	widest := 1
	for i := 1; i < spread; i++ {
		widest = max(widest, at[refs[i]]-at[refs[i-1]])
	}
	// Each one but the last walks over the gap to the next.
	step := roundStep(round, widest)
	moved := slices.Clone(refs)
	seen := make(map[slotRef]bool, len(refs))
	for i := range spread {
		if i+1 < spread {
			moved[i] = all[min(at[refs[i]]+step, at[refs[i+1]]-1)]
		}
		seen[moved[i]] = true
	}
	return append(moved[:spread], slices.DeleteFunc(moved[spread:], func(r slotRef) bool { return seen[r] })...), body
}

// roundStep is how far round moves within a gap of n: a different step every
// round until all n were taken. The stride past the middle keeps a few rounds
// from staying at one end of the gap.
func roundStep(round, n int) int {
	stride := max(1, n*5/8)
	for gcd(stride, n) != 1 {
		stride--
	}
	return round % n * stride % n
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
