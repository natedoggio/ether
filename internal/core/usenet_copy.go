package core

import (
	"context"
	"errors"
)

// NZBOffer is the one name of an NZB that an indexer offers, whatever lists it: the indexer's
// ID and its GUID without any key; "" if one of them is missing. It is no torrent's hash.
func NZBOffer(indexerID, guid string) string {
	if indexerID == "" || guid == "" {
		return ""
	}
	return NZBOfferPrefix + indexerID + ":" + guid
}

// NZBOfferPrefix is what every NZBOffer begins with.
const NZBOfferPrefix = "nzb:"

// ErrArticleAbsent is the ErrArticleMissing of the providers: they were asked for the article,
// and none has it. Without it nobody was asked, as for a part that the NZB leaves out.
var ErrArticleAbsent error = articleAbsent{}

type articleAbsent struct{}

func (articleAbsent) Error() string { return ErrArticleMissing.Error() }
func (articleAbsent) Unwrap() error { return ErrArticleMissing }

// ErrCopyArticleUncertain leaves a check unclear: the only article found
// missing may belong to something else in the posting.
var ErrCopyArticleUncertain = errors.New("a missing article may not belong to this copy")

// ErrCopyProviderContradicts leaves a check unclear: a provider denies
// articles that it serves, so no "no" of it proves anything. Every other
// article of the copy was found.
var ErrCopyProviderContradicts = errors.New("a Usenet provider contradicts its own answers about this copy")

// ErrCopyClaimsUnread leaves a check unclear: the word of a provider for its
// articles failed twice, and the check may not read all of them to know better.
// It says nothing of the copy.
var ErrCopyClaimsUnread = errors.New("a Usenet provider does not deliver articles it claims to have, and not all of them could be read")

// ErrCopyPartUnlisted leaves a check unclear: the posting does not list a part
// that may belong to the copy, so nobody can be asked for it.
var ErrCopyPartUnlisted = errors.New("the posting leaves out a part that may belong to this copy")

// ErrCopyArticleUnusable leaves a check unclear: the posting lists an article by a
// message-ID that no provider can be asked for.
var ErrCopyArticleUnusable = errors.New("the posting lists an article with an unusable message-ID")

// ErrPlaybackFirst ends background work on Usenet because somebody plays.
var ErrPlaybackFirst = errors.New("playback goes first")

// CopyVerdict is the answer to "is every article of this copy still there?".
// The zero value is unclear, so an unfinished check never reads as an answer.
type CopyVerdict int

const (
	// CopyUnclear: nothing is proven, whatever was asked so far.
	CopyUnclear CopyVerdict = iota
	// CopyOK: some provider has each article that was asked for.
	CopyOK
	// CopyMissing: every enabled provider lacks one of the articles.
	CopyMissing
)

func (v CopyVerdict) String() string {
	switch v {
	case CopyOK:
		return "ok"
	case CopyMissing:
		return "missing"
	}
	return "unclear"
}

// CopyArticle is one article a copy needs.
type CopyArticle struct {
	// IDs are its message-ID and those of its reposts. One of them is enough.
	IDs []string
	// Groups are the newsgroups of the posting, for providers that want one
	// selected before a body read.
	Groups []string
	// Doubtful: the article may not belong to the copy. When it is missing
	// the check stays unclear.
	Doubtful bool
	// Body asks for a body read as well: some providers claim articles whose
	// body is gone.
	Body bool
}

// CopyCheck asks the Usenet providers for the articles of one saved copy.
type CopyCheck struct {
	// Articles are asked in this order, so the ones most likely to settle the
	// check go first.
	Articles []CopyArticle
	// EveryProvider asks each provider itself. Otherwise the "no" of one
	// account speaks for the other accounts on its backbone.
	EveryProvider bool
	// Playing, when set, is asked before every request; once it reports true
	// nothing more is sent. It is never called concurrently.
	Playing func() bool
}

// CopyResult is what a CopyCheck found.
type CopyResult struct {
	Verdict CopyVerdict
	// Asked counts the articles a provider answered for.
	Asked int
	// Missing is the index in Articles of the missing one, else -1. Set with
	// CopyUnclear, it is a doubtful one.
	Missing int
	// Damaged says of that one that a provider has it, and nobody can read it: it is not late.
	Damaged bool
	// Why says what kept an unclear check from an answer.
	Why error
	// Providers is the fingerprint of the providers that were asked.
	Providers string
}

// CopyChecker is implemented by an ArticleFetcher that can check a copy.
type CopyChecker interface {
	CheckCopy(ctx context.Context, check CopyCheck) CopyResult
}
