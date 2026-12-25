package releaseparse

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// TitleNames tells whether a torrent or a file may be of one of some titles, by its name.
// It is for a question where a wrong no costs something and a wrong yes does not: it does
// not ask what the release is, but whether the words of a title's name stand in its name.
// Year, season and episode are not asked for. Whoever looks for a title's release asks
// TitlesMatch instead.
//
// Words are compared joined, at the ends of words: Spider-Man is Spiderman. The zero value
// has no title.
type TitleNames struct {
	names   map[string]struct{} // joined words of the names
	starts  map[string]struct{} // and of their beginnings, word by word
	longest int                 // of names, in bytes
}

// Add adds what a title is called.
func (t *TitleNames) Add(names ...string) {
	if t.names == nil {
		t.names, t.starts = map[string]struct{}{}, map[string]struct{}{}
	}
	for _, name := range names {
		for _, form := range heldForms(name) {
			words := stripLeadingArticle(normalizeTitleFields(form))
			t.add(words)
			if len(words) > 1 { // a title that is a number alone goes by how it is written
				t.add(plainWords(words))
			}
		}
	}
}

func (t *TitleNames) add(words []string) {
	if len(words) == 0 {
		return
	}
	var joined joinedWords
	ends := make([]int, 0, len(words))
	for _, word := range words {
		joined = joined.with(word)
		ends = append(ends, len(joined))
	}
	key := string(joined)
	t.names[key], t.longest = struct{}{}, max(t.longest, len(key))
	for _, end := range ends {
		t.starts[key[:end]] = struct{}{}
	}
}

// MayName reports whether what is called name may be of one of the titles. A name that says
// of none at all can be any of them: that is SaysNoTitle's to tell.
func (t *TitleNames) MayName(name string) bool {
	if len(t.names) == 0 {
		return false
	}
	for _, form := range latinForms(name) {
		words := separateWords(normalizeTitleFields(form))
		if t.within(words) || t.within(plainWords(words)) {
			return true
		}
	}
	// "Name" for "Name and the Rest", and "Name Trilogy" for each of its films.
	title := Parse(name).Title
	forms := latinForms(title)
	if of := readTitle(title).withInitials(); of != nil {
		forms = append(forms, of.raw)
	}
	for _, form := range forms {
		words := stripLeadingArticle(normalizeTitleFields(form))
		for _, start := range [][]string{words, beforeCollection(words)} {
			if !TitleTooGeneric(strings.Join(start, " ")) && (t.begins(start) || t.begins(plainWords(start))) {
				return true
			}
		}
	}
	return false
}

// within reports whether the words of a name stand among words in a row.
func (t *TitleNames) within(words []string) bool {
	var joined joinedWords
	for i := range words {
		joined = joined[:0]
		for _, word := range words[i:] {
			if joined = joined.with(word); len(joined) > t.longest {
				break
			}
			if _, ok := t.names[string(joined)]; ok {
				return true
			}
		}
	}
	return false
}

func (t *TitleNames) begins(words []string) bool {
	var joined joinedWords
	for _, word := range words {
		joined = joined.with(word)
	}
	_, ok := t.starts[string(joined)]
	return ok
}

// joinedWords are words without what is between them, and without what names are written
// with or without: the e of ae, oe and ue, and a second s. The letters with a mark are
// folded already (normalizeTitleFields).
type joinedWords []byte

func (j joinedWords) with(word string) joinedWords {
	for i := range len(word) {
		c := word[i]
		if n := len(j); n > 0 {
			last := j[n-1]
			if c == 'e' && (last == 'a' || last == 'o' || last == 'u') || c == 's' && last == 's' {
				continue
			}
		}
		j = append(j, c)
	}
	return j
}

// heldForms are what a title can be called in a release name: titleForms, and more that is
// too loose to look for a release by.
func heldForms(title string) []string {
	forms := titleForms(title)
	for _, sep := range []string{":", " - ", " \u2013 "} {
		stem, rest, ok := strings.Cut(title, sep)
		if !ok {
			continue
		}
		words := strings.Fields(NormalizeTitle(rest))
		if len(words) > 1 && !TitleTooGeneric(rest) && !slices.ContainsFunc(words, func(w string) bool { return partWords[w] }) {
			forms = append(forms, rest) // the name of a part alone
		}
		if len(words) > 2 { // Law & Order: SVU
			var initials strings.Builder
			for _, word := range words {
				initials.WriteRune([]rune(word)[0])
			}
			forms = append(forms, stem+" "+initials.String())
		}
	}
	for _, form := range slices.Clone(forms) {
		if words := normalizeTitleFields(form); len(words) > 1 && moreArticles[words[0]] {
			forms = append(forms, strings.Join(words[1:], " "))
		}
	}
	return forms
}

// moreArticles are those that stripLeadingArticle leaves.
var moreArticles = map[string]bool{"los": true, "las": true, "lo": true, "gli": true, "i": true, "un": true, "una": true, "une": true, "uno": true, "ein": true, "eine": true, "het": true, "een": true, "os": true, "um": true, "uma": true}

// partWords name a part by its place and not by a name of its own.
var partWords = map[string]bool{"part": true, "pt": true, "volume": true, "vol": true, "chapter": true, "book": true, "act": true, "episode": true, "season": true, "series": true, "movie": true, "film": true, "teil": true, "kapitel": true, "staffel": true, "partie": true, "chapitre": true, "saison": true, "parte": true, "temporada": true, "stagione": true}

// latinForms are the name, and in Latin letters what has others.
func latinForms(name string) []string {
	forms := []string{name}
	if strings.ContainsFunc(name, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) }) {
		forms = append(forms, transliterateRussian(name, false), transliterateRussian(name, true))
	}
	if containsHangul(name) {
		forms = append(forms, transliterateHangul(name))
	}
	return forms
}

// plainWords writes the numbers and the common short forms among words in one way,
// wherever they stand: "Part II" is "pt 2".
func plainWords(words []string) []string {
	out := make([]string, 0, len(words))
	for _, word := range words {
		switch plain, ok := tokenCanon[word]; {
		case ok:
			word = plain
		case word == "i":
			word = "1"
		case word == "v":
			word = "5"
		case word == "x":
			word = "10"
		}
		if n := len(out); n > 0 && tensTokens[out[n-1]] > 0 && unitsTokens[word] > 0 {
			out[n-1] = out[n-1][:1] + word
			continue
		}
		out = append(out, word)
	}
	return out
}

// separateWords cuts what is written together: each letter of a script that puts nothing
// between words, and the number behind a name ("Name01") or behind a letter that is
// not Latin.
func separateWords(words []string) []string {
	var out []string
	for _, word := range words {
		start, letters := 0, 0
		cut := func(at int) {
			if at > start {
				out = append(out, word[start:at])
			}
			start, letters = at, 0
		}
		for i, r := range word {
			last, _ := utf8.DecodeLastRuneInString(word[:i])
			switch {
			case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul, unicode.Thai):
				cut(i)
				cut(i + len(string(r)))
			case unicode.IsDigit(r) && (letters > 3 || last >= utf8.RuneSelf && last != utf8.RuneError):
				cut(i)
			case unicode.IsLetter(r):
				letters++
			}
		}
		cut(len(word))
	}
	return out
}

// collectionWords stand behind the name that several films or seasons share.
var collectionWords = map[string]bool{
	"collection": true, "collections": true, "coleccion": true, "colecao": true, "collezione": true, "sammlung": true, "kolekcja": true, "kollektion": true, "filmreihe": true, "reihe": true,
	"duology": true, "dilogy": true, "trilogy": true, "trilogie": true, "trilogia": true, "trylogia": true, "quadrilogy": true, "quadrilogie": true, "quadrilogia": true, "tetralogy": true, "pentalogy": true, "hexalogy": true, "heptalogy": true, "octalogy": true,
	"anthology": true, "antologia": true, "anthologie": true, "saga": true, "franchise": true, "boxset": true, "box": true, "pack": true, "batch": true,
	"complete": true, "completa": true, "completo": true, "complet": true, "integrale": true, "integral": true, "integrala": true, "komplett": true, "komplette": true, "all": true,
	"movies": true, "films": true, "filme": true, "movie": true, "film": true, "seasons": true, "season": true, "series": true, "staffel": true, "staffeln": true, "saison": true, "saisons": true, "temporada": true, "temporadas": true, "stagione": true, "stagioni": true,
}

// beforeCollection is the part of words before what calls them a collection, or counts it.
func beforeCollection(words []string) []string {
	for len(words) > 0 && collectionWords[words[0]] {
		words = words[1:] // "Complete Name"
	}
	if at := slices.IndexFunc(words, func(w string) bool { return collectionWords[w] || onlyDigits(w) }); at > 0 {
		return words[:at]
	}
	return words
}

func onlyDigits(word string) bool {
	return !strings.ContainsFunc(word, func(r rune) bool { return !unicode.IsDigit(r) })
}

// SaysNoTitle reports that a name has no word by which it could be told what it is of: it
// has none, it is a random string, or it names a season, a disc, an episode or an extra, or has only numbers
// and words with one in them (S01E02, 1080p, x264).
func SaysNoTitle(name string) bool {
	title := Parse(name).Title
	return IsObfuscated(title) || !slices.ContainsFunc(normalizeTitleFields(title), func(w string) bool {
		return !collectionWords[w] && !discWords[w] && !strings.ContainsFunc(w, unicode.IsDigit)
	})
}

// discWords are of a disc, a part or an extra, or say that it is a video.
var discWords = map[string]bool{"disc": true, "disk": true, "disque": true, "cd": true, "dvd": true,
	"episode": true, "episodes": true, "part": true, "parts": true, "vol": true, "volume": true, "special": true, "specials": true, "ova": true, "oad": true,
	"track": true, "title": true, "video": true, "file": true, "bonus": true, "extra": true, "extras": true}

// countWords stand before the number of a season, a disc or a part, beside partWords and
// discWords: short forms, plurals and other languages.
var countWords = map[string]bool{"s": true, "t": true, "e": true, "ep": true, "d": true, "bd": true, "seasons": true, "cour": true, "arc": true,
	"seizoen": true, "sezon": true, "sezona": true, "sæson": true, "säsong": true, "sesong": true, "kausi": true, "évad": true, "сезон": true, "диск": true, "часть": true, "том": true}

// CountsParts reports whether word, before a number, says which season, disc or part it is
// and names nothing: "Season 1", but not "Station 19".
func CountsParts(word string) bool {
	word = strings.ToLower(word)
	return partWords[word] || discWords[word] || countWords[word]
}
