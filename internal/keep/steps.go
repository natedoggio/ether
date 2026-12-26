package keep

import "github.com/braedonsaunders/ether/internal/store"

// The steps of Keep's schema after saidAtStep: one number for each group of changes that ships
// as one. A server says only which step is its highest (Node.Migrations), so the numbers rise in
// the order in which the groups ship, and a step holds all that its group needs. The names in the
// other files, as walkStep or RefusedStep, say what of a group somebody asks for. Whoever changes
// the order changes the numbers here, and nothing else.
const (
	searchesStep   = 64 // searches of many titles, refused copies, what a job waits for, NZBs of seasons
	sharedStep     = 65 // the versions of a title look at the copies of one another
	importIntoStep = 66 // imports into a version, their marks, and lists that name versions
	checkLineStep  = 67 // the index of the line in which kept NZBs are checked
	feedNZBStep    = 68 // changes no table: NZBs of the feeds
	replacedStep   = 69 // who ever had a copy, before an old one is removed
)

func init() {
	store.Register("keep", searchesStep, refusedColumns+walkTables+seasonCountsColumn+waitNeedColumns+othersUntilColumn)
	store.Register("keep", importIntoStep, importVersionColumns+importNZBTables+listVersionColumns+importedColumn)
}
