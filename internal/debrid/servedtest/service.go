// Package servedtest has a scripted debrid service without items, for tests of Keep.
package servedtest

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// Service is a service without items for tests, in place of the client of a kind. It
// says what the test has it say, true or not. Whatever would leave something there, or takes
// it for a service with items, fails the test.
type Service struct {
	t    testing.TB
	kind string

	mu sync.Mutex
	// Files are those of each torrent. One without an entry has the single file of Film.
	Files map[string][]debrid.File
	// Says answers for a torrent: whether it is cached, or known false for no answer.
	Says func(hash string) (is, known bool)
	// Down is what every request ends with, NoLink what a link does.
	Down, NoLink error
	User         string
	Users        map[string]string // by key, where it is not User
	Lapsed       bool              // the subscription of the account has ended
	NowForLinks  func() time.Time
	Questions    [][]string // that were asked
	Reads        map[string]int
}

// Takes is how many torrents one question takes.
const Takes = 50

// New is a service that has whatever it is asked for. Its Options make kind one that serves
// without items, which no kind has to be by itself.
func New(t testing.TB, kind string) *Service {
	return &Service{t: t, kind: kind, User: "somebody", NowForLinks: time.Now, Reads: map[string]int{}, Files: map[string][]debrid.File{},
		Says: func(string) (bool, bool) { return true, true }}
}

// Options are o with the service in place of the client of its kind.
func (f *Service) Options(o debrid.Options) debrid.Options {
	o.KeepServes, o.NewProvider = []string{f.kind}, f.newProvider
	return o
}

// With changes what the service says from now on.
func (f *Service) With(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *Service) newProvider(cfg config.DebridProvider, opts debrid.ProviderOptions) (debrid.Provider, error) {
	if cfg.Kind != f.kind {
		return debrid.NewProvider(cfg, opts)
	}
	return account{f, cfg.APIKey}, nil
}

type account struct {
	*Service
	key string
}

func (p account) Kind() string { return p.kind }

// asked is one request, and what it ends with.
func (p account) asked(ctx context.Context, what string) error {
	if err := debrid.SpendKeepRequest(ctx); err != nil {
		return err // it never leaves
	}
	p.Reads[what]++
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return p.Down
}

func (p account) Account(ctx context.Context) (debrid.Account, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	user := p.User
	if of, ok := p.Users[p.key]; ok {
		user = of
	}
	return debrid.Account{User: user, Premium: !p.Lapsed}, p.asked(ctx, "account")
}

func (p account) KeepCached(ctx context.Context, hashes []string) (map[string]bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(hashes) == 0 || len(hashes) > Takes {
		p.t.Errorf("a question for %d torrents", len(hashes))
	}
	if err := p.asked(ctx, "cached"); err != nil {
		return nil, err
	}
	p.Questions = append(p.Questions, slices.Clone(hashes))
	out := map[string]bool{}
	for _, hash := range hashes {
		if is, known := p.Says(hash); known {
			out[hash] = is
		}
	}
	return out, nil
}

func (p account) KeepFiles(ctx context.Context, hash string) ([]debrid.File, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.asked(ctx, "files"); err != nil {
		return nil, err
	}
	if is, known := p.Says(hash); known && !is {
		return nil, core.ErrNotCached
	}
	if files, ok := p.Files[hash]; ok {
		return slices.Clone(files), nil
	}
	return []debrid.File{{Path: "Film.1999.1080p/Film.1999.1080p.mkv", Size: 2_000_000_000}}, nil
}

func (p account) KeepLink(ctx context.Context, hash string, f debrid.File) (debrid.DirectLink, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.asked(ctx, "link"); err != nil {
		return debrid.DirectLink{}, err
	}
	if p.NoLink != nil {
		return debrid.DirectLink{}, p.NoLink
	}
	return debrid.DirectLink{URL: "https://media.example/" + hash + "/" + f.ID, Size: f.Size, Expires: p.NowForLinks().Add(4 * time.Hour)}, nil
}

func (p account) never(what string) error {
	p.t.Errorf("%s was asked for %s", p.kind, what)
	return fmt.Errorf("%s: %w", what, debrid.ErrUnsupported)
}

func (p account) CheckCached(context.Context, []string) (map[string]bool, error) {
	return nil, debrid.ErrUnsupported
}
func (p account) Find(context.Context, string) (string, error) {
	return "", p.never("an item")
}
func (p account) Acquire(context.Context, debrid.AcquireRequest) (*debrid.Acquired, error) {
	return nil, p.never("an add")
}
func (p account) Link(context.Context, debrid.Handle) (debrid.DirectLink, error) {
	return debrid.DirectLink{}, p.never("a link outside of its files")
}
func (p account) Remove(context.Context, string) error { return p.never("a removal") }
