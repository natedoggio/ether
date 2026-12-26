package app

import (
	"context"
	"regexp"
	"testing"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

var (
	addedColumn  = regexp.MustCompile(`^\s*ALTER TABLE (\w+) ADD COLUMN (\w+)`)
	createdTable = regexp.MustCompile(`^\s*CREATE TABLE (\w+)`)
)

// A server says only the highest of Keep's steps that it knows. So whatever waits for the other
// servers has to ask for a step that is not below any that brings a column which is written then,
// or for a higher one where a server with the column alone does not go by it yet. Each table and
// column since the lists of titles is here: with who waits before it is written, or with none and
// why an older server does no harm.
func TestKeepGatesAskForTheirSteps(t *testing.T) {
	added, last := map[string]int{}, store.KnownMigrations()["keep"]
	for _, m := range store.MigrationScripts(nil) {
		if m.Component != "keep" || m.Version <= keep.CleanupStep {
			continue
		}
		for _, statement := range m.Statements {
			if of := addedColumn.FindStringSubmatch(statement); of != nil {
				added[of[1]+"."+of[2]] = m.Version
			} else if of := createdTable.FindStringSubmatch(statement); of != nil {
				added[of[1]] = m.Version
			}
		}
	}
	seen := map[string]bool{}
	for _, gate := range []struct {
		name  string
		known func(*App, context.Context) (bool, error)
		// writes is what it lets this server write, beyond what only a server with a higher step
		// than that of the column goes by.
		writes, beyond []string
	}{
		{"searches of many titles", (*App).keptWalksKnown, []string{"keep_walks", "keep_walk_titles"}, nil},
		{"refused copies", (*App).keptRefusalsKnown, []string{"keep_bindings.chosen_hold", "keep_bindings.chosen_at"}, nil},
		{"tries", (*App).keptTriesKnown, []string{"keep_jobs.wait_need", "keep_jobs.wait_skip"}, nil},
		{"versions", (*App).keptVersionsKnown, []string{"keep_seasons.version_counts", "keep_jobs.others_until"}, nil},
		{"lists that name versions", (*App).keptListVersionsKnown, []string{"keep_lists.versions"}, nil},
		{"imports", (*App).keptImportsKnown, []string{"keep_show_choices.said_at", "keep_import_nzbs", "keep_imports.usenet", "keep_lists.releases", "keep_reasons.imported"}, []string{"keep_show_choices.import_id", "keep_routes.check_rank"}},
		{"imports into a version", (*App).keptImportVersionsKnown, []string{"keep_imports.version", "keep_imports.whole"}, nil},
		// A server from before it does not look at the other versions, and each of them finds what
		// is there when it is searched for.
		{"", nil, []string{"keep_bindings.beside_at", "keep_bindings.beside_from"}, nil},
		// The database counts by itself.
		{"", nil, []string{"keep_holds.attached"}, nil},
	} {
		asks := 0
		for step := last; gate.known != nil && step > 0; step-- {
			a := &App{cluster: someNodes{nodes: []cluster.Node{{Live: true, Migrations: map[string]int{"keep": step}}}}}
			ok, err := gate.known(a, t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
			asks = step
		}
		for i, column := range append(gate.writes, gate.beyond...) {
			step, ok := added[column]
			if i >= len(gate.writes) {
				step++
			}
			if seen[column] = true; !ok {
				t.Errorf("no step brings %s", column)
			} else if gate.known != nil && asks < step {
				t.Errorf("%s ask for step %d, and %s needs %d", gate.name, asks, column, step)
			}
		}
	}
	for column, step := range added {
		if !seen[column] {
			t.Errorf("nothing is said of %s of step %d", column, step)
		}
	}
	// What changes no table asks for the step it came with.
	for name, step := range map[string]int{"NZBs of seasons": keep.SeasonNZBStep, "sources of a version": keep.VersionSourcesStep, "NZBs of the feeds": keep.TitleNZBStep} {
		known := map[string]func(*App, context.Context) (bool, error){"NZBs of seasons": (*App).seasonNZBsKnown, "sources of a version": (*App).versionSourcesKnown, "NZBs of the feeds": (*App).titleNZBsKnown}[name]
		for _, at := range []int{step - 1, step} {
			a := &App{cluster: someNodes{nodes: []cluster.Node{{Live: true, Migrations: map[string]int{"keep": at}}}}}
			if ok, err := known(a, t.Context()); err != nil || ok != (at == step) || step <= keep.CleanupStep || step > last {
				t.Errorf("%s beside step %d: %v, %v", name, at, ok, err)
			}
		}
	}
}
