package peermanagement

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type CachedEndpoint struct {
	Address    string    `json:"address"`
	Port       uint16    `json:"port"`
	LastSeen   time.Time `json:"last_seen"`
	Valence    int       `json:"valence"`
	FailCount  int       `json:"fail_count"`
	LastFailed time.Time `json:"last_failed,omitempty"`
}

// BootCache persists known peer addresses across restarts.
type BootCache struct {
	mu        sync.RWMutex
	saveMu    sync.Mutex // serializes Save, taken before mu
	cache     map[string]*CachedEndpoint
	filePath  string
	dirty     bool
	writeFile atomicFileWriter
}

func NewBootCache(dataDir string) *BootCache {
	var filePath string
	if dataDir != "" {
		filePath = filepath.Join(dataDir, DefaultBootCacheFile)
	}
	return &BootCache{
		cache:    make(map[string]*CachedEndpoint),
		filePath: filePath,
	}
}

func (bc *BootCache) Load() error {
	if bc == nil || bc.filePath == "" {
		return nil
	}
	bc.mu.Lock()
	defer bc.mu.Unlock()

	data, err := os.ReadFile(bc.filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	var entries []*CachedEndpoint
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	if entries == nil {
		return fmt.Errorf("cache must be a JSON array")
	}

	loaded := make(map[string]*CachedEndpoint, len(entries))
	for i, entry := range entries {
		if err := validateCachedEndpoint(entry); err != nil {
			return fmt.Errorf("boot cache entry %d: %w", i, err)
		}
		if _, exists := loaded[entry.Address]; exists {
			return fmt.Errorf("boot cache entry %d: duplicate address %q", i, entry.Address)
		}
		loaded[entry.Address] = cloneCachedEndpoint(entry)
	}
	bc.cache = loaded
	bc.pruneLocked()
	bc.dirty = false
	return nil
}

// Save writes a snapshot of the cache to disk. Once rename succeeds the file is
// current even if the directory sync reports an error.
func (bc *BootCache) Save() error {
	if bc == nil || bc.filePath == "" {
		return nil
	}
	bc.saveMu.Lock()
	defer bc.saveMu.Unlock()

	bc.mu.Lock()
	changed := bc.dirty
	bc.dirty = false
	bc.mu.Unlock()
	if !changed {
		return nil
	}

	committed, err := bc.write(bc.Endpoints(0))
	if !committed {
		bc.mu.Lock()
		bc.dirty = true
		bc.mu.Unlock()
	}
	return err
}

func (bc *BootCache) changed() bool {
	if bc == nil {
		return false
	}
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return bc.dirty
}

func (bc *BootCache) write(entries []*CachedEndpoint) (committed bool, err error) {
	for _, entry := range entries {
		if err := validateCachedEndpoint(entry); err != nil {
			return false, err
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Address < entries[j].Address })

	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return false, err
	}

	writer := bc.writeFile
	if writer == nil {
		writer = writeAtomicFile
	}
	return writer(bc.filePath, data, 0o600)
}

func (bc *BootCache) Insert(address string, port uint16) {
	if bc == nil || strings.TrimSpace(address) == "" || port == 0 {
		return
	}
	bc.mu.Lock()
	defer bc.mu.Unlock()

	if _, exists := bc.cache[address]; exists {
		return
	}
	bc.addLocked(address, port)
	bc.pruneLocked()
	bc.dirty = true
}

func (bc *BootCache) addLocked(address string, port uint16) *CachedEndpoint {
	entry := &CachedEndpoint{Address: address, Port: port, LastSeen: time.Now()}
	bc.cache[address] = entry
	return entry
}

func (bc *BootCache) entryLocked(address string) *CachedEndpoint {
	if entry, exists := bc.cache[address]; exists {
		return entry
	}
	endpoint, err := ParseEndpoint(address)
	if err != nil || endpoint.Port == 0 {
		return nil
	}
	return bc.addLocked(address, endpoint.Port)
}

func (bc *BootCache) MarkFailed(address string) {
	bc.mu.Lock()
	defer bc.mu.Unlock()

	entry := bc.entryLocked(address)
	if entry == nil {
		return
	}
	entry.FailCount++
	entry.LastFailed = time.Now()
	entry.Valence = min(entry.Valence, 0) - 1
	bc.pruneLocked()
	bc.dirty = true
}

func (bc *BootCache) MarkSuccess(address string) {
	bc.mu.Lock()
	defer bc.mu.Unlock()

	entry := bc.entryLocked(address)
	if entry == nil {
		return
	}
	entry.LastSeen = time.Now()
	entry.Valence = max(entry.Valence, 0) + 1
	entry.FailCount = 0
	bc.pruneLocked()
	bc.dirty = true
}

func (bc *BootCache) pruneLocked() {
	if len(bc.cache) <= MaxCachedEndpoints {
		return
	}
	ranked := bc.rankedLocked()
	excess := len(ranked) * bootCachePrunePercent / 100
	for _, entry := range ranked[len(ranked)-excess:] {
		delete(bc.cache, entry.Address)
	}
}

func (bc *BootCache) rankedLocked() []*CachedEndpoint {
	return slices.SortedFunc(maps.Values(bc.cache), func(a, b *CachedEndpoint) int {
		return cmp.Or(cmp.Compare(b.Valence, a.Valence), a.LastSeen.Compare(b.LastSeen))
	})
}

// Endpoints returns endpoints sorted by valence.
func (bc *BootCache) Endpoints(limit int) []*CachedEndpoint {
	if bc == nil {
		return nil
	}
	bc.mu.RLock()
	defer bc.mu.RUnlock()

	entries := bc.rankedLocked()
	if limit > 0 && limit < len(entries) {
		entries = entries[:limit]
	}
	for i, entry := range entries {
		entries[i] = cloneCachedEndpoint(entry)
	}
	return entries
}

func cloneCachedEndpoint(entry *CachedEndpoint) *CachedEndpoint {
	if entry == nil {
		return nil
	}
	copy := *entry
	return &copy
}

func validateCachedEndpoint(entry *CachedEndpoint) error {
	if entry == nil {
		return fmt.Errorf("nil endpoint")
	}
	if strings.TrimSpace(entry.Address) == "" {
		return fmt.Errorf("empty address")
	}
	if entry.Port == 0 {
		return fmt.Errorf("invalid port 0")
	}
	endpoint, err := ParseEndpoint(entry.Address)
	if err != nil {
		return fmt.Errorf("invalid address %q: %w", entry.Address, err)
	}
	if endpoint.Port != entry.Port {
		return fmt.Errorf("address port %d does not match port %d", endpoint.Port, entry.Port)
	}
	if entry.LastSeen.IsZero() {
		return fmt.Errorf("missing last_seen")
	}
	if entry.FailCount < 0 {
		return fmt.Errorf("negative fail count")
	}
	return nil
}

type atomicFileWriter func(path string, data []byte, mode os.FileMode) (committed bool, err error)

func writeAtomicFile(path string, data []byte, mode os.FileMode) (bool, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	removeTemp := true
	defer func() {
		if removeTemp {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return false, err
	}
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
	if err := os.Rename(tmpName, path); err != nil {
		return false, err
	}
	removeTemp = false
	dirFile, err := os.Open(dir)
	if err != nil {
		return true, err
	}
	syncErr := dirFile.Sync()
	closeErr := dirFile.Close()
	if syncErr != nil {
		return true, syncErr
	}
	return true, closeErr
}
