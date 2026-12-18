package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/candelahq/candela/pkg/catalog"
)

// syncCatalogSeedFile synchronizes a declarative YAML/JSON catalog seed file
// into a writable ModelCatalogStore whenever the file's SHA-256 hash changes.
//
// When prevHash is non-empty and matches the current file SHA-256, it returns
// (prevHash, 0, nil) without writing to the store so runtime edits are preserved
// until the mounted GitOps file actually changes.
//
// Entries are sorted deterministically by (Provider, ModelID) before upserting
// to prevent PostgreSQL row-lock deadlocks when multiple replicas boot or
// refresh simultaneously.
func syncCatalogSeedFile(
	ctx context.Context,
	store catalog.ModelCatalogStore,
	path string,
	prevHash string,
) (newHash string, seeded int, err error) {
	if store == nil {
		return "", 0, errors.New("catalog store is nil")
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return "", 0, fmt.Errorf("reading catalog seed file: %w", err)
	}

	sum := sha256.Sum256(raw)
	newHash = hex.EncodeToString(sum[:])
	if prevHash != "" && newHash == prevHash {
		return prevHash, 0, nil
	}

	entries, err := catalog.LoadFile(path)
	if err != nil {
		return newHash, 0, err
	}

	slices.SortFunc(entries, func(a, b catalog.Entry) int {
		if c := cmp.Compare(a.Provider, b.Provider); c != 0 {
			return c
		}
		return cmp.Compare(a.ModelID, b.ModelID)
	})

	var errs []error
	for _, e := range entries {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		if err := store.Update(ctx, e); err != nil {
			errs = append(errs, fmt.Errorf("updating %s/%s: %w", e.Provider, e.ModelID, err))
			continue
		}
		seeded++
	}

	return newHash, seeded, errors.Join(errs...)
}
