package keep

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Media is what is known of a kept file: measured by a probe of that file,
// or else what its release name says.
type Media struct {
	Measured          bool
	Height            int
	Source            string // always the name's word: a probe cannot tell
	HDR10             bool
	DolbyVision       bool
	VideoCodec        string
	AudioCodec        string
	Channels          string
	Atmos             bool  // the name's word too
	Bitrate           int64 // bits a second
	AudioLanguages    []string
	SubtitleLanguages []string
}

// MediaKey names a binding: a title of a keep. Two titles bound to one
// release have a file each.
type MediaKey struct {
	KeepID   int64
	TitleKey core.RatingKey
}

// Media returns the facts of the files the keeps are bound to; a title about
// whose file nothing is known has none. Facts are decoration: a probe that
// cannot be read leaves what the name says, and a hidden name says nothing.
func (s Service) Media(ctx context.Context, keeps []Entry, names map[core.RatingKey]core.Title) map[MediaKey]Media {
	out := map[MediaKey]Media{}
	files := map[MediaKey][]vault.TrackTarget{}
	var asked []vault.TrackTarget
	for _, k := range keeps {
		for _, row := range k.Rows {
			if row.HoldID == 0 {
				continue
			}
			file := MediaKey{row.KeepID, row.TitleKey}
			if m := namedMedia(row.Hold.Name); m.Height != 0 || m.Source != "" || m.VideoCodec != "" || m.AudioCodec != "" {
				out[file] = m
			}
			// A probe is stored under the episode its release names, or,
			// where that is not one episode, under the release.
			t := names[row.TitleKey]
			key := vault.Key(row.Hold.VaultKey)
			if row.Hold.Protocol == core.ProtocolTorrent {
				key = vault.TorrentKey(row.Hold.ContentKey)
			} else if key == "" {
				continue
			}
			targets := []vault.TrackTarget{{Key: key, Season: t.Season, Episode: t.Episode}}
			if t.Episode != 0 {
				targets = append(targets, vault.TrackTarget{Key: key})
			}
			files[file] = targets
			asked = append(asked, targets...)
		}
	}
	if s.Tracks == nil || len(asked) == 0 {
		return out
	}
	probed, err := s.Tracks(ctx, asked)
	if err != nil {
		return out
	}
	for _, k := range keeps {
		for _, row := range k.Rows {
			file := MediaKey{row.KeepID, row.TitleKey}
			for i, target := range files[file] {
				info, ok := probed[target]
				size := max(info.FileSize, info.Size)
				// A probe of another file of the release says nothing of this
				// one, and one stored for the release must be known to be of it.
				if ok && (size == row.FileSize && size > 0 || i == 0 && (size == 0 || row.FileSize == 0)) {
					out[file] = measuredMedia(out[file], info)
					break
				}
			}
		}
	}
	return out
}

// UpgradeTarget is where a title's bound copy is with what its profile upgrades
// to, that of its version; false when that cannot be said now. It asks no provider.
func (s Service) UpgradeTarget(ctx context.Context, k Keep, row TitleRow) (core.KeepTarget, bool) {
	if s.Target == nil || s.StoredTitle == nil || row.HoldID == 0 {
		return core.KeepTarget{}, false
	}
	held, err := s.Store.BoundCopy(ctx, row.KeepID, row.TitleKey)
	if err != nil {
		return core.KeepTarget{}, false
	}
	if _, hidden := ShownName(held.Name); hidden {
		return core.KeepTarget{State: core.KeepTargetUnknown, Why: core.KeepWhyUnknownCopy}, true
	}
	t, err := s.StoredTitle(ctx, row.TitleKey)
	if err != nil || t == nil {
		return core.KeepTarget{}, false
	}
	target, err := s.Target(t, cmp.Or(row.Profile, k.Profile), held.Copy())
	return target, err == nil
}

func namedMedia(name string) Media {
	name, hidden := ShownName(name)
	if hidden {
		return Media{}
	}
	i := releaseparse.Parse(name)
	m := Media{Height: i.Height, Source: string(i.Source), HDR10: i.HDR10, DolbyVision: i.DolbyVision, VideoCodec: i.VideoCodec,
		AudioCodec: i.AudioCodec, Channels: i.Channels, Atmos: i.Atmos}
	for _, l := range i.Languages {
		addLanguage(&m.AudioLanguages, l)
	}
	for _, l := range i.SubtitleLanguages {
		addLanguage(&m.SubtitleLanguages, l)
	}
	return m
}

// addLanguage adds a language as a code, once: "en" or "pt-br", from a word
// of a name ("english") or a probe's tag ("eng"). What names no single
// language ("multi", "und") is left out.
func addLanguage(list *[]string, language string) {
	tag := releaseparse.LanguageCode(language)
	if primary, _, _ := strings.Cut(language, "-"); tag == "" && len(primary) <= 3 {
		tag = language // one no release name uses
	}
	if code := langtag.Normalize(tag); code != "" && !slices.Contains(*list, code) {
		*list = append(*list, code)
	}
}

// measuredMedia is what the probe says; the source, and Atmos, which a
// probe does not tell apart, stay the name's word.
func measuredMedia(named Media, info core.MediaInfo) Media {
	m := Media{Measured: true, Source: named.Source, Atmos: named.Atmos, Bitrate: int64(info.BitrateKbps) * 1000}
	if info.SyntheticBitrate {
		m.Bitrate = 0
	}
	if v := info.Video(); v != nil {
		m.Height, m.VideoCodec = core.ResolutionTier(v.Width, v.Height), v.Codec
		m.HDR10, m.DolbyVision = v.ColorTransfer == "smpte2084", v.DolbyVision
	}
	main := info.DefaultEmbeddedAudioIndex()
	for _, s := range info.Streams {
		switch {
		case s.External:
		case s.Type == "audio":
			if s.Index == main {
				m.AudioCodec, m.Channels = s.Codec, channelName(s.Channels)
			}
			addLanguage(&m.AudioLanguages, s.Language)
		case s.Type == "subtitle":
			addLanguage(&m.SubtitleLanguages, s.Language)
		}
	}
	return m
}

// channelName writes a channel count as release names do.
func channelName(n int) string {
	switch n {
	case 0:
		return ""
	case 6, 7, 8:
		return strconv.Itoa(n-1) + ".1"
	}
	return strconv.Itoa(n) + ".0"
}
