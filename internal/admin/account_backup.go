package admin

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// AccountBackups belongs to the owner console and starts no workers.
type AccountBackups struct {
	dir  string
	now  func() time.Time
	read func(context.Context, string) debrid.Observation
	can  func(provider string) error
	// private says which hashes Ether knows as private.
	private func(ctx context.Context, hashes []string) (map[string]bool, error)
	// actions says what a restore would do about every listed hash.
	actions func(ctx context.Context, o debrid.Observation) (map[string]debrid.RestoreAction, error)
	begin   func(ctx context.Context, q debrid.RestoreStart) (accountRestorer, error)
	// mayDownload: see AccountRestorePlan.MayDownload.
	mayDownload func(provider string) bool
	write       func(path string, data []byte) error

	// files is held for the work in dir, and never by who holds mu.
	files sync.Mutex

	mu    sync.Mutex
	plans map[string]restorePreview
	// previews counts previews as they start. previewed is the number of the
	// newest one offered for a backup.
	previews  uint64
	previewed map[string]uint64
}

func NewAccountBackups(dataDir string, s *debrid.Service) *AccountBackups {
	b := &AccountBackups{now: time.Now, can: s.CanRestore, actions: s.RestoreActions, mayDownload: s.RestoreMayDownload, begin: func(ctx context.Context, q debrid.RestoreStart) (accountRestorer, error) {
		run, err := s.BeginRestore(ctx, q)
		if err != nil {
			return nil, err
		}
		return run, nil
	}, write: writePrivateFile}
	b.read = func(ctx context.Context, id string) debrid.Observation {
		return s.ObserveForBackup(ctx, id, func(context.Context) (time.Time, error) { return b.now(), nil })
	}
	b.private = func(ctx context.Context, hashes []string) (map[string]bool, error) {
		if err := s.NoteStoredPrivate(ctx); err != nil {
			return nil, err
		}
		return s.PrivateHashes(ctx, hashes)
	}
	if dataDir != "" {
		b.dir = filepath.Join(dataDir, "account-backups")
	}
	return b
}

func writePrivateFile(path string, data []byte) error { return atomicfile.Write(path, data, 0o600) }

func backupOwner(ctx context.Context) (int64, error) {
	a, ok := RequestAccess(ctx)
	if !ok || !a.Owner || a.OwnerAPIScope != "" {
		return 0, errors.New("account backups require the owner")
	}
	return a.OwnerID, ctx.Err()
}

// Keep filename and hash first for readers that use only those fields.
type accountRow struct {
	Filename string    `json:"filename"`
	Hash     string    `json:"hash"`
	Size     int64     `json:"size,omitempty"`
	Added    time.Time `json:"added,omitzero"`
	Provider string    `json:"provider,omitempty"`
	// Private: known as private when the backup was taken. Without it
	// nothing is known, which is not the same as public.
	Private bool `json:"private,omitempty"`
}

// The filename carries the run metadata even for an empty array.
type AccountBackupInfo struct {
	ID, Reason string
	OK         bool
	Created    time.Time
}

const (
	maxAccountBytes = 32 << 20
	maxAccountRows  = 16000
	// Ordinary backups: one of 1,200 items takes about 267 KB, so the number
	// is reached before the size.
	accountKeepFor                 = 7 * 24 * time.Hour
	maxBackupFiles, maxBackupBytes = 1024, 448 << 20
	// Backups taken before a removal stay longer, since a missing item may
	// only be noticed weeks later. Each holds what one removal takes, 50
	// items at most and about 21 KB with the longest names, so 1,200 items
	// removed one by one fit, and here too the number is reached first.
	preDeleteKeepFor               = 90 * 24 * time.Hour
	preDeleteFiles, preDeleteBytes = 2048, 64 << 20
)

// backupLimits says how long backups of this reason stay, and how many and
// how much of them may be kept. The two kinds never take each other's room.
func backupLimits(reason string) (keep time.Duration, files int, bytes int64) {
	if reason == "pre-delete" {
		return preDeleteKeepFor, preDeleteFiles, preDeleteBytes
	}
	return accountKeepFor, maxBackupFiles, maxBackupBytes
}

// ErrAccountBackupsFull is a backup refused at the limits. No backup that
// is not expired is removed to make room.
var ErrAccountBackupsFull = errors.New("the account backups are full: older ones are removed after 7 days, those taken before a removal after 90")

var (
	accountID      = regexp.MustCompile(`^v1-([0-9]{19})-(manual|scheduled|pre-delete|import)-(true|false)-[A-Z2-7]{26}$`)
	accountHash    = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	errAccountFile = errors.New("invalid account backup")
	errAccountRows = fmt.Errorf("%w: too many rows", errAccountFile)
	errNoBackup    = errors.New("no such account backup")
	errBackupDir   = errors.New("the account backups could not be read")
)

// backupInfo is what a backup's id says of it.
func backupInfo(id string) (AccountBackupInfo, bool) {
	m := accountID.FindStringSubmatch(id)
	if m == nil {
		return AccountBackupInfo{}, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	return AccountBackupInfo{ID: id, Reason: m[2], OK: m[3] == "true", Created: time.Unix(0, n).UTC()}, err == nil
}

func (b *AccountBackups) List(ctx context.Context) ([]AccountBackupInfo, error) {
	if _, err := backupOwner(ctx); err != nil {
		return nil, err
	}
	if b.dir == "" {
		return nil, errBackupDir
	}
	entries, err := os.ReadDir(b.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBackupDir, err)
	}
	var list []AccountBackupInfo
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !e.Type().IsRegular() {
			continue
		}
		if info, ok := backupInfo(id); ok {
			list = append(list, info)
		}
	}
	slices.Reverse(list)
	return list, nil
}

// Download returns the file of a backup.
func (b *AccountBackups) Download(ctx context.Context, id string) ([]byte, error) {
	if _, err := backupOwner(ctx); err != nil {
		return nil, err
	}
	if b.dir == "" {
		return nil, errBackupDir
	}
	if !accountID.MatchString(id) {
		return nil, errNoBackup
	}
	path := filepath.Join(b.dir, id+".json")
	fi, err := os.Lstat(path)
	if err == nil && (!fi.Mode().IsRegular() || fi.Size() > maxAccountBytes) {
		return nil, errAccountFile
	}
	var data []byte
	if err == nil {
		data, err = atomicfile.Read(ctx, path)
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, errNoBackup
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		return nil, fmt.Errorf("%w: %w", errBackupDir, err)
	}
	return data, nil
}

func decodeAccount(data []byte) ([]accountRow, error) {
	var rows []accountRow
	if len(data) > maxAccountBytes || json.Unmarshal(data, &rows) != nil || rows == nil {
		return nil, errAccountFile
	}
	if len(rows) > maxAccountRows {
		return nil, errAccountRows
	}
	for i, r := range rows {
		if !accountHash.MatchString(r.Hash) || r.Size < 0 {
			return nil, errAccountFile
		}
		rows[i] = cleanAccountRow(r)
	}
	return rows, nil
}

// Import stores an uploaded backup and says how many rows it has.
func (b *AccountBackups) Import(ctx context.Context, data []byte) (id string, items int, err error) {
	if _, err := backupOwner(ctx); err != nil {
		return "", 0, err
	}
	rows, err := decodeAccount(data)
	if err != nil {
		return "", 0, err
	}
	// An upload has no account reading to establish completeness.
	id, err = b.save(ctx, "import", debrid.Observation{}, rows)
	return id, len(rows), err
}

func (b *AccountBackups) save(ctx context.Context, reason string, o debrid.Observation, rows []accountRow) (string, error) {
	data, err := json.Marshal(rows)
	if err != nil || len(data) > maxAccountBytes {
		return "", errAccountFile
	}
	b.files.Lock()
	defer b.files.Unlock()
	list, err := b.List(ctx)
	if err != nil {
		return "", err
	}
	now := b.now().UTC()
	if !b.room(reason, len(data)) {
		b.prune(list, now)
		if !b.room(reason, len(data)) {
			return "", ErrAccountBackupsFull
		}
	}
	id := fmt.Sprintf("v1-%019d-%s-%t-%s", now.UnixNano(), reason, o.CompleteForBackup(len(rows)), rand.Text())
	if err := os.MkdirAll(b.dir, 0700); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := b.write(filepath.Join(b.dir, id+".json"), data); err != nil {
		return "", err
	}
	if err := atomicfile.SyncDir(b.dir); err != nil {
		return "", err
	}
	b.prune(list, now)
	return id, nil
}

// prune removes expired backups. One that cannot be removed stays for the
// next time; the backup just written stands either way.
func (b *AccountBackups) prune(list []AccountBackupInfo, now time.Time) {
	for _, old := range list {
		if keep, _, _ := backupLimits(old.Reason); now.Sub(old.Created) > keep && os.Remove(filepath.Join(b.dir, old.ID+".json")) == nil {
			b.forget(old.ID)
		}
	}
}

// forget drops what is known of a backup that is gone.
func (b *AccountBackups) forget(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.plans, id)
	delete(b.previewed, id)
}

// room reports whether a backup of size bytes fits beside those of its kind.
// Every file of the directory counts, whatever left it there: one that is no
// backup counts with the ordinary ones.
func (b *AccountBackups) room(reason string, size int) bool {
	entries, err := os.ReadDir(b.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	_, files, bytes := backupLimits(reason)
	bytes -= int64(size)
	for _, e := range entries {
		m := accountID.FindStringSubmatch(strings.TrimSuffix(e.Name(), ".json"))
		if (m != nil && m[2] == "pre-delete") != (reason == "pre-delete") {
			continue
		}
		files--
		if fi, err := e.Info(); err == nil {
			bytes -= fi.Size()
		}
	}
	return files > 0 && bytes >= 0
}

// Take backs the account up and says how many items the backup has.
func (b *AccountBackups) Take(ctx context.Context, providerID, reason string) (id string, items int, err error) {
	if _, err := backupOwner(ctx); err != nil {
		return "", 0, err
	}
	if reason != "manual" && reason != "scheduled" || providerID == "" {
		return "", 0, errAccountFile
	}
	o := b.read(ctx, providerID)
	if o.ProviderID != providerID {
		return "", 0, debrid.ErrUnsupported
	}
	if o.Coverage == debrid.CoverageUnsupported {
		return "", 0, cmp.Or(o.Err, debrid.ErrUnsupported)
	}
	id, err = b.capture(ctx, o, reason, o.Rows)
	return id, len(o.Rows), err
}

// BeforeDelete must succeed before the first delete. Never substitute
// another copy with the same hash.
func (b *AccountBackups) BeforeDelete(ctx context.Context, o debrid.Observation, items []debrid.ObservedItem) (string, error) {
	if _, err := backupOwner(ctx); err != nil {
		return "", err
	}
	if !o.CanShowPresence() || len(items) == 0 || len(items) > debrid.CleanupChoiceMax {
		return "", errAccountFile
	}
	listed := make(map[debrid.ObservedItem]bool, len(o.Rows))
	for _, item := range o.Rows {
		listed[item] = true
	}
	for _, item := range items {
		if !listed[item] || item.Kind != debrid.ObservedTorrent || item.ID == "" {
			return "", errAccountFile
		}
		delete(listed, item)
	}
	return b.capture(ctx, o, "pre-delete", items)
}

func (b *AccountBackups) capture(ctx context.Context, o debrid.Observation, reason string, items []debrid.ObservedItem) (string, error) {
	// Without rows only a whole answer says that the account is empty.
	if !o.CanShowPresence() || len(items) == 0 && !o.CompleteForBackup(0) {
		return "", errors.Join(debrid.ErrListIncomplete, o.Err)
	}
	if len(items) > maxAccountRows {
		return "", errAccountRows
	}
	hashes := make([]string, len(items))
	for i, item := range items {
		hashes[i] = item.Hash
	}
	private, err := b.private(ctx, hashes)
	if err != nil {
		return "", err
	}
	rows := make([]accountRow, 0, len(items))
	for _, item := range items {
		if !accountHash.MatchString(item.Hash) {
			return "", errAccountFile
		}
		d := o.Display[item]
		rows = append(rows, cleanAccountRow(accountRow{Filename: d.Name, Hash: item.Hash, Size: d.Size, Added: d.Added, Provider: o.Kind, Private: private[strings.ToLower(item.Hash)]}))
	}
	return b.save(ctx, reason, o, rows)
}
