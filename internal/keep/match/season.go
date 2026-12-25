package match

import (
	"context"
	"errors"
	"path"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/vault"
)

// PackEpisodes says from a torrent's stored file list which of titles it has,
// without a request. rows are the torrent as it was ranked for each of them. An
// episode counts when Keep's file choice takes a file for that ranking's target
// and that file's own name proves the target's number, the two rules a held
// pack is bound by. known is false while this server stores no file list, and
// where its names leave open what it has: when none says a season and an episode
// (S01E02), or the file that is chosen for one of titles does not, for an add would
// take that.
func PackEpisodes(v vault.Store) func(ctx context.Context, rows []core.Release, titles []*core.Title) (has []bool, known bool, err error) {
	return func(ctx context.Context, rows []core.Release, titles []*core.Title) ([]bool, bool, error) {
		if len(rows) == 0 || len(rows) != len(titles) || rows[0].TorrentInfoHash() == "" {
			return nil, false, nil
		}
		rec, _, err := vault.ReadTorrentFrame(ctx, v, vault.TorrentKey(rows[0].TorrentInfoHash()))
		if errors.Is(err, vault.ErrNotFound) || errors.Is(err, vault.ErrPayloadMissing) {
			return nil, false, nil
		}
		if err != nil || len(rec.Torrent.Files) == 0 {
			return nil, false, err
		}
		says := func(file string) bool { return reEpisodeName.MatchString(path.Base(file)) }
		files, told := make([]debrid.File, 0, len(rec.Torrent.Files)), false
		for _, f := range rec.Torrent.Files {
			files, told = append(files, debrid.File{Path: f.Path, Size: f.Size}), told || says(f.Path)
		}
		if !told {
			return nil, false, nil
		}
		has := make([]bool, len(titles))
		for i, r := range rows {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			if r.Target == nil {
				continue
			}
			chosen, err := debrid.KeepChoose(files, r, titles[i])
			if err == nil && !says(chosen.Path) {
				return nil, false, nil
			}
			has[i] = err == nil && namesEpisode(chosen.Path, r.Name, r.Target.Season, r.Target.Episode)
		}
		return has, true, nil
	}
}
