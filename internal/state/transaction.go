package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"

	"paragit/internal/eol"
	"paragit/internal/fsops"
	"paragit/internal/model"
)

type Operation struct {
	Path               string            `json:"path"`
	Before             model.FileVersion `json:"before"`
	After              model.FileVersion `json:"after"`
	ExternalLink       bool              `json:"externalLink,omitempty"`
	BeforeMaterialized string            `json:"beforeMaterialized,omitempty"`
}
type Journal struct {
	SchemaVersion  int            `json:"schemaVersion"`
	WorkspaceID    string         `json:"workspaceId"`
	WriteToken     string         `json:"writeToken,omitempty"`
	FromGeneration uint64         `json:"fromGeneration"`
	Next           model.Snapshot `json:"next"`
	Operations     []Operation    `json:"operations"`
}
type Transaction struct {
	store     *Store
	journal   Journal
	prepared  bool
	paths     map[string]bool
	committed bool
	// replayed marks a transaction rebuilt from a journal left by an interrupted
	// run, whose atomic writes may have left temporary files behind.
	replayed bool
}

func (s *Store) Begin(next model.Snapshot) (*Transaction, error) {
	if _, err := s.Root.Lstat(JournalPath); err == nil {
		return nil, model.Fail(3, "recovery-required", "An unfinished transaction exists; run recover")
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	current, err := s.Load()
	if err != nil {
		return nil, err
	}
	if next.Manifest.Generation != current.Manifest.Generation+1 || next.Manifest.ID != current.Manifest.ID {
		return nil, fmt.Errorf("invalid state generation")
	}
	token, err := model.ID()
	if err != nil {
		return nil, err
	}
	return &Transaction{store: s, paths: map[string]bool{}, journal: Journal{SchemaVersion: 1, WorkspaceID: current.Manifest.ID, WriteToken: token, FromGeneration: current.Manifest.Generation, Next: next}}, nil
}
func (t *Transaction) canQueue(name string) error {
	if t.prepared {
		return fmt.Errorf("transaction already prepared")
	}
	if err := fsops.ValidateSourcePath(name); err != nil {
		return err
	}
	if t.paths[name] {
		return fmt.Errorf("duplicate transaction path")
	}
	return nil
}
func (t *Transaction) Add(name string, before, after model.FileVersion, body []byte, external bool) error {
	if err := t.canQueue(name); err != nil {
		return err
	}
	if after.Large() {
		return model.Fail(3, "file-too-large-to-journal", fmt.Sprintf("%s is %d bytes; a large file can only be written from a Git object", name, after.Size))
	}
	if after.Exists() {
		if model.Hash(body) != after.Hash || int64(len(body)) != after.Size {
			return fmt.Errorf("operation content does not match its hash")
		}
		if _, err := t.store.PutBlob(body); err != nil {
			return err
		}
	}
	return t.AddStaged(name, before, after, external)
}

// AddFromObject queues a write whose content is the Git object recorded on
// after. Nothing is staged: the content is read from Git when the transaction
// is applied or replayed, and verified against its recorded hash then.
func (t *Transaction) AddFromObject(name string, before, after model.FileVersion) error {
	if t.store.Objects == nil || after.ObjectID == "" || !after.Exists() {
		return fmt.Errorf("no Git object source for %s", name)
	}
	return t.AddStaged(name, before, after, false)
}

// sourced reports whether an operation's content comes from Git.
func (t *Transaction) sourced(version model.FileVersion) bool {
	return t.store.Objects != nil && version.ObjectID != "" && version.Exists()
}

// afterBody returns the bytes an operation writes, verified against its hash.
func (t *Transaction) afterBody(version model.FileVersion) ([]byte, error) {
	if t.sourced(version) {
		body, err := t.store.Objects.Read(version.ObjectID)
		if err == nil && model.Hash(body) == version.Hash && int64(len(body)) == version.Size {
			return body, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// Content comes from Git, so the lane's blob store has nothing to
			// fall back to. Falling through would replace the real cause (the
			// operation was cut off) with a misleading missing-file error.
			return nil, err
		}
		staged, stagedErr := t.store.Blob(version.Hash)
		if stagedErr == nil && int64(len(staged)) == version.Size {
			return staged, nil
		}
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("Git object %s does not match the recorded hash or size", version.ObjectID)
	}
	return t.store.Blob(version.Hash)
}

// AddStaged avoids retaining or re-reading payloads already staged by planning.
// Prepare verifies every referenced object before persisting a journal.
func (t *Transaction) AddStaged(name string, before, after model.FileVersion, external bool) error {
	if err := t.canQueue(name); err != nil {
		return err
	}
	if after.Large() && !t.sourced(after) {
		return model.Fail(3, "file-too-large-to-journal", fmt.Sprintf("%s is %d bytes and has no Git object to be written from, so it cannot be applied as a recoverable change", name, after.Size))
	}
	if err := validateVersion(before); err != nil {
		return err
	}
	if err := validateVersion(after); err != nil {
		return err
	}
	t.paths[name] = true
	t.journal.Operations = append(t.journal.Operations, Operation{Path: name, Before: before, After: after, ExternalLink: external})
	return nil
}
func (t *Transaction) Prepare(ctx context.Context) error {
	sort.Slice(t.journal.Operations, func(i, j int) bool {
		a, b := t.journal.Operations[i], t.journal.Operations[j]
		if a.After.Exists() != b.After.Exists() {
			return !a.After.Exists()
		}
		return a.Path < b.Path
	})
	if err := t.preflight(ctx, false); err != nil {
		return err
	}
	body, err := json.MarshalIndent(t.journal, "", "  ")
	if err != nil {
		return err
	}
	if int64(len(body)) > model.MaxMetadataBytes {
		return fmt.Errorf("journal exceeds metadata limit")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = t.store.Root.WriteAtomic(JournalPath, body, 0600); err != nil {
		return err
	}
	t.prepared = true
	return nil
}
func (t *Transaction) preflight(ctx context.Context, replay bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateSnapshot(t.journal.Next); err != nil {
		return err
	}
	if t.journal.WorkspaceID != t.journal.Next.Manifest.ID {
		return fmt.Errorf("journal changes workspace identity")
	}
	seen := map[string]bool{}
	for _, op := range t.journal.Operations {
		if seen[op.Path] {
			return fmt.Errorf("duplicate journal path")
		}
		seen[op.Path] = true
		if err := validateVersion(op.Before); err != nil {
			return err
		}
		if err := validateVersion(op.After); err != nil {
			return err
		}
		if op.BeforeMaterialized != "" && (op.Before.Kind != model.Regular || !digest.MatchString(op.BeforeMaterialized)) {
			return fmt.Errorf("invalid materialized before hash")
		}
	}
	snapshot, err := t.store.Load()
	if err != nil {
		return err
	}
	if snapshot.Manifest.Name != t.journal.Next.Manifest.Name || snapshot.Manifest.WorkspacePath != t.journal.Next.Manifest.WorkspacePath || snapshot.Manifest.CommonGitDir != t.journal.Next.Manifest.CommonGitDir || snapshot.Manifest.WorkRoot != t.journal.Next.Manifest.WorkRoot || snapshot.Manifest.RepositoryRoot != t.journal.Next.Manifest.RepositoryRoot {
		return fmt.Errorf("journal changes workspace ownership")
	}
	if snapshot.Manifest.ID != t.journal.WorkspaceID {
		return fmt.Errorf("journal workspace identity mismatch")
	}
	if replay && snapshot.Manifest.Generation == t.journal.Next.Manifest.Generation {
		expected := t.journal.Next
		expected.Manifest.RespectExecutableBits = t.store.RespectExecutableBits(expected.Manifest.RespectExecutableBits)
		actualBody, actualErr := json.Marshal(snapshot)
		expectedBody, expectedErr := json.Marshal(expected)
		if err := errors.Join(actualErr, expectedErr); err != nil {
			return err
		}
		if !bytes.Equal(actualBody, expectedBody) {
			return model.Fail(3, "committed-journal-mismatch", "The committed lane snapshot differs from the journal; inspect both before changing the lane")
		}
		t.committed = true
		return nil
	}
	if snapshot.Manifest.Generation != t.journal.FromGeneration {
		return model.Fail(3, "stale-journal", "Workspace generation changed")
	}
	respect := t.store.RespectExecutableBits(t.journal.Next.Manifest.RespectExecutableBits)
	operations := make(map[string]Operation, len(t.journal.Operations))
	for _, op := range t.journal.Operations {
		operations[op.Path] = op
	}
	temps := make(map[string]bool)
	for _, op := range t.journal.Operations {
		name := fsops.OwnedWritePath(t.journal.WriteToken, op.Path)
		if name == "" || !op.After.Exists() {
			continue
		}
		if temps[name] {
			return fmt.Errorf("atomic write path overlaps a journal path: %s", name)
		}
		temps[name] = true
	}
	// Each operation is checked independently and read-only, so the checks
	// overlap: on slow filesystems this is dominated by per-file latency.
	writes := make([]Operation, 0, len(t.journal.Operations))
	for _, op := range t.journal.Operations {
		if op.After.Exists() {
			writes = append(writes, op)
		}
	}
	if err = fsops.Parallel(ctx, len(writes), func(index int) error {
		return t.validateWriteShape(writes[index], operations)
	}); err != nil {
		return err
	}
	return fsops.Parallel(ctx, len(t.journal.Operations), func(index int) error {
		op := t.journal.Operations[index]
		if err := fsops.ValidateSourcePath(op.Path); err != nil {
			return err
		}
		if op.After.Exists() && !t.sourced(op.After) {
			body, blobErr := t.store.Blob(op.After.Hash)
			if blobErr != nil {
				return blobErr
			}
			if int64(len(body)) != op.After.Size {
				return fmt.Errorf("journal object size mismatch")
			}
		}
		if op.ExternalLink {
			allowed := false
			for _, mapping := range t.journal.Next.Manifest.Mappings {
				if mapping.Path == op.Path && model.Hash([]byte(mapping.Target)) == op.After.Hash {
					allowed = true
				}
			}
			if !allowed {
				return fmt.Errorf("unowned external link")
			}
		}
		current, _, _, readErr := t.readCurrentWithPlan(op, operations, respect, replay)
		if readErr != nil {
			return readErr
		}
		beforeMatches, readErr := t.matchesBefore(op, current)
		if readErr != nil {
			return readErr
		}
		if beforeMatches && !replay && op.Before.Kind == model.Regular && op.Before.Eol != eol.Raw {
			hash, err := t.materializedHash(op.Path)
			if err != nil {
				return err
			}
			t.journal.Operations[index].BeforeMaterialized = hash
		}
		if !beforeMatches {
			done := false
			if replay {
				if done, readErr = t.alreadyApplied(op, current, respect); readErr != nil {
					return readErr
				}
			}
			if !done {
				return model.Fail(3, "file-changed", "File changed since planning; preserved: "+op.Path)
			}
		}
		return nil
	})
}

func (t *Transaction) matchesBefore(op Operation, actual model.FileVersion) (bool, error) {
	if !actual.Equal(op.Before) || op.BeforeMaterialized == "" {
		return actual.Equal(op.Before), nil
	}
	hash, err := t.materializedHash(op.Path)
	return hash == op.BeforeMaterialized, err
}

func (t *Transaction) materializedHash(name string) (string, error) {
	info, err := t.store.Root.Lstat(name)
	if err != nil {
		return "", err
	}
	if info.Size() <= 1<<20 {
		body, readErr := t.store.Root.ReadRegular(name, info, 1<<20)
		return model.Hash(body), readErr
	}
	hash, _, err := t.store.Root.HashRegular(name, info)
	return hash, err
}

func (t *Transaction) readCurrent(op Operation, respect bool) (model.FileVersion, []byte, bool, error) {
	hint := op.Before
	if !hint.Exists() && op.After.Kind == model.Regular {
		hint = op.After
	}
	return readVersion(t.store.Root, op.Path, hint, respect, true)
}

func (t *Transaction) readCurrentWithPlan(op Operation, operations map[string]Operation, respect, replay bool) (model.FileVersion, []byte, bool, error) {
	parts := strings.Split(op.Path, "/")
	for n := 1; n < len(parts); n++ {
		parent := strings.Join(parts[:n], "/")
		info, err := t.store.Root.Lstat(parent)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return model.FileVersion{}, nil, false, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			planned, ok := operations[parent]
			if ok && (!planned.After.Exists() || (replay && !op.After.Exists() && planned.After.Exists())) {
				return model.FileVersion{Kind: model.Missing}, nil, false, nil
			}
			break
		}
	}
	return t.readCurrent(op, respect)
}
func (t *Transaction) Apply(ctx context.Context) error {
	if !t.prepared {
		return fmt.Errorf("transaction is not prepared")
	}
	if err := t.preflight(ctx, true); err != nil {
		return err
	}
	if t.committed {
		return t.finishCommitted()
	}
	if t.replayed {
		if err := t.removeInterruptedWrites(ctx); err != nil {
			return err
		}
	}
	respect := t.store.RespectExecutableBits(t.journal.Next.Manifest.RespectExecutableBits)
	operations := make(map[string]Operation, len(t.journal.Operations))
	for _, op := range t.journal.Operations {
		operations[op.Path] = op
	}
	// Prepare orders deletions first. They run one at a time so a file that is
	// about to become a directory (or the reverse) is gone before its
	// replacement is written; the independent writes then overlap.
	split := 0
	for split < len(t.journal.Operations) && !t.journal.Operations[split].After.Exists() {
		split++
	}
	staged := t.journal.WriteToken != "" && split < len(t.journal.Operations)
	if staged {
		if err := t.store.Root.StartWriteStaging(t.journal.WriteToken); err != nil {
			return err
		}
	}
	for _, op := range t.journal.Operations[:split] {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := t.applyOne(op, operations, respect); err != nil {
			return err
		}
	}
	// Regular files are written before symbolic links, each group concurrently.
	// Windows decides at creation whether a link is a file link or a directory
	// link by looking at what its target is at that moment, so a link to a
	// directory made before the directory exists is the wrong kind and cannot be
	// opened. Elsewhere the order is invisible.
	files, links := splitLinkWrites(t.journal.Operations[split:])
	if err := fsops.Parallel(ctx, len(files), func(index int) error {
		return t.applyOne(files[index], operations, respect)
	}); err != nil {
		return err
	}
	for _, op := range links {
		if dir := path.Dir(op.Path); dir != "." {
			if err := t.store.Root.MkdirAll(dir, 0700); err != nil {
				return err
			}
		}
	}
	waves := OrderLinkWaves(links, func(op Operation) string { return op.Path }, func(op Operation) (string, bool) {
		if op.ExternalLink {
			return "", false
		}
		body, err := t.afterBody(op.After)
		if err != nil {
			return "", false
		}
		return string(body), true
	})
	for _, wave := range waves {
		if err := fsops.Parallel(ctx, len(wave), func(index int) error {
			return t.applyOne(wave[index], operations, respect)
		}); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if staged {
		if err := t.store.Root.FinishWriteStaging(t.journal.WriteToken); err != nil {
			return err
		}
	}
	if err := t.store.Save(t.journal.Next); err != nil {
		return err
	}
	return t.finishCommitted()
}

func (t *Transaction) finishCommitted() error {
	if err := t.store.Root.Remove(JournalPath); err != nil {
		return fmt.Errorf("lane snapshot committed; journal cleanup requires recovery: %w", err)
	}
	if err := t.store.collect(t.journal.Next); err != nil {
		return fmt.Errorf("lane snapshot committed; object cleanup failed: %w", err)
	}
	return nil
}

// removeInterruptedWrites removes exact paths owned by this journal under the
// lane writer lock. Legacy journals cannot prove ownership of random siblings.
func (t *Transaction) removeInterruptedWrites(ctx context.Context) error {
	if t.journal.WriteToken == "" {
		return nil
	}
	if _, err := t.store.Root.Lstat(fsops.WriteStagingDirectory(t.journal.WriteToken)); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	return fsops.Parallel(ctx, len(t.journal.Operations), func(index int) error {
		op := t.journal.Operations[index]
		if !op.After.Exists() {
			return nil
		}
		name := fsops.OwnedWritePath(t.journal.WriteToken, op.Path)
		// Remove unlinks a link or an empty junction staging directory. It
		// cannot recursively remove contents if an unexpected directory exists.
		if err := t.store.Root.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	})
}

// alreadyApplied reports whether the file on disk is the operation's result.
// current was read under the before state's line-ending token. A file created
// from nothing has none, so a text file already written in its lane form
// (CRLF) is hashed as raw bytes and cannot equal the LF content Git stores.
// That made every replay of an interrupted create or sync fail on repositories
// that convert line endings. The comparison must use the token the operation
// itself would have written.
func (t *Transaction) alreadyApplied(op Operation, current model.FileVersion, respect bool) (bool, error) {
	if current.Kind != model.Regular || op.After.Kind != model.Regular {
		return current.Equal(op.After), nil
	}
	if respect && current.Mode != op.After.Mode {
		return false, nil
	}
	if op.Before.Eol == eol.Raw && op.After.Eol == eol.Raw {
		current.Mode = op.After.Mode
		return current.Equal(op.After), nil
	}
	// State keeps canonical versions for Git and reconciliation. Recovery
	// separately verifies the precise bytes the writer would have installed.
	info, err := t.store.Root.Lstat(op.Path)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() < op.After.Size || info.Size() > 2*op.After.Size {
		return false, nil
	}
	if op.After.Large() {
		hash, size, hashErr := t.store.Root.HashRegular(op.Path, info)
		return size == op.After.Size && hash == op.After.Hash, hashErr
	}
	canonical, err := t.afterBody(op.After)
	if err != nil {
		return false, err
	}
	want := eol.ToLane(canonical, op.After.Eol)
	if info.Size() != int64(len(want)) {
		return false, nil
	}
	actual, err := t.materializedHash(op.Path)
	return actual == model.Hash(want), err
}

// streamAfter writes a large file straight from its Git object. The bytes pass
// through once, are hashed on the way and are checked against the recorded hash
// and size before the file appears at its final name. A large file with no Git
// object cannot be replayed (nothing durable holds its bytes) and is refused
// when the transaction is queued, never here.
func (t *Transaction) streamAfter(op Operation) error {
	if !t.sourced(op.After) {
		return fmt.Errorf("large file %s has no Git object to write it from", op.Path)
	}
	return t.store.Root.WriteAtomicFromWithTemp(op.Path, os.FileMode(op.After.Mode), op.After.Size, op.After.Hash, fsops.OwnedWritePath(t.journal.WriteToken, op.Path), func(w io.Writer) error {
		_, err := t.store.Objects.Stream(op.After.ObjectID, w)
		return err
	})
}

// splitLinkWrites separates operations that write a symbolic link from the rest,
// keeping the journal order within each group.
func splitLinkWrites(operations []Operation) (files, links []Operation) {
	for _, op := range operations {
		if op.After.Kind == model.Symlink {
			links = append(links, op)
		} else {
			files = append(files, op)
		}
	}
	return files, links
}

// OrderLinkWaves groups symbolic links so links that traverse or point to another
// pending link run in a later wave, letting Windows see the target's final kind.
func OrderLinkWaves[T any](links []T, pathOf func(T) string, targetOf func(T) (string, bool)) [][]T {
	if len(links) <= 1 {
		if len(links) == 0 {
			return nil
		}
		return [][]T{links}
	}
	targets := make([]string, len(links))
	hasTarget := make([]bool, len(links))
	for i, op := range links {
		if target, ok := targetOf(op); ok {
			targets[i] = path.Clean(path.Join(path.Dir(pathOf(op)), target))
			hasTarget[i] = true
		}
	}
	remaining := make([]int, len(links))
	for i := range links {
		remaining[i] = i
	}
	var waves [][]T
	for len(remaining) > 0 {
		pending := make(map[string]bool, len(remaining))
		for _, idx := range remaining {
			pending[pathOf(links[idx])] = true
		}
		var wave []T
		var next []int
		for _, idx := range remaining {
			blocked := false
			if hasTarget[idx] {
				resolved := targets[idx]
				linkPath := pathOf(links[idx])
				for p := range pending {
					if p == linkPath {
						continue
					}
					if resolved == p || strings.HasPrefix(resolved, p+"/") || strings.HasPrefix(p, resolved+"/") {
						blocked = true
						break
					}
				}
			}
			if blocked {
				next = append(next, idx)
			} else {
				wave = append(wave, links[idx])
			}
		}
		if len(wave) == 0 {
			for _, idx := range remaining {
				wave = append(wave, links[idx])
			}
			waves = append(waves, wave)
			break
		}
		waves = append(waves, wave)
		remaining = next
	}
	return waves
}

// applyOne replays a single journalled operation. It is idempotent: a file
// already in its final state is left alone, and one that is neither the
// recorded before nor after state is preserved and reported.
func (t *Transaction) applyOne(op Operation, operations map[string]Operation, respect bool) error {
	current, _, wasDirectory, err := t.readCurrentWithPlan(op, operations, respect, t.replayed)
	if err != nil {
		return err
	}
	beforeMatches, err := t.matchesBefore(op, current)
	if err != nil {
		return err
	}
	if current.Equal(op.After) || !beforeMatches {
		done, doneErr := t.alreadyApplied(op, current, respect)
		if doneErr != nil {
			return doneErr
		}
		if done {
			return nil
		}
		if !beforeMatches {
			return model.Fail(3, "file-changed", "File changed during apply; preserved: "+op.Path)
		}
	}
	if !op.After.Exists() {
		return t.store.Root.Remove(op.Path)
	}
	if wasDirectory {
		if err = t.removeEmptyDestination(op.Path); err != nil {
			return err
		}
	}
	if op.After.Large() {
		return t.streamAfter(op)
	}
	body, err := t.afterBody(op.After)
	if err != nil {
		return err
	}
	staging := fsops.OwnedWritePath(t.journal.WriteToken, op.Path)
	switch op.After.Kind {
	case model.Regular:
		return t.store.Root.WriteAtomicWithTemp(op.Path, eol.ToLane(body, op.After.Eol), os.FileMode(op.After.Mode), staging)
	case model.Symlink:
		if op.ExternalLink {
			return t.store.Root.ReplaceDirectoryLinkWithTemp(op.Path, string(body), staging)
		}
		return t.store.Root.ReplaceSymlinkWithTemp(op.Path, string(body), false, staging)
	}
	return fmt.Errorf("unsupported file kind")
}

func (s *Store) Recover(ctx context.Context) error {
	body, err := s.Root.ReadFileLimit(JournalPath, model.MaxMetadataBytes)
	if err != nil {
		return err
	}
	var journal Journal
	if err = model.DecodeStrict(body, &journal); err != nil {
		return err
	}
	if journal.SchemaVersion != 1 || journal.Next.Manifest.Generation != journal.FromGeneration+1 ||
		(journal.WriteToken != "" && !model.ValidID(journal.WriteToken)) {
		return fmt.Errorf("unsupported or corrupt journal")
	}
	return (&Transaction{store: s, journal: journal, prepared: true, replayed: true}).Apply(ctx)
}
