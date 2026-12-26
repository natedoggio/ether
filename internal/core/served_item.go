package core

import "strings"

const servedItem = "served:"

// ServedItem is the item of a kept torrent at a service that has none: it only serves what it
// has cached. Such an id names nothing there. Nobody can look it up, remove it or put it in a
// backup, and nobody shows it to a person: whoever takes an item somewhere asks IsServedItem.
func ServedItem(hash string) string { return servedItem + strings.ToLower(hash) }

// IsServedItem is the one answer to whether an item is no more than that.
func IsServedItem(id string) bool { return strings.HasPrefix(id, servedItem) }
