package pebble

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/LeJamon/go-xrpl/storage/kvstore"
	cockroachpebble "github.com/cockroachdb/pebble"
)

const generationStateSuffix = ".generations.json"
const legacyGenerationStateVersion = 1
const generationStateVersion = 2
const generationMarkerName = ".goxrpl-generation.json"
const generationMarkerVersion = 1
const rotatingStoreMutationStripes = 256

var errGenerationNotOwned = errors.New("kvstore/pebble: generation is not owned by this store")

// ErrLegacyRotationState reports a version-1 rotation manifest that must be
// explicitly migrated while the store is offline.
var ErrLegacyRotationState = errors.New("kvstore/pebble: legacy rotation state requires explicit migration")

type generationState struct {
	Version       int    `json:"version"`
	OwnerID       string `json:"owner_id"`
	Writable      string `json:"writable"`
	Archive       string `json:"archive"`
	LastRotated   uint32 `json:"last_rotated,omitempty"`
	MinimumOnline uint32 `json:"minimum_online,omitempty"`
}

type legacyGenerationState struct {
	Version       int    `json:"version"`
	Writable      string `json:"writable"`
	Archive       string `json:"archive"`
	LastRotated   uint32 `json:"last_rotated,omitempty"`
	MinimumOnline uint32 `json:"minimum_online,omitempty"`
}

type generationMarker struct {
	Version int    `json:"version"`
	OwnerID string `json:"owner_id"`
	// Pending marks a base without a published manifest: no other generation holds data yet.
	Pending bool `json:"pending,omitempty"`
}

func validateGenerationState(state generationState) error {
	if state.Version != generationStateVersion {
		return fmt.Errorf(
			"kvstore/pebble: unsupported generation state version %d",
			state.Version,
		)
	}
	if err := validateGenerationName(state.Writable); err != nil {
		return fmt.Errorf("kvstore/pebble: invalid writable generation: %w", err)
	}
	if err := validateGenerationName(state.Archive); err != nil {
		return fmt.Errorf("kvstore/pebble: invalid archive generation: %w", err)
	}
	if state.Writable == state.Archive {
		return errors.New("kvstore/pebble: writable and archive generations must differ")
	}
	if err := validateOwnerID(state.OwnerID); err != nil {
		return err
	}
	return validateGenerationBoundaries(state.LastRotated, state.MinimumOnline)
}

func validateLegacyGenerationState(state legacyGenerationState) error {
	if state.Version != legacyGenerationStateVersion {
		return fmt.Errorf(
			"kvstore/pebble: unsupported legacy generation state version %d",
			state.Version,
		)
	}
	if err := validateGenerationName(state.Writable); err != nil {
		return fmt.Errorf("kvstore/pebble: invalid writable generation: %w", err)
	}
	if err := validateGenerationName(state.Archive); err != nil {
		return fmt.Errorf("kvstore/pebble: invalid archive generation: %w", err)
	}
	if state.Writable == state.Archive {
		return errors.New("kvstore/pebble: writable and archive generations must differ")
	}
	return validateGenerationBoundaries(state.LastRotated, state.MinimumOnline)
}

func validateGenerationName(name string) error {
	if !filepath.IsLocal(name) || name != filepath.Base(name) || name == "." {
		return fmt.Errorf("invalid generation path %q", name)
	}
	return nil
}

func validateOwnerID(ownerID string) error {
	decoded, err := hex.DecodeString(ownerID)
	if err != nil || len(decoded) != 16 || ownerID != strings.ToLower(ownerID) {
		return errors.New("kvstore/pebble: invalid generation owner")
	}
	return nil
}

func newOwnerID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", fmt.Errorf("kvstore/pebble: generate owner ID: %w", err)
	}
	return hex.EncodeToString(id[:]), nil
}

func validateGenerationBoundaries(lastRotated, minimumOnline uint32) error {
	if (lastRotated == 0) != (minimumOnline == 0) || minimumOnline > lastRotated {
		return errors.New("kvstore/pebble: invalid generation boundaries")
	}
	return nil
}

// RotatingStore stores new records in one Pebble generation and falls back to
// one archive generation on reads. Promote explicitly copies an archive record
// into the writable generation for online-delete preservation.
type RotatingStore struct {
	// Lock order is mu, archiveMu when needed, then mutation stripes in
	// ascending order. Put-only operations skip archiveMu.
	mu               sync.RWMutex
	archiveMu        sync.RWMutex
	archiveSynced    atomic.Bool
	rotateMu         sync.Mutex
	mutations        [rotatingStoreMutationStripes]sync.Mutex
	mutationVersions [rotatingStoreMutationStripes]uint64 // guarded by the corresponding stripe

	basePath              string
	statePath             string
	options               Options
	blockCache            *cockroachpebble.Cache
	ownerID               string
	unpublishedBaseMarker bool

	writable       *Store
	writablePath   string
	archive        *Store
	archivePath    string
	lastRotated    uint32
	minimumOnline  uint32
	syncDir        func(string) error
	syncGeneration func(*Store) error

	closed bool
}

// HasRotationState reports whether path has a durable generation manifest.
func HasRotationState(path string) (bool, error) {
	basePath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return false, fmt.Errorf("kvstore/pebble: resolve rotating path: %w", err)
	}
	info, err := os.Lstat(basePath + generationStateSuffix)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return false, errors.New("kvstore/pebble: generation state must not be a symlink")
		}
		if !info.Mode().IsRegular() {
			return false, errors.New("kvstore/pebble: generation state is not a regular file")
		}
		return true, nil
	}
	if !os.IsNotExist(err) {
		return false, err
	}
	if err := rejectUnmanifestedGenerations(basePath); err != nil {
		return false, err
	}
	return false, nil
}

func rejectUnmanifestedGenerations(basePath string) error {
	marker, marked, err := findGenerationMarker(basePath)
	if err != nil {
		return fmt.Errorf("kvstore/pebble: inspect unmanifested base generation: %w", err)
	}
	if marker.Pending {
		return nil
	}
	if marked {
		return errors.New("kvstore/pebble: generation state is missing but the base generation has an ownership marker")
	}

	parent := filepath.Dir(basePath)
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("kvstore/pebble: inspect unmanifested generations: %w", err)
	}
	prefix := "." + filepath.Base(basePath) + "-generation-"
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		generationPath := filepath.Join(parent, entry.Name())
		_, marked, err := findGenerationMarker(generationPath)
		if err != nil {
			return fmt.Errorf("kvstore/pebble: inspect unmanifested generation %s: %w", generationPath, err)
		}
		if marked {
			return fmt.Errorf(
				"kvstore/pebble: generation state is missing but generation %s has an ownership marker",
				generationPath,
			)
		}
	}
	return nil
}

func findGenerationMarker(path string) (generationMarker, bool, error) {
	marker, found, err := readGenerationMarker(path)
	if os.IsNotExist(err) {
		return generationMarker{}, false, nil
	}
	return marker, found, err
}

// MigrateLegacyRotationState upgrades a version-1 rotation manifest with
// durable ownership markers. The store must be offline, and the operator must
// verify that both manifest paths belong to this store before calling it.
func MigrateLegacyRotationState(path string) error {
	if path == "" {
		return errors.New("kvstore/pebble: rotating store path is empty")
	}
	basePath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("kvstore/pebble: resolve rotating path: %w", err)
	}
	r := &RotatingStore{
		basePath:  basePath,
		statePath: basePath + generationStateSuffix,
		syncDir:   syncDirectory,
	}
	data, err := readGenerationStateFile(r.statePath)
	if err != nil {
		return err
	}
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return fmt.Errorf("kvstore/pebble: decode generation state: %w", err)
	}
	if header.Version == generationStateVersion {
		state, found, err := r.loadState()
		if err != nil {
			return err
		}
		if !found {
			return errors.New("kvstore/pebble: generation state is unavailable")
		}
		r.ownerID = state.OwnerID
		for _, name := range []string{state.Writable, state.Archive} {
			generationPath, err := r.resolveGenerationPath(name)
			if err != nil {
				return err
			}
			if err := r.verifyOwnedGeneration(generationPath); err != nil {
				return fmt.Errorf("kvstore/pebble: verify generation %s: %w", generationPath, err)
			}
		}
		return nil
	}
	if header.Version != legacyGenerationStateVersion {
		return fmt.Errorf(
			"kvstore/pebble: unsupported generation state version %d",
			header.Version,
		)
	}

	var legacy legacyGenerationState
	if err := json.Unmarshal(data, &legacy); err != nil {
		return fmt.Errorf("kvstore/pebble: decode legacy generation state: %w", err)
	}
	if err := validateLegacyGenerationState(legacy); err != nil {
		return err
	}
	paths := make([]string, 0, 2)
	for _, name := range []string{legacy.Writable, legacy.Archive} {
		generationPath, err := r.resolveGenerationPath(name)
		if err != nil {
			return err
		}
		paths = append(paths, generationPath)
	}

	markers := make([]generationMarker, len(paths))
	marked := make([]bool, len(paths))
	for i, generationPath := range paths {
		marker, found, err := readGenerationMarker(generationPath)
		if err != nil {
			return fmt.Errorf("kvstore/pebble: inspect legacy generation %s: %w", generationPath, err)
		}
		markers[i] = marker
		marked[i] = found
	}
	for i := range markers {
		if !marked[i] {
			continue
		}
		if r.ownerID == "" {
			r.ownerID = markers[i].OwnerID
			continue
		}
		if r.ownerID != markers[i].OwnerID {
			return errors.New("kvstore/pebble: legacy generations have conflicting ownership markers")
		}
	}
	if r.ownerID == "" {
		r.ownerID, err = newOwnerID()
		if err != nil {
			return err
		}
	}
	for i, generationPath := range paths {
		if marked[i] {
			continue
		}
		if err := r.writeGenerationMarker(generationPath, false); err != nil {
			return fmt.Errorf("kvstore/pebble: mark legacy generation %s: %w", generationPath, err)
		}
	}
	for _, generationPath := range paths {
		if err := r.verifyOwnedGeneration(generationPath); err != nil {
			return fmt.Errorf("kvstore/pebble: verify migrated generation %s: %w", generationPath, err)
		}
	}
	_, err = r.saveState(generationState{
		Version:       generationStateVersion,
		OwnerID:       r.ownerID,
		Writable:      legacy.Writable,
		Archive:       legacy.Archive,
		LastRotated:   legacy.LastRotated,
		MinimumOnline: legacy.MinimumOnline,
	})
	if err != nil {
		return fmt.Errorf("kvstore/pebble: publish migrated generation state: %w", err)
	}
	return nil
}

// NewRotating opens a two-generation Pebble store. An existing database at
// path becomes the initial writable generation, so enabling online deletion
// does not copy or rename an operator's current database.
func NewRotating(path string, options Options) (*RotatingStore, error) {
	return NewRotatingWithCheck(path, options, nil)
}

// NewRotatingWithCheck validates each opened generation before publishing a
// new manifest or retiring orphaned generations. The check must be read-only.
func NewRotatingWithCheck(path string, options Options, check func(kvstore.KeyValueStore) error) (*RotatingStore, error) {
	if path == "" {
		return nil, errors.New("kvstore/pebble: rotating store path is empty")
	}
	resolved, perGenerationOptions, err := resolveRotatingOptions(options)
	if err != nil {
		return nil, err
	}
	r, found, err := prepareRotatingStore(path, perGenerationOptions)
	if err != nil {
		return nil, err
	}
	open := func(path string, cache *cockroachpebble.Cache, options Options) (*Store, error) {
		store, err := newWithCache(path, cache, options)
		if err != nil {
			return nil, err
		}
		if check != nil {
			if err := check(store); err != nil {
				return nil, errors.Join(err, store.Close())
			}
		}
		return store, nil
	}
	if err := r.openGenerations(resolved.BlockCacheBytes, found, open); err != nil {
		return nil, err
	}
	return r, nil
}

func prepareRotatingStore(path string, options Options) (*RotatingStore, bool, error) {
	basePath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return nil, false, fmt.Errorf("kvstore/pebble: resolve rotating path: %w", err)
	}
	r := &RotatingStore{
		basePath:  basePath,
		statePath: basePath + generationStateSuffix,
		options:   options,
		syncDir:   syncDirectory,
		syncGeneration: func(store *Store) error {
			return store.Sync()
		},
	}

	state, found, err := r.loadState()
	if err != nil {
		return nil, false, err
	}
	if !found {
		if err := rejectUnmanifestedGenerations(basePath); err != nil {
			return nil, false, err
		}
	}
	parent := filepath.Dir(basePath)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, false, fmt.Errorf("kvstore/pebble: create rotating parent: %w", err)
	}
	if found {
		r.ownerID = state.OwnerID
		r.writablePath, err = r.resolveGenerationPath(state.Writable)
		if err != nil {
			return nil, false, err
		}
		r.archivePath, err = r.resolveGenerationPath(state.Archive)
		if err != nil {
			return nil, false, err
		}
		for _, generationPath := range []string{r.writablePath, r.archivePath} {
			if verifyErr := r.verifyOwnedGeneration(generationPath); verifyErr != nil {
				return nil, false, fmt.Errorf(
					"kvstore/pebble: generation %s is unavailable: %w",
					generationPath,
					verifyErr,
				)
			}
		}
		r.lastRotated = state.LastRotated
		r.minimumOnline = state.MinimumOnline
	} else {
		r.writablePath = basePath
		r.ownerID, err = r.prepareInitialGeneration()
		if err != nil {
			return nil, false, err
		}
		r.archivePath, err = r.newGenerationPath()
		if err != nil {
			return nil, false, errors.Join(err, r.rollbackBaseMarker())
		}
	}
	return r, found, nil
}

type generationOpener func(string, *cockroachpebble.Cache, Options) (*Store, error)

func (r *RotatingStore) openGenerations(
	blockCacheBytes int64,
	existingState bool,
	openGeneration generationOpener,
) (resultErr error) {
	published := existingState
	r.blockCache = cockroachpebble.NewCache(blockCacheBytes)
	defer func() {
		if resultErr != nil {
			r.blockCache.Unref()
			if !published {
				resultErr = errors.Join(resultErr, r.rollbackBaseMarker())
			}
		}
	}()

	var err error
	r.writable, err = openGeneration(r.writablePath, r.blockCache, r.options)
	if err != nil {
		var cleanupErr error
		if !existingState {
			cleanupErr = r.removeOwnedGeneration(r.archivePath)
		}
		return errors.Join(err, cleanupErr)
	}
	r.archive, err = openGeneration(r.archivePath, r.blockCache, r.options)
	if err != nil {
		cleanupErr := r.writable.Close()
		if !existingState {
			cleanupErr = errors.Join(cleanupErr, r.removeOwnedGeneration(r.archivePath))
		}
		return errors.Join(err, cleanupErr)
	}
	if !existingState {
		statePublished, saveErr := r.saveState(generationState{
			Version:  generationStateVersion,
			OwnerID:  r.ownerID,
			Writable: filepath.Base(r.writablePath),
			Archive:  filepath.Base(r.archivePath),
		})
		if statePublished {
			published = true
			r.unpublishedBaseMarker = false
		}
		if saveErr != nil {
			cleanupErr := errors.Join(r.archive.Close(), r.writable.Close())
			if !statePublished {
				cleanupErr = errors.Join(cleanupErr, r.removeOwnedGeneration(r.archivePath))
			}
			return errors.Join(saveErr, cleanupErr)
		}
	}
	err = r.settleBaseMarker()
	if err == nil {
		err = r.cleanupOrphans()
	}
	if err != nil {
		_ = r.archive.Close()
		_ = r.writable.Close()
		return err
	}
	return nil
}

// Get returns key from the writable generation or falls back to the archive.
func (r *RotatingStore) Get(key []byte) ([]byte, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, kvstore.ErrClosed
	}
	return r.getLocked(key, false)
}

// CheckArchive pins the archive while check inspects records that the
// writable generation might shadow. The callback must only read the store.
func (r *RotatingStore) CheckArchive(check func(kvstore.KeyValueStore) error) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return kvstore.ErrClosed
	}
	r.archiveMu.RLock()
	defer r.archiveMu.RUnlock()
	return check(r.archive)
}

// GetBatch reads an explicit set of keys in sorted order, preferring the
// writable generation for keys present in both generations. It never promotes
// archive records.
func (r *RotatingStore) GetBatch(
	ctx context.Context,
	keys [][]byte,
	maxNodes, maxBytes int,
) ([]kvstore.ReadResult, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, kvstore.ErrClosed
	}
	if len(keys) == 0 {
		return readBatch(ctx, keys, maxNodes, maxBytes, nil)
	}
	if err := validateBatchReadLimits(keys, maxNodes, maxBytes); err != nil {
		return nil, err
	}
	if ctx == nil {
		return nil, errors.New("kvstore/pebble: nil batch read context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.archiveMu.RLock()
	defer r.archiveMu.RUnlock()
	writable, err := r.writable.newPointIterator()
	if err != nil {
		return nil, err
	}
	archive, err := r.archive.newPointIterator()
	if err != nil {
		return nil, errors.Join(err, writable.Close())
	}

	read := func(key []byte, remaining int, allowOversized bool) ([]byte, bool, bool, error) {
		value, found, tooLarge, err := writable.get(key, remaining, allowOversized)
		if err != nil || found || tooLarge {
			return value, found, tooLarge, err
		}
		return archive.get(key, remaining, allowOversized)
	}
	results, readErr := readBatch(ctx, keys, maxNodes, maxBytes, read)
	archiveCloseErr := archive.Close()
	writableCloseErr := writable.Close()
	if readErr != nil || archiveCloseErr != nil || writableCloseErr != nil {
		return nil, errors.Join(readErr, archiveCloseErr, writableCloseErr)
	}
	return results, nil
}

// CanRotateWithoutRefresh reports whether the archive is empty.
func (r *RotatingStore) CanRotateWithoutRefresh() (bool, error) {
	return r.CanRotateWithoutRefreshExcept(nil)
}

// CanRotateWithoutRefreshExcept ignores a key the caller preserves at rotation.
func (r *RotatingStore) CanRotateWithoutRefreshExcept(key []byte) (canRotate bool, resultErr error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return false, kvstore.ErrClosed
	}
	iter, err := r.archive.NewIterator(nil, nil)
	if err != nil {
		return false, err
	}
	defer func() {
		resultErr = errors.Join(resultErr, iter.Close())
	}()
	hasRecords := iter.Next()
	if hasRecords && key != nil && bytes.Equal(iter.Key(), key) {
		hasRecords = iter.Next()
	}
	if err := iter.Error(); err != nil {
		return false, err
	}
	return !hasRecords, nil
}

// Promote fetches key and copies an archive hit into the writable generation.
func (r *RotatingStore) Promote(key []byte) ([]byte, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, kvstore.ErrClosed
	}
	mutation := &r.mutations[mutationStripe(key)]
	mutation.Lock()
	defer mutation.Unlock()
	return r.getLocked(key, true)
}

// PromoteBatch resolves and promotes a bounded hash-sorted group.
func (r *RotatingStore) PromoteBatch(
	keys [][]byte,
	maxBytes int,
) (promotions []kvstore.Promotion, stats kvstore.PromotionStats, resultErr error) {
	stats.Requested = len(keys)
	if len(keys) == 0 {
		return nil, stats, nil
	}
	if maxBytes <= 0 {
		return nil, stats, errors.New("kvstore/pebble: promotion byte limit must be positive")
	}

	sorted := make([][]byte, len(keys))
	for i, key := range keys {
		sorted[i] = append([]byte(nil), key...)
	}
	sort.SliceStable(sorted, func(i, j int) bool { return bytes.Compare(sorted[i], sorted[j]) < 0 })

	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, stats, kvstore.ErrClosed
	}
	// Deletes wait through commit, so a prefetched writable hit cannot disappear.
	// Put-only operations can proceed while either generation is read.
	r.archiveMu.RLock()
	defer r.archiveMu.RUnlock()
	var warmed []promotionPrefetch
	var versions [rotatingStoreMutationStripes]uint64
	var prefetchErr error
	for attempt := 0; attempt <= promotionRetryLimit; attempt++ {
		warmed, versions, prefetchErr = r.prefetchPromotionPass(
			sorted,
			maxBytes,
			warmed,
			versions,
			&stats,
		)
		selectedKeys := sorted
		if prefetchErr == nil {
			selectedKeys = sorted[:len(warmed)]
		}
		locked := r.lockMutations(selectedKeys)
		mismatches := 0
		for _, key := range selectedKeys {
			if r.mutationVersions[mutationStripe(key)] != versions[mutationStripe(key)] {
				mismatches++
			}
		}
		stats.VersionMismatches += mismatches
		if mismatches == 0 {
			if prefetchErr != nil {
				r.unlockMutations(&locked)
				return nil, stats, prefetchErr
			}
			promotions, resultErr = r.commitPromotions(
				selectedKeys,
				warmed,
				maxBytes,
				make([]kvstore.Promotion, 0, len(selectedKeys)),
				&stats,
			)
			r.unlockMutations(&locked)
			return promotions, stats, resultErr
		}
		r.unlockMutations(&locked)
		if attempt < promotionRetryLimit {
			stats.Retries++
		}
	}
	if prefetchErr != nil {
		return nil, stats, prefetchErr
	}

	// Continuous mutation cannot starve the batch. Resolve one key at a time
	// after the retry budget, so a cold lookup holds only its own stripe.
	sorted = sorted[:len(warmed)]
	promotions = make([]kvstore.Promotion, 0, len(sorted))
	for index, key := range sorted {
		var consumed bool
		promotions, consumed, resultErr = r.promoteOne(
			key,
			warmed[index],
			versions[mutationStripe(key)],
			maxBytes,
			promotions,
			&stats,
		)
		if resultErr != nil {
			return nil, stats, resultErr
		}
		if !consumed {
			break
		}
	}
	return promotions, stats, nil
}

const promotionRetryLimit = 2

func (r *RotatingStore) promoteOne(
	key []byte,
	candidate promotionPrefetch,
	version uint64,
	maxBytes int,
	promotions []kvstore.Promotion,
	stats *kvstore.PromotionStats,
) ([]kvstore.Promotion, bool, error) {
	stripe := mutationStripe(key)
	r.mutations[stripe].Lock()
	defer r.mutations[stripe].Unlock()
	if r.mutationVersions[stripe] != version {
		stats.Fallbacks++
		iter, err := r.writable.newPointIterator()
		if err != nil {
			return nil, false, err
		}
		value, found, tooLarge, readErr := iter.get(key, maxBytes-stats.BufferedBytes, len(promotions) == 0)
		if err := errors.Join(readErr, iter.Close()); err != nil {
			return nil, false, err
		}
		if tooLarge {
			return promotions, false, nil
		}
		stats.PrefetchBytes += len(value)
		if found {
			stats.ArchiveLookupsAvoided++
			candidate = promotionPrefetch{value: value, found: true, writable: true}
		} else if candidate.writable {
			candidate = promotionPrefetch{}
		}
	}
	before := len(promotions)
	promotions, err := r.commitPromotions(
		[][]byte{key},
		[]promotionPrefetch{candidate},
		maxBytes,
		promotions,
		stats,
	)
	return promotions, len(promotions) > before, err
}

func (r *RotatingStore) commitPromotions(
	sorted [][]byte,
	candidates []promotionPrefetch,
	maxBytes int,
	promotions []kvstore.Promotion,
	stats *kvstore.PromotionStats,
) (result []kvstore.Promotion, resultErr error) {
	var batch kvstore.Batch
	defer func() {
		if batch != nil {
			resultErr = errors.Join(resultErr, batch.Close())
		}
	}()

	stagedPromoted := 0
	stagedPromotedBytes := 0
	for index, key := range sorted {
		remaining := maxBytes - stats.BufferedBytes
		candidate := candidates[index]
		if candidate.err != nil {
			// A concurrent copy-forward can supersede an archive failure without
			// changing the logical value or advancing its mutation version.
			iter, err := r.writable.newPointIterator()
			if err != nil {
				return nil, errors.Join(candidate.err, err)
			}
			value, found, tooLarge, readErr := iter.get(key, remaining, len(promotions) == 0)
			if err := errors.Join(readErr, iter.Close()); err != nil {
				return nil, errors.Join(candidate.err, err)
			}
			if tooLarge {
				break
			}
			if !found {
				return nil, candidate.err
			}
			stats.PrefetchBytes += len(value)
			stats.ArchiveLookupsAvoided++
			candidate = promotionPrefetch{value: value, found: true, writable: true}
		}
		value, found := candidate.value, candidate.found
		if found && len(value) > remaining && len(promotions) > 0 {
			break
		}
		if candidate.writable {
			stats.WritableHits++
			stats.BufferedBytes += len(value)
			promotions = append(promotions, kvstore.Promotion{
				Key: append([]byte(nil), key...), Value: value, Found: true,
			})
			stats.Consumed++
			continue
		}
		stats.WritableMisses++
		if !found {
			stats.ArchiveMisses++
			promotions = append(promotions, kvstore.Promotion{Key: append([]byte(nil), key...)})
			stats.Consumed++
			continue
		}

		stats.ArchiveHits++
		stats.BufferedBytes += len(value)
		if batch == nil {
			var err error
			batch, err = r.writable.NewBatch()
			if err != nil {
				return nil, err
			}
		}
		if err := batch.Put(key, value); err != nil {
			return nil, err
		}
		stagedPromoted++
		stagedPromotedBytes += len(value)
		promotions = append(promotions, kvstore.Promotion{
			Key: append([]byte(nil), key...), Value: value, Found: true,
		})
		stats.Consumed++
	}
	if stagedPromoted > 0 {
		// Copying the pinned archive value does not change the logical value
		// observed by concurrent promotions. Real mutations still invalidate it.
		if err := batch.Write(); err != nil {
			return nil, fmt.Errorf("kvstore/pebble: promote archive batch: %w", err)
		}
		stats.Promoted += stagedPromoted
		stats.PromotedBytes += stagedPromotedBytes
		stats.Batches++
	}
	return promotions, nil
}

type promotionPrefetch struct {
	value    []byte
	found    bool
	writable bool
	err      error
}

func (r *RotatingStore) prefetchPromotionPass(
	keys [][]byte,
	maxBytes int,
	previous []promotionPrefetch,
	previousVersions [rotatingStoreMutationStripes]uint64,
	stats *kvstore.PromotionStats,
) (records []promotionPrefetch, versions [rotatingStoreMutationStripes]uint64, resultErr error) {
	selected := r.lockMutations(keys)
	for index, locked := range selected {
		if locked {
			versions[index] = r.mutationVersions[index]
		}
	}
	// Observation is read-only and must not invalidate another promotion.
	r.unlockMutations(&selected)
	writable, err := r.writable.newPointIterator()
	if err != nil {
		return nil, versions, err
	}
	defer func() {
		if closeErr := writable.Close(); closeErr != nil {
			resultErr = errors.Join(resultErr, closeErr)
			if len(records) > 0 {
				resultErr = errors.Join(resultErr, records[len(records)-1].err)
			}
		}
	}()

	var archive *pointIterator
	defer func() {
		if archive == nil {
			return
		}
		closeErr := archive.Close()
		if len(records) > 0 && records[len(records)-1].err != nil {
			last := &records[len(records)-1]
			last.err = errors.Join(last.err, closeErr)
		} else {
			resultErr = errors.Join(resultErr, closeErr)
		}
	}()

	records = make([]promotionPrefetch, 0, len(keys))
	buffered := 0
	for index, key := range keys {
		var record promotionPrefetch
		fresh := index >= len(previous) || versions[mutationStripe(key)] != previousVersions[mutationStripe(key)]
		if !fresh {
			record = previous[index]
			if record.found && len(record.value) > maxBytes-buffered && len(records) > 0 {
				break
			}
		} else {
			value, found, tooLarge, readErr := writable.get(key, maxBytes-buffered, len(records) == 0)
			if readErr != nil {
				return records, versions, readErr
			}
			if tooLarge {
				break
			}
			record = promotionPrefetch{value: value, found: found, writable: found}
			if found {
				stats.ArchiveLookupsAvoided++
			} else {
				if archive == nil {
					archive, err = r.archive.newPointIterator()
					if err != nil {
						return records, versions, err
					}
				}
				stats.ArchiveLookups++
				value, found, tooLarge, readErr = archive.get(key, maxBytes-buffered, len(records) == 0)
				if tooLarge {
					break
				}
				record = promotionPrefetch{value: value, found: found, err: readErr}
			}
			stats.PrefetchBytes += len(value)
		}
		records = append(records, record)
		buffered += len(record.value)
		if record.err != nil {
			break
		}
	}
	return records, versions, nil
}

// CacheMetrics returns a point-in-time snapshot of the shared block cache.
func (r *RotatingStore) CacheMetrics() kvstore.CacheMetrics {
	metrics := r.blockCache.Metrics()
	return kvstore.CacheMetrics{Hits: metrics.Hits, Misses: metrics.Misses}
}

// IOMetrics returns a point-in-time snapshot of Pebble persistence counters.
func (r *RotatingStore) IOMetrics() kvstore.IOMetrics {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed || r.writable == nil || r.archive == nil {
		return kvstore.IOMetrics{}
	}
	var metrics kvstore.IOMetrics
	addIOMetrics(&metrics, r.writable.db.Metrics())
	addIOMetrics(&metrics, r.archive.db.Metrics())
	return metrics
}

func addIOMetrics(result *kvstore.IOMetrics, metrics *cockroachpebble.Metrics) {
	result.LogicalBytesWritten += metrics.WAL.BytesIn
	result.WALBytesWritten += metrics.WAL.BytesWritten
	result.MemTableBytes += metrics.MemTable.Size
	for _, level := range metrics.Levels {
		result.FlushBytesWritten += level.BytesFlushed
		result.CompactionBytesRead += level.BytesRead
		result.CompactionBytesWritten += level.BytesCompacted
		if level.Size > 0 {
			result.SSTableBytes += uint64(level.Size)
		}
	}
}

func (r *RotatingStore) lockMutations(keys [][]byte) [rotatingStoreMutationStripes]bool {
	var selected [rotatingStoreMutationStripes]bool
	for _, key := range keys {
		selected[mutationStripe(key)] = true
	}
	for index := range selected {
		if selected[index] {
			r.mutations[index].Lock()
		}
	}
	return selected
}

func (r *RotatingStore) unlockMutations(selected *[rotatingStoreMutationStripes]bool) {
	for index := len(selected) - 1; index >= 0; index-- {
		if selected[index] {
			r.mutations[index].Unlock()
		}
	}
}

func (r *RotatingStore) advanceMutationVersions(selected *[rotatingStoreMutationStripes]bool) {
	for index, changed := range selected {
		if changed {
			r.mutationVersions[index]++
		}
	}
}

func mutationStripe(key []byte) int {
	const (
		offset = uint32(2166136261)
		prime  = uint32(16777619)
	)
	hash := offset
	for _, value := range key {
		hash ^= uint32(value)
		hash *= prime
	}
	return int(hash % rotatingStoreMutationStripes)
}

func (r *RotatingStore) getLocked(key []byte, promote bool) ([]byte, error) {
	data, err := r.writable.Get(key)
	if err == nil {
		return data, nil
	}
	if !errors.Is(err, kvstore.ErrNotFound) {
		return nil, err
	}
	data, err = r.archive.Get(key)
	if err != nil {
		return nil, err
	}
	if promote {
		r.mutationVersions[mutationStripe(key)]++
		if err := r.writable.Put(key, data); err != nil {
			return nil, fmt.Errorf("kvstore/pebble: promote archive record: %w", err)
		}
	}
	return data, nil
}

// Put writes key and value to the writable generation.
func (r *RotatingStore) Put(key []byte, value []byte) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return kvstore.ErrClosed
	}
	mutation := &r.mutations[mutationStripe(key)]
	mutation.Lock()
	defer mutation.Unlock()
	r.mutationVersions[mutationStripe(key)]++
	return r.writable.Put(key, value)
}

// NewBatch returns a batch that applies operations to the rotating store.
func (r *RotatingStore) NewBatch() (kvstore.Batch, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, kvstore.ErrClosed
	}
	return &rotatingBatch{store: r}, nil
}

// NewIterator returns a merged iterator over both generations.
func (r *RotatingStore) NewIterator(prefix []byte, start []byte) (kvstore.Iterator, error) {
	r.mu.RLock()
	if r.closed {
		r.mu.RUnlock()
		return nil, kvstore.ErrClosed
	}
	writable, err := r.writable.NewIterator(prefix, start)
	if err != nil {
		r.mu.RUnlock()
		return nil, err
	}
	archive, err := r.archive.NewIterator(prefix, start)
	if err != nil {
		closeErr := writable.Close()
		r.mu.RUnlock()
		return nil, errors.Join(err, closeErr)
	}
	return &rotatingIterator{
		store:    r,
		writable: writable,
		archive:  archive,
	}, nil
}

// Sync flushes the writable generation and any pending archive deletes.
func (r *RotatingStore) Sync() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return kvstore.ErrClosed
	}
	writableErr := r.syncGeneration(r.writable)

	// Concurrent syncs can share the read lock, but an archive delete must
	// not land between the flush and marking the generation clean.
	r.archiveMu.RLock()
	defer r.archiveMu.RUnlock()
	if r.archiveSynced.Load() {
		return writableErr
	}
	archiveErr := r.syncGeneration(r.archive)
	if archiveErr == nil {
		r.archiveSynced.Store(true)
	}
	return errors.Join(writableErr, archiveErr)
}

// Close closes both generations.
func (r *RotatingStore) Close() error {
	r.rotateMu.Lock()
	defer r.rotateMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	err := errors.Join(r.writable.Close(), r.archive.Close())
	r.blockCache.Unref()
	return err
}

// RotationState returns the boundary committed with the active generation pair.
func (r *RotatingStore) RotationState() (uint32, uint32) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lastRotated, r.minimumOnline
}

// RotationIdentity returns a path-free snapshot of the durable manifest.
func (r *RotatingStore) RotationIdentity() (kvstore.RotationIdentity, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return kvstore.RotationIdentity{}, kvstore.ErrClosed
	}
	owner, err := hex.DecodeString(r.ownerID)
	if err != nil || len(owner) != 16 {
		return kvstore.RotationIdentity{}, errors.New("kvstore/pebble: invalid rotation owner ID")
	}
	identity := kvstore.RotationIdentity{
		WritableID:    sha256.Sum256([]byte(filepath.Base(r.writablePath))),
		ArchiveID:     sha256.Sum256([]byte(filepath.Base(r.archivePath))),
		LastRotated:   r.lastRotated,
		MinimumOnline: r.minimumOnline,
	}
	copy(identity.OwnerID[:], owner)
	return identity, nil
}

// Rotate durably publishes a fresh writable generation before retiring the
// former archive. No operation can observe the in-memory swap before the
// generation manifest is durable.
func (r *RotatingStore) Rotate(lastRotated, minimumOnline uint32) (bool, error) {
	committed, retire, err := r.RotateWithRetirement(lastRotated, minimumOnline)
	if retire != nil {
		err = errors.Join(err, retire())
	}
	return committed, err
}

// RotateWithRetirement publishes the generation pair, but transfers retirement
// of the detached archive to the caller. rotateMu remains held until retirement
// completes, serializing both subsequent rotations and Close without blocking
// ordinary operations on the new pair. Callers must always invoke retirement.
func (r *RotatingStore) RotateWithRetirement(lastRotated, minimumOnline uint32) (committed bool, retirement func() error, err error) {
	if lastRotated == 0 || minimumOnline == 0 {
		return false, nil, errors.New("kvstore/pebble: rotation boundaries must be non-zero")
	}
	if err := validateGenerationBoundaries(lastRotated, minimumOnline); err != nil {
		return false, nil, err
	}
	r.rotateMu.Lock()
	defer func() {
		if retirement == nil {
			r.rotateMu.Unlock()
		}
	}()

	r.mu.RLock()
	if r.closed {
		r.mu.RUnlock()
		return false, nil, kvstore.ErrClosed
	}
	completed := r.lastRotated
	completedMinimum := r.minimumOnline
	r.mu.RUnlock()
	if lastRotated <= completed {
		if lastRotated == completed && minimumOnline != completedMinimum {
			return false, nil, fmt.Errorf(
				"kvstore/pebble: rotation boundary %d has minimum online %d, not %d",
				lastRotated,
				completedMinimum,
				minimumOnline,
			)
		}
		return true, nil, nil
	}
	if completedMinimum != 0 && minimumOnline < completedMinimum {
		return false, nil, fmt.Errorf(
			"kvstore/pebble: minimum online %d precedes committed minimum %d",
			minimumOnline,
			completedMinimum,
		)
	}

	newPath, err := r.newGenerationPath()
	if err != nil {
		return false, nil, err
	}
	r.mu.RLock()
	if r.closed {
		r.mu.RUnlock()
		_ = r.removeOwnedGeneration(newPath)
		return false, nil, kvstore.ErrClosed
	}
	newWritable, err := newWithCache(newPath, r.blockCache, r.options)
	r.mu.RUnlock()
	if err != nil {
		_ = r.removeOwnedGeneration(newPath)
		return false, nil, err
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = newWritable.Close()
		_ = r.removeOwnedGeneration(newPath)
		return false, nil, kvstore.ErrClosed
	}
	if err := r.writable.Sync(); err != nil {
		r.mu.Unlock()
		_ = newWritable.Close()
		_ = r.removeOwnedGeneration(newPath)
		return false, nil, err
	}

	oldArchive := r.archive
	oldArchivePath := r.archivePath
	oldWritable := r.writable
	oldWritablePath := r.writablePath
	oldLastRotated := r.lastRotated
	oldMinimumOnline := r.minimumOnline

	r.writable = newWritable
	r.writablePath = newPath
	r.archive = oldWritable
	r.archivePath = oldWritablePath
	r.lastRotated = lastRotated
	r.minimumOnline = minimumOnline
	state := generationState{
		Version:       generationStateVersion,
		OwnerID:       r.ownerID,
		Writable:      filepath.Base(newPath),
		Archive:       filepath.Base(oldWritablePath),
		LastRotated:   lastRotated,
		MinimumOnline: minimumOnline,
	}
	if err := validateGenerationState(state); err != nil {
		r.writable = oldWritable
		r.writablePath = oldWritablePath
		r.archive = oldArchive
		r.archivePath = oldArchivePath
		r.lastRotated = oldLastRotated
		r.minimumOnline = oldMinimumOnline
		r.mu.Unlock()
		_ = newWritable.Close()
		_ = r.removeOwnedGeneration(newPath)
		return false, nil, err
	}
	published, saveErr := r.saveState(state)
	if saveErr != nil && !published {
		r.writable = oldWritable
		r.writablePath = oldWritablePath
		r.archive = oldArchive
		r.archivePath = oldArchivePath
		r.lastRotated = oldLastRotated
		r.minimumOnline = oldMinimumOnline
		r.mu.Unlock()
		_ = newWritable.Close()
		_ = r.removeOwnedGeneration(newPath)
		return false, nil, saveErr
	}
	// The old writable generation was synced before publishing the swap.
	r.archiveSynced.Store(true)
	r.mu.Unlock()

	retirement = sync.OnceValue(func() error {
		defer r.rotateMu.Unlock()
		closeErr := oldArchive.Close()
		if saveErr != nil {
			// A published manifest with uncertain directory durability must not
			// cause removal of a generation needed by the previous manifest.
			return closeErr
		}
		return errors.Join(closeErr, r.removeOwnedGeneration(oldArchivePath))
	})
	return true, retirement, saveErr
}

func (r *RotatingStore) loadState() (generationState, bool, error) {
	data, err := readGenerationStateFile(r.statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return generationState{}, false, nil
		}
		return generationState{}, false, err
	}
	var state generationState
	if err := json.Unmarshal(data, &state); err != nil {
		return generationState{}, false, fmt.Errorf("kvstore/pebble: decode generation state: %w", err)
	}
	if state.Version == legacyGenerationStateVersion {
		return generationState{}, false, fmt.Errorf(
			"%w: close the store, verify both manifest generations, then run the offline rotation-state migration for %q",
			ErrLegacyRotationState,
			r.basePath,
		)
	}
	if err := validateGenerationState(state); err != nil {
		return generationState{}, false, err
	}
	return state, true, nil
}

func readGenerationStateFile(statePath string) ([]byte, error) {
	info, err := os.Lstat(statePath)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("kvstore/pebble: generation state must not be a symlink")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("kvstore/pebble: generation state is not a regular file")
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		return nil, fmt.Errorf("kvstore/pebble: read generation state: %w", err)
	}
	return data, nil
}

func (r *RotatingStore) saveState(state generationState) (bool, error) {
	if err := validateGenerationState(state); err != nil {
		return false, err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return false, err
	}
	return r.replaceFile(r.statePath, data)
}

func (r *RotatingStore) replaceFile(path string, data []byte) (bool, error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".pebble-generations-*")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return false, err
	}
	return true, r.syncDir(dir)
}

func syncDirectory(dir string) error {
	dirFile, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer dirFile.Close()
	return dirFile.Sync()
}

func (r *RotatingStore) resolveGenerationPath(name string) (string, error) {
	if err := validateGenerationName(name); err != nil {
		return "", fmt.Errorf("kvstore/pebble: invalid generation path %q", name)
	}
	parent := filepath.Clean(filepath.Dir(r.basePath))
	resolved := filepath.Clean(filepath.Join(parent, name))
	relative, err := filepath.Rel(parent, resolved)
	if err != nil || !filepath.IsLocal(relative) || relative != name || filepath.Dir(resolved) != parent {
		return "", fmt.Errorf("kvstore/pebble: invalid generation path %q", name)
	}
	baseName := filepath.Base(r.basePath)
	if name != baseName && !strings.HasPrefix(name, "."+baseName+"-generation-") {
		return "", fmt.Errorf("kvstore/pebble: invalid generation path %q", name)
	}
	return resolved, nil
}

func (r *RotatingStore) newGenerationPath() (string, error) {
	prefix := "." + filepath.Base(r.basePath) + "-generation-"
	path, err := os.MkdirTemp(filepath.Dir(r.basePath), prefix)
	if err != nil {
		return "", fmt.Errorf("kvstore/pebble: create generation: %w", err)
	}
	if err := r.writeGenerationMarker(path, false); err != nil {
		if r.verifyOwnedGeneration(path) == nil {
			_ = r.removeOwnedGeneration(path)
		} else {
			_ = os.Remove(path)
		}
		return "", err
	}
	return path, nil
}

func (r *RotatingStore) cleanupOrphans() error {
	parent := filepath.Dir(r.basePath)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	base := filepath.Base(r.basePath)
	for _, entry := range entries {
		retiredBase := entry.Name() == base && entry.IsDir()
		if !retiredBase && !strings.HasPrefix(entry.Name(), "."+base+"-generation-") {
			continue
		}
		path := filepath.Join(parent, entry.Name())
		if path == r.writablePath || path == r.archivePath {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("kvstore/pebble: orphan generation %s must not be a symlink", path)
		}
		err := r.removeOwnedGeneration(path)
		if errors.Is(err, errGenerationNotOwned) {
			if r.options.Logger != nil {
				r.options.Logger.Infof("leaving unused storage directory %s: it has no ownership marker of this store", path)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("kvstore/pebble: remove orphan generation %s: %w", path, err)
		}
	}
	return nil
}

func (r *RotatingStore) prepareInitialGeneration() (string, error) {
	info, err := os.Lstat(r.basePath)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("kvstore/pebble: inspect initial generation: %w", err)
		}
		if err := os.Mkdir(r.basePath, 0o755); err != nil {
			return "", fmt.Errorf("kvstore/pebble: create initial generation: %w", err)
		}
	} else {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("kvstore/pebble: initial generation must not be a symlink")
		}
		if !info.IsDir() {
			return "", errors.New("kvstore/pebble: initial generation is not a directory")
		}
	}

	marker, found, err := readGenerationMarker(r.basePath)
	if err != nil {
		return "", err
	}
	if marker.Pending {
		return marker.OwnerID, nil
	}
	if found {
		return "", errors.New("kvstore/pebble: generation state is missing but the base generation has an ownership marker")
	}
	ownerID, err := newOwnerID()
	if err != nil {
		return "", err
	}
	r.ownerID = ownerID
	r.unpublishedBaseMarker = true
	if err := r.writeGenerationMarker(r.basePath, true); err != nil {
		return "", errors.Join(err, r.rollbackBaseMarker())
	}
	return ownerID, nil
}

func (r *RotatingStore) settleBaseMarker() error {
	if r.writablePath != r.basePath {
		return nil
	}
	marker, _, err := readGenerationMarker(r.basePath)
	if err != nil || !marker.Pending {
		return err
	}
	marker.Pending = false
	data, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	if _, err := r.replaceFile(filepath.Join(r.basePath, generationMarkerName), data); err != nil {
		return fmt.Errorf("kvstore/pebble: settle initial generation marker: %w", err)
	}
	return nil
}

func (r *RotatingStore) rollbackBaseMarker() error {
	if !r.unpublishedBaseMarker {
		return nil
	}
	marker, found, err := readGenerationMarker(r.basePath)
	if err != nil {
		if os.IsNotExist(err) {
			if err := syncDirectory(filepath.Dir(r.basePath)); err != nil {
				return fmt.Errorf("kvstore/pebble: sync initial generation marker rollback: %w", err)
			}
			r.unpublishedBaseMarker = false
			return nil
		}
		return fmt.Errorf("kvstore/pebble: inspect initial generation marker rollback: %w", err)
	}
	if !found {
		return r.syncBaseMarkerRemoval()
	}
	if marker.OwnerID != r.ownerID {
		return errGenerationNotOwned
	}
	if err := os.Remove(filepath.Join(r.basePath, generationMarkerName)); err != nil {
		if os.IsNotExist(err) {
			return r.syncBaseMarkerRemoval()
		}
		return fmt.Errorf("kvstore/pebble: remove initial generation marker: %w", err)
	}
	return r.syncBaseMarkerRemoval()
}

func (r *RotatingStore) syncBaseMarkerRemoval() error {
	if err := errors.Join(
		syncDirectory(r.basePath),
		syncDirectory(filepath.Dir(r.basePath)),
	); err != nil {
		return fmt.Errorf("kvstore/pebble: sync initial generation marker rollback: %w", err)
	}
	r.unpublishedBaseMarker = false
	return nil
}

func (r *RotatingStore) writeGenerationMarker(path string, pending bool) error {
	if err := validateOwnerID(r.ownerID); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("kvstore/pebble: inspect generation directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("kvstore/pebble: generation path must be a real directory")
	}
	data, err := json.Marshal(generationMarker{
		Version: generationMarkerVersion,
		OwnerID: r.ownerID,
		Pending: pending,
	})
	if err != nil {
		return err
	}
	markerPath := filepath.Join(path, generationMarkerName)
	file, err := os.OpenFile(markerPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("kvstore/pebble: create generation marker: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(markerPath)
		return fmt.Errorf("kvstore/pebble: write generation marker: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(markerPath)
		return fmt.Errorf("kvstore/pebble: sync generation marker: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(markerPath)
		return fmt.Errorf("kvstore/pebble: close generation marker: %w", err)
	}
	if err := syncDirectory(path); err != nil {
		return fmt.Errorf("kvstore/pebble: sync generation directory: %w", err)
	}
	if err := syncDirectory(filepath.Dir(path)); err != nil {
		return fmt.Errorf("kvstore/pebble: sync generation parent: %w", err)
	}
	return nil
}

func readGenerationMarker(path string) (generationMarker, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return generationMarker{}, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return generationMarker{}, false, errors.New("kvstore/pebble: generation path must not be a symlink")
	}
	if !info.IsDir() {
		return generationMarker{}, false, errors.New("kvstore/pebble: generation path is not a directory")
	}
	markerPath := filepath.Join(path, generationMarkerName)
	markerInfo, err := os.Lstat(markerPath)
	if err != nil {
		if os.IsNotExist(err) {
			return generationMarker{}, false, nil
		}
		return generationMarker{}, false, fmt.Errorf("kvstore/pebble: inspect generation marker: %w", err)
	}
	if markerInfo.Mode()&os.ModeSymlink != 0 || !markerInfo.Mode().IsRegular() {
		return generationMarker{}, false, errors.New("kvstore/pebble: generation marker must be a regular file")
	}
	data, err := os.ReadFile(markerPath)
	if err != nil {
		return generationMarker{}, false, fmt.Errorf("kvstore/pebble: read generation marker: %w", err)
	}
	var marker generationMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		return generationMarker{}, false, fmt.Errorf("kvstore/pebble: decode generation marker: %w", err)
	}
	if marker.Version != generationMarkerVersion {
		return generationMarker{}, false, fmt.Errorf(
			"kvstore/pebble: unsupported generation marker version %d",
			marker.Version,
		)
	}
	if err := validateOwnerID(marker.OwnerID); err != nil {
		return generationMarker{}, false, err
	}
	return marker, true, nil
}

func (r *RotatingStore) verifyOwnedGeneration(path string) error {
	marker, found, err := readGenerationMarker(path)
	if err != nil {
		return err
	}
	if !found || marker.OwnerID != r.ownerID {
		return errGenerationNotOwned
	}
	return nil
}

func (r *RotatingStore) removeOwnedGeneration(path string) error {
	resolved, err := r.resolveGenerationPath(filepath.Base(path))
	if err != nil || resolved != filepath.Clean(path) {
		return errGenerationNotOwned
	}
	if err := r.verifyOwnedGeneration(path); err != nil {
		return errors.Join(errGenerationNotOwned, err)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	// The marker goes last so that an interrupted removal can be resumed.
	for _, entry := range entries {
		if entry.Name() == generationMarkerName {
			continue
		}
		if err := os.RemoveAll(filepath.Join(path, entry.Name())); err != nil {
			return err
		}
	}
	return os.RemoveAll(path)
}

type rotatingBatch struct {
	store  *RotatingStore
	ops    []batchOp
	size   int
	closed bool
}

type batchOp struct {
	key    []byte
	value  []byte
	delete bool
}

func (b *rotatingBatch) Put(key []byte, value []byte) error {
	if b.closed {
		return kvstore.ErrClosed
	}
	b.ops = append(b.ops, batchOp{
		key:   append([]byte(nil), key...),
		value: append([]byte(nil), value...),
	})
	b.size += len(value)
	return nil
}

func (b *rotatingBatch) Delete(key []byte) error {
	if b.closed {
		return kvstore.ErrClosed
	}
	b.ops = append(b.ops, batchOp{
		key:    append([]byte(nil), key...),
		delete: true,
	})
	return nil
}

func (b *rotatingBatch) ValueSize() int { return b.size }

func (b *rotatingBatch) Write() (resultErr error) {
	if b.closed {
		return kvstore.ErrClosed
	}
	keys := make([][]byte, len(b.ops))
	for index := range b.ops {
		keys[index] = b.ops[index].key
	}
	b.store.mu.RLock()
	defer b.store.mu.RUnlock()
	if b.store.closed {
		return kvstore.ErrClosed
	}
	hasDeletes := false
	for _, op := range b.ops {
		if op.delete {
			hasDeletes = true
			break
		}
	}
	if hasDeletes {
		b.store.archiveMu.Lock()
		defer b.store.archiveMu.Unlock()
	}
	lockedMutations := b.store.lockMutations(keys)
	defer b.store.unlockMutations(&lockedMutations)
	writableBatch, err := b.store.writable.NewBatch()
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, writableBatch.Close())
	}()
	for _, op := range b.ops {
		if op.delete {
			if err := writableBatch.Delete(op.key); err != nil {
				return err
			}
			continue
		}
		if err := writableBatch.Put(op.key, op.value); err != nil {
			return err
		}
	}
	// Invalidate before either generation can change, including partial failures.
	b.store.advanceMutationVersions(&lockedMutations)
	if hasDeletes {
		archiveBatch, err := b.store.archive.NewBatch()
		if err != nil {
			return err
		}
		for _, op := range b.ops {
			if !op.delete {
				continue
			}
			if err := archiveBatch.Delete(op.key); err != nil {
				return errors.Join(err, archiveBatch.Close())
			}
		}
		b.store.archiveSynced.Store(false)
		if err := archiveBatch.Write(); err != nil {
			return errors.Join(err, archiveBatch.Close())
		}
		if err := archiveBatch.Close(); err != nil {
			return err
		}
	}
	if err := writableBatch.Write(); err != nil {
		return err
	}
	return nil
}

func (b *rotatingBatch) Reset() {
	if b.closed {
		return
	}
	b.ops = nil
	b.size = 0
}

func (b *rotatingBatch) Close() error {
	if b.closed {
		return nil
	}
	b.ops = nil
	b.size = 0
	b.closed = true
	return nil
}

type rotatingIterator struct {
	store         *RotatingStore
	writable      kvstore.Iterator
	archive       kvstore.Iterator
	writableKey   []byte
	archiveKey    []byte
	writableValid bool
	archiveValid  bool
	started       bool
	key           []byte
	value         []byte
	released      bool
}

func (i *rotatingIterator) Next() bool {
	if i.released {
		return false
	}
	if !i.started {
		i.started = true
		i.advanceWritable()
		i.advanceArchive()
	}

	if !i.writableValid && !i.archiveValid {
		return false
	}
	if !i.archiveValid || i.writableValid && bytes.Compare(i.writableKey, i.archiveKey) <= 0 {
		i.key = i.writableKey
		i.value = i.writable.Value()
		duplicate := i.archiveValid && bytes.Equal(i.writableKey, i.archiveKey)
		i.advanceWritable()
		if duplicate {
			i.advanceArchive()
		}
		return true
	}

	i.key = i.archiveKey
	i.value = i.archive.Value()
	i.advanceArchive()
	return true
}

func (i *rotatingIterator) advanceWritable() {
	i.writableValid = i.writable.Next()
	if i.writableValid {
		i.writableKey = i.writable.Key()
	} else {
		i.writableKey = nil
	}
}

func (i *rotatingIterator) advanceArchive() {
	i.archiveValid = i.archive.Next()
	if i.archiveValid {
		i.archiveKey = i.archive.Key()
	} else {
		i.archiveKey = nil
	}
}

func (i *rotatingIterator) Key() []byte   { return append([]byte(nil), i.key...) }
func (i *rotatingIterator) Value() []byte { return append([]byte(nil), i.value...) }

func (i *rotatingIterator) Error() error {
	if i.released {
		return nil
	}
	return errors.Join(i.writable.Error(), i.archive.Error())
}

func (i *rotatingIterator) Close() error {
	if i.released {
		return nil
	}
	i.released = true
	err := errors.Join(i.writable.Close(), i.archive.Close())
	i.store.mu.RUnlock()
	return err
}

var _ kvstore.RotatingStore = (*RotatingStore)(nil)
var _ kvstore.BatchReadingStore = (*RotatingStore)(nil)
