package core

// KeepAsker is for whom Keep asks the sources: a version of kept titles, and the stored
// quality profile that a title has there. Who may serve goes by both, for a version can have
// sources of its own. What judges quality goes by the profile alone.
type KeepAsker struct {
	// Version is the id of a further version, and empty for the first one.
	Version string
	Profile string
}

// KeepAskerFor is that of a title's row: slot is by which the row knows its version.
func KeepAskerFor(slot, profile string) KeepAsker {
	if slot == KeepFirstVersion {
		slot = ""
	}
	return KeepAsker{Version: slot, Profile: profile}
}
