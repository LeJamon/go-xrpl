package pebble

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/LeJamon/go-xrpl/storage/kvstore"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/stretchr/testify/require"
)

func TestRotatingStoreGetBoundedReadsWritableAndArchive(t *testing.T) {
	store, err := NewRotating(t.TempDir(), Options{BlockCacheBytes: 8 << 20, MaxOpenFiles: 200})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	key := []byte("key")
	archiveValue := []byte("archive-value")
	if err := store.Put(key, archiveValue); err != nil {
		t.Fatal(err)
	}
	committed, err := store.Rotate(11, 1)
	if err != nil || !committed {
		t.Fatalf("Rotate = (%v, %v), want committed", committed, err)
	}

	got, err := store.GetBounded(context.Background(), key, len(archiveValue))
	if err != nil || !bytes.Equal(got, archiveValue) {
		t.Fatalf("archive GetBounded = %q, %v; want %q", got, err, archiveValue)
	}
	if _, err := store.GetBounded(context.Background(), key, len(archiveValue)-1); !errors.Is(err, kvstore.ErrValueTooLarge) {
		t.Fatalf("oversized archive GetBounded error = %v, want ErrValueTooLarge", err)
	}

	writableValue := []byte("writable-value")
	if err := store.Put(key, writableValue); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetBounded(context.Background(), key, len(writableValue))
	if err != nil || !bytes.Equal(got, writableValue) {
		t.Fatalf("writable GetBounded = %q, %v; want %q", got, err, writableValue)
	}
	if _, err := store.GetBounded(context.Background(), key, len(writableValue)-1); !errors.Is(err, kvstore.ErrValueTooLarge) {
		t.Fatalf("oversized writable GetBounded error = %v, want ErrValueTooLarge", err)
	}
}

func TestRotatingStoreGetBoundedOversizedArchiveDoesNotPromoteOrCopy(t *testing.T) {
	key := []byte("k/2")
	value := bytes.Repeat([]byte{0x5a}, 1<<20)
	store, fault := newLazyValueFixture(t, value)

	// The key and lazy length are cached. Reading the value block must fail.
	fault.Arm()
	got, err := store.GetBounded(t.Context(), key, len(value)-1)
	require.ErrorIs(t, err, kvstore.ErrValueTooLarge)
	require.Nil(t, got)
	_, err = store.writable.Get(key)
	require.ErrorIs(t, err, kvstore.ErrNotFound)

	_, err = store.GetBounded(t.Context(), key, len(value))
	require.ErrorIs(t, err, errorfs.ErrInjected)
	fault.Disarm()

	got, err = store.GetBounded(t.Context(), key, len(value))
	require.NoError(t, err)
	require.Equal(t, value, got)
	_, err = store.writable.Get(key)
	require.ErrorIs(t, err, kvstore.ErrNotFound)
}

func TestRotatingStoreGetBoundedConcurrentRotation(t *testing.T) {
	store, err := NewRotating(t.TempDir(), Options{BlockCacheBytes: 8 << 20, MaxOpenFiles: 200})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	key := []byte("key")
	if err := store.Put(key, []byte("initial")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	readErrs := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 200 {
			value, err := store.GetBounded(context.Background(), key, 128)
			if err != nil && !errors.Is(err, kvstore.ErrNotFound) {
				select {
				case readErrs <- err:
				default:
				}
				return
			}
			if value != nil && len(value) == 0 {
				select {
				case readErrs <- errors.New("bounded read returned an empty non-nil value"):
				default:
				}
				return
			}
		}
	}()
	for sequence := uint32(11); sequence < 31; sequence++ {
		if err := store.Put(key, []byte("rotation-value")); err != nil {
			t.Fatal(err)
		}
		committed, err := store.Rotate(sequence, 1)
		if err != nil || !committed {
			t.Fatalf("Rotate(%d) = (%v, %v), want committed", sequence, committed, err)
		}
	}
	wg.Wait()
	select {
	case err := <-readErrs:
		t.Fatal(err)
	default:
	}
}
