package releaseparse

import (
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/nzb"
)

var (
	reNameTag = regexp.MustCompile(`\[[^\[\]]*\]|\([^()]*\)|\{[^{}]*\}|\x{3010}[^\x{3010}\x{3011}]*\x{3011}`)
	// A season's or an episode's own form: S01, S01E04, S01D02, E04, 1x04 and the like.
	reNameMark = regexp.MustCompile(`(?i)^(?:s(\d{1,4})(?:s\d{1,4})*(?:(?:e|d|sp)(\d{1,4}))*|(\d{1,2})x(\d{1,4})|(?:e|ep|sp)(\d{1,4}))(?:v\d)?$`)
	// The same in scripts that put nothing between words.
	reNameCount = regexp.MustCompile(`\x{7b2c}\s*[\d\x{4e00}\x{4e8c}\x{4e09}\x{56db}\x{4e94}\x{516d}\x{4e03}\x{516b}\x{4e5d}\x{5341}]+\s*[\x{5b63}\x{671f}\x{90e8}\x{8a71}\x{8bdd}\x{96c6}\x{56de}\x{5dfb}]|\d+\s*[\x{8a71}\x{8bdd}\x{d68c}\x{d654}\x{ae30}]`)
	reNameJoin  = regexp.MustCompile(`^(\pL+)(\d{1,4})$`)
	reNameNth   = regexp.MustCompile(`(?i)^\d{1,2}(?:st|nd|rd|th)$`)
	// The place of a folder in a row, before its name: "01. Name", "2 - Name".
	rePlus      = regexp.MustCompile(`\+([^\s.+])`)
	reNamePlace = regexp.MustCompile(`^\s*(?:\d{1,3}(?:[.)]\s+|\s+-\s+)|0\d{1,2}[\s._-]+)`)
)

// nthWords say which season it is, before the word for it.
var nthWords = map[string]bool{"first": true, "second": true, "third": true, "fourth": true, "fifth": true, "sixth": true, "seventh": true, "eighth": true, "ninth": true, "tenth": true, "last": true, "final": true,
	"erste": true, "zweite": true, "dritte": true, "vierte": true, "letzte": true, "premiere": true, "deuxieme": true, "troisieme": true, "derniere": true, "primera": true, "segunda": true, "tercera": true, "ultima": true, "prima": true, "seconda": true, "terza": true}

var joinWords = map[string]bool{"and": true, "of": true, "to": true, "with": true, "plus": true, "und": true, "bis": true, "et": true, "y": true, "e": true}

// tagPhrases are the words of quality, language and cut that the parser knows, by how
// many words they have.
var tagPhrases = func() map[string]bool {
	out := map[string]bool{}
	add := func(tag string) {
		out[strings.Join(strings.Fields(strings.ReplaceAll(strings.ToUpper(tag), "-", " ")), " ")] = true
	}
	for _, tag := range slices.Concat(boundaryKeywords, theatreCopyTags) {
		add(tag)
	}
	for _, l := range languages {
		add(l.token)
	}
	for _, l := range subtitleTags {
		add(l.token)
	}
	for tag := range streamingServices {
		add(tag)
	}
	for tag := range containers {
		add(tag)
	}
	for _, edition := range editionPatterns {
		for _, tag := range edition.needles {
			add(tag)
		}
	}
	return out
}()

// namePart is a word of a name, and what it is.
type namePart struct {
	word   string // as it is written
	hyphen bool   // and hangs on the one before it
	kind   namePartKind
	number int // of a mark
	more   int // the episode or disc of a mark
}

type namePartKind uint8

const (
	partName    namePartKind = iota // says something
	partSmall                       // an article
	partJoin                        // stands between others
	partNumber                      // digits
	partCounted                     // a season, disc, part or episode with its number
	partKnown                       // a word for one of these, for specials or for all of them, without a number
	partTag                         // of quality, language or cut
)

// ShowIn is what is left of the name of a folder or a file without all that names no show:
// tags in brackets, words of quality, those for a season, a disc, a part, an episode,
// specials and extras with their numbers, and numbers and ranges by themselves. Nothing
// left: it says no show. Something left: that is a show's name, and all of it, so that a
// name with two shows is neither's.
//
// A number belongs to the name with a word of it ("Station 19"), and before the mark of a
// season ("1883 S01"), unless it only counts there: "1 - Season 1", "01 Season 2".
//
// Names are compared after both went through here: words that can be of a name too (a
// language, "Complete") are taken away wherever they stand.
func ShowIn(name string) string {
	outside := reNameTag.ReplaceAllString(name, " ")
	if strings.ContainsFunc(outside, letterOrDigit) {
		return showInWords(outside)
	}
	// All of it is in brackets: the first with words is who made it, if there are more.
	var said []string
	for _, tag := range reNameTag.FindAllString(name, -1) {
		if show := showInWords(strings.Trim(tag, "[](){}\u3010\u3011")); show != "" {
			said = append(said, show)
		}
	}
	if len(said) > 1 {
		said = said[1:]
	}
	return strings.Join(said, " ")
}

func letterOrDigit(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func showInWords(name string) string {
	place := reNamePlace.FindString(name)
	parts := nameParts(reNameCount.ReplaceAllString(name, " S1 "))
	named := slices.ContainsFunc(parts, func(p namePart) bool { return p.kind == partName })
	keep := make([]bool, len(parts))
	said, before := false, partJoin // before: what the numbers stand behind
	for i, p := range parts {
		switch p.kind {
		case partName, partSmall, partJoin:
			keep[i], said = true, said || p.kind == partName
		case partNumber:
			switch {
			case i == 0 && place != "" && named:
			case named && before == partName:
				keep[i] = !isYear(p.word)
			case named && (before == partSmall || before == partJoin):
				keep[i] = true
			case before == partSmall:
				keep[i], said = true, true // "The 100"
			case beforeMark(parts, i):
				keep[i], said = true, true
			}
		}
		if p.kind != partNumber {
			before = p.kind
		}
	}
	if !said {
		return ""
	}
	var out strings.Builder
	for i, p := range parts {
		if !keep[i] || p.kind == partJoin && (out.Len() == 0 || !saysLater(parts[i+1:], keep[i+1:])) {
			continue
		}
		if out.Len() > 0 {
			if p.hyphen && keep[i-1] {
				out.WriteByte('-')
			} else {
				out.WriteByte(' ')
			}
		}
		out.WriteString(p.word)
	}
	return out.String()
}

func saysLater(parts []namePart, keep []bool) bool {
	for i, p := range parts {
		if keep[i] && p.kind != partJoin {
			return true
		}
	}
	return false
}

// beforeMark reports whether the number at i, with others beside it, stands before a
// season's mark, and is not its place in a row.
func beforeMark(parts []namePart, i int) bool {
	first, end := i, i
	for first > 0 && parts[first-1].kind == partNumber {
		first--
	}
	for end < len(parts) && parts[end].kind == partNumber {
		end++
	}
	if end == len(parts) || parts[end].kind != partCounted {
		return false
	}
	if end-first > 1 {
		return true
	}
	n, _ := strconv.Atoi(parts[i].word)
	mark := parts[end]
	return parts[i].word[0] != '0' && n != mark.number && (mark.more == 0 || n != mark.more && n != 100*mark.number+mark.more)
}

func isYear(word string) bool { return len(word) == 4 && reYear.MatchString(word) }

func isNumber(word string) bool { return word != "" && onlyDigits(word) }

// nameParts cuts a name into its words and says what each is. Those that belong together
// are one.
func nameParts(name string) []namePart {
	name = rePlus.ReplaceAllString(strings.NewReplacer("&", " & ", "DD+", "DDP").Replace(name), " + $1")
	var words []namePart
	for _, field := range strings.Fields(spacify(name)) {
		hyphen := false
		for _, word := range strings.Split(field, "-") {
			if word = strings.TrimFunc(word, func(r rune) bool { return !letterOrDigit(r) && r != '+' && r != '&' }); word != "" {
				words = append(words, namePart{word: word, hyphen: hyphen})
				hyphen = true
			}
		}
	}
	var parts []namePart
	is := func(kind namePartKind) bool { return len(parts) > 0 && parts[len(parts)-1].kind == kind }
	for i := 0; i < len(words); {
		p, n := words[i], 1
		low := strings.Join(normalizeTitleFields(p.word), "")
		if i == len(words)-1 && p.hyphen && !isNumber(low) && afterTag(parts) {
			break // who made it
		}
		if counted, length := countedAt(words[i:], is(partNumber)); length > 0 {
			if counted.kind == partKnown && counted.number < 0 { // "1. Staffel"
				parts = parts[:len(parts)-1]
			}
			parts, i = append(parts, counted), i+length
			continue
		}
		if length := tagLength(words[i:], afterTag(parts)); length > 0 && !(is(partSmall) && length == 1 && titleWord(p.word)) {
			parts, i = append(parts, namePart{kind: partTag}), i+length
			continue
		}
		switch {
		case isNumber(low):
			for i+n < len(words) && words[i+n].hyphen && isNumber(words[i+n].word) {
				n++
			}
			switch {
			case n == 1:
				p.kind = partNumber
			case n == 2 || p.word[0] == '0' || isYear(p.word):
				p.kind = partKnown // a range, or a date
			default: // 9-1-1
				for _, more := range words[i+1 : i+n] {
					p.word += "-" + more.word
				}
			}
		case p.word == "+" || p.word == "&" || joinWords[low]:
			p.kind = partJoin
		case moreArticles[low] || len(stripLeadingArticle([]string{low, low})) == 1:
			p.kind = partSmall
		}
		parts, i = append(parts, p), i+n
	}
	return parts
}

// afterTag reports whether the last of parts is a word of quality, with its numbers (5.1).
func afterTag(parts []namePart) bool {
	for _, p := range slices.Backward(parts) {
		if p.kind != partNumber {
			return p.kind == partTag
		}
	}
	return false
}

// tagLength is how many of the first words are one of quality, language or cut, 0 if they
// are none. after: they follow another one.
func tagLength(words []namePart, after bool) int {
	for n := min(3, len(words)); n > 0; n-- {
		phrase := words[0].word
		for _, w := range words[1:n] {
			phrase += " " + w.word
		}
		if tagPhrases[strings.ToUpper(phrase)] || specialTechnical.FindString(phrase) == phrase {
			return n
		}
	}
	word := strings.ToUpper(words[0].word)
	if hasAudioOrLanguageTag(word) || releaseTagFollows(" "+word) || after && (isKnownTail(word) || readAsTag(word)) {
		return 1
	}
	if strings.ContainsFunc(word, func(r rune) bool { return unicode.IsDigit(r) || r == '+' }) {
		if audio, _ := parseAudio(" " + word + " "); audio != "" || parseVideoCodec(" "+word+" ") != "" {
			return 1
		}
	}
	return 0
}

// readAsTag reports whether the parser reads something of a word among those of quality:
// RERIP.
func readAsTag(word string) bool {
	const name = "Name S01 1080p "
	return !reflect.DeepEqual(Parse(name+word+" x264"), Parse(name+"x264"))
}

// titleWord reports whether a word of quality, language or cut is a name after an article:
// "The French".
func titleWord(word string) bool {
	return !strings.ContainsFunc(word, unicode.IsDigit) && !collectionWords[strings.ToLower(word)] && ParseEdition(word) == ""
}

// countWord reports whether a word stands beside the number of a season, a disc, a part or
// an episode.
func countWord(word string) bool {
	word = strings.ToLower(word)
	plain := strings.Join(normalizeTitleFields(word), "")
	return partWords[plain] || discWords[plain] || countWords[plain] || countWords[word]
}

// countedAt is what of a release the first words count (partCounted), or name without a
// number (partKnown), and how many words that takes, 0 if they do neither. afterNumber: a
// number stands before them; if that is theirs, the number of the answer is below 0.
func countedAt(words []namePart, afterNumber bool) (part namePart, length int) {
	word := words[0].word
	plain := strings.Join(normalizeTitleFields(word), "")
	part.kind = partCounted
	if m := reNameMark.FindStringSubmatch(word); m != nil {
		for i, group := range []*int{&part.number, &part.more, &part.number, &part.more, &part.more} {
			if n, err := strconv.Atoi(m[i+1]); err == nil {
				*group = n
			}
		}
		return part, countedEnd(words, 1)
	}
	if m := reNameJoin.FindStringSubmatch(word); m != nil && countWord(m[1]) {
		part.number, _ = strconv.Atoi(m[2])
		return part, countedEnd(words, 1)
	}
	if countWord(word) && len(words) > 1 {
		next := strings.ToLower(words[1].word)
		if canon, ok := tokenCanon[next]; ok {
			next = canon
		}
		if isNumber(next) && !(afterNumber && isYear(next)) {
			part.number, _ = strconv.Atoi(next)
			return part, countedEnd(words, 2)
		}
	}
	part.kind = partKnown
	switch extra := nzb.Classify(strings.ToLower(word)); {
	case afterNumber && len([]rune(word)) > 1 && (partWords[plain] || countWords[plain] || countWords[strings.ToLower(word)]):
		part.number = -1
		return part, 1
	case collectionWords[plain], discWords[plain], extra.Sample, extra.Extra, extra.PossibleExtra, DiscBackupFormat(word) != "", specialLabel.FindString(word) == word:
		return part, 1
	case (nthWords[plain] || reNameNth.MatchString(word)) && len(words) > 1:
		if next, n := countedAt(words[1:], false); n > 0 && next.kind == partKnown {
			return part, 1
		}
	}
	return part, 0
}

// countedEnd is where a season, a disc or an episode and what is counted with it ends:
// S01-S03, 1-3, "1 and 2". The number before another one's mark is not of it.
func countedEnd(words []namePart, end int) int {
	for end < len(words) {
		w := words[end]
		switch {
		case w.hyphen && (isNumber(w.word) || reNameMark.MatchString(w.word)):
			end++
		case !w.hyphen && end+1 < len(words) && (w.word == "+" || w.word == "&" || joinWords[strings.ToLower(w.word)]) && isNumber(words[end+1].word) && len(words[end+1].word) < 3:
			if end+2 < len(words) {
				if next, n := countedAt(words[end+2:], false); n > 0 && next.kind == partCounted {
					return end
				}
			}
			end += 2
		default:
			return end
		}
	}
	return end
}
