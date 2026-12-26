package app

import (
	"context"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

// arrLinks says what a file of the connection, by the server's own path, leads to: as a link, the text
// of that alone, and what it leads to need not be there and is not looked at; as a .strm file that
// AltMount wrote, the name of the file there that it plays, and nothing else of the address, which has a
// key in it. Both are empty for any other file, and for one outside the folders that Ether maps for the
// connection: a path that the server says is not looked for here by itself.
func (a *App) arrLinks(ctx context.Context, row config.ArrIntegration) func(path string) (link, stream string) {
	mappings := a.arrPathMappings(ctx, row)
	return func(file string) (link, stream string) {
		return readArrLink(mappings, file), readArrStream(mappings, file)
	}
}

// readArrLink takes the first of the mappings by which the file is a link. It never
// leaves the mapped folder to read one.
func readArrLink(mappings []ArrPathMapping, path string) string {
	return inArrFolders(mappings, path, func(root *os.Root, rel string) string {
		target, _ := root.Readlink(rel)
		return target
	})
}

func readArrStream(mappings []ArrPathMapping, file string) string {
	if !strings.EqualFold(path.Ext(file), ".strm") {
		return ""
	}
	return inArrFolders(mappings, file, func(root *os.Root, rel string) string {
		if at, err := root.Stat(rel); err != nil || !at.Mode().IsRegular() {
			return ""
		}
		f, err := root.Open(rel)
		if err != nil {
			return ""
		}
		defer f.Close()
		line, err := readArrSTRMLine(f)
		if err != nil {
			return ""
		}
		return altMountName(line)
	})
}

// altMountName is the file that an address in a .strm plays, if AltMount wrote it: that puts the name
// first and its key last, and writes the name as it is, but for its blanks. It has a slash in front only if
// it was of a single file. An address of any other form says nothing: read in another way, a name could
// be that of another file.
func altMountName(address string) string {
	at, query, _ := strings.Cut(address, "?")
	u, err := url.Parse(at)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil || !strings.HasSuffix(u.Path, "/api/files/stream") {
		return ""
	}
	name, ok := strings.CutPrefix(query, "path=")
	end := strings.LastIndex(name, "&download_key=")
	if !ok || end <= 0 || strings.Contains(strings.ToUpper(name[:end]), "%2F") {
		return ""
	}
	return "/" + strings.TrimPrefix(strings.ReplaceAll(name[:end], "%20", " "), "/")
}

// inArrFolders has read look at a file of the server's in each mapped folder that it can be in,
// until one says something.
func inArrFolders(mappings []ArrPathMapping, path string, read func(root *os.Root, rel string) string) string {
	for _, m := range mappings {
		rel, ok := relativeArrPath(m.ArrRoot, path)
		if !ok {
			continue
		}
		root, err := os.OpenRoot(m.EtherRoot)
		if err != nil {
			continue
		}
		said := read(root, filepath.FromSlash(rel))
		_ = root.Close()
		if said != "" {
			return said
		}
	}
	return ""
}
