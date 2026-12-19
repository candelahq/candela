package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/candelahq/candela/pkg/catalog"
)

// syncCatalogSeedFile synchronizes a declarative YAML/JSON catalog seed file
// into a writable ModelCatalogStore whenever the file's SHA-256 hash changes.
//
// When prevHash is non-empty and matches the current file SHA-256, it returns
// (prevHash, 0, nil) without writing to the store so runtime edits are preserved
// until the mounted GitOps file actually changes.
//
// The raw byte snapshot read from disk is both hashed and parsed in memory to
// eliminate any TOCTOU window between hashing and unmarshaling. When a seed
// entry omits allowed_tenants or required_access, any existing values on that
// model in the store are preserved; explicitly setting those fields (including
// an empty list []) applies the declared slice.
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

	parsed, err := catalog.ParseBytesWithMeta(raw, filepath.Ext(path))
	if err != nil {
		return newHash, 0, err
	}

	existing, err := store.List(ctx, true)
	if err != nil {
		return newHash, 0, fmt.Errorf("listing existing catalog entries: %w", err)
	}
	existingByKey := make(map[string]catalog.Entry, len(existing))
	for _, ex := range existing {
		existingByKey[ex.Provider+"/"+ex.ModelID] = ex
	}

	for i := range parsed {
		if ex, ok := existingByKey[parsed[i].Entry.Provider+"/"+parsed[i].Entry.ModelID]; ok {
			if !parsed[i].HasAllowedTenants {
				parsed[i].Entry.AllowedTenants = slices.Clone(ex.AllowedTenants)
			}
			if !parsed[i].HasRequiredAccess {
				parsed[i].Entry.RequiredAccess = slices.Clone(ex.RequiredAccess)
			}
		}
	}

	slices.SortFunc(parsed, func(a, b catalog.ParsedEntry) int {
		if c := cmp.Compare(a.Entry.Provider, b.Entry.Provider); c != 0 {
			return c
		}
		return cmp.Compare(a.Entry.ModelID, b.Entry.ModelID)
	})

	var errs []error
	for _, pe := range parsed {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		e := pe.Entry
		if err := store.Update(ctx, e); err != nil {
			errs = append(errs, fmt.Errorf("updating %s/%s: %w", e.Provider, e.ModelID, err))
			continue
		}
		seeded++
	}

	return newHash, seeded, errors.Join(errs...)
}

// nextSeedHash computes the updated lastSeedHash after a syncCatalogSeedFile
// attempt. On success (err == nil), it records newHash. On partial failure
// (err != nil && seeded > 0), it invalidates prevHash ("") so a subsequent
// rollback to the previous file content is guaranteed to re-apply rather than
// matching a stale hash. When no writes occurred (err != nil && seeded == 0),
// prevHash is preserved.
func nextSeedHash(prevHash, newHash string, seeded int, err error) string {
	if err == nil {
		return newHash
	}
	if seeded > 0 {
		return ""
	}
	return prevHash
}

// reconcileAndRefreshCatalog performs a single periodic catalog tick:
//  1. Reconciles seedFile (if configured on a writable store) under its own
//     30-second timeout so writes cannot starve the subsequent read.
//  2. Lists enabled catalog entries under an independent 15-second timeout and
//     invokes onEntries when the read succeeds.
func reconcileAndRefreshCatalog(
	parentCtx context.Context,
	catalogStore catalog.ModelCatalogStore,
	seedFile string,
	lastSeedHash string,
	onEntries func([]catalog.Entry),
) string {
	if catalogStore.Writable() && seedFile != "" {
		seedCtx, seedCancel := context.WithTimeout(parentCtx, 30*time.Second)
		h, n, err := syncCatalogSeedFile(seedCtx, catalogStore, seedFile, lastSeedHash)
		seedCancel()
		lastSeedHash = nextSeedHash(lastSeedHash, h, n, err)
		if err != nil {
			slog.Error("failed to re-seed catalog from file", "path", seedFile, "seeded", n, "error", err)
		} else if n > 0 {
			slog.Info("catalog re-seeded from updated file", "path", seedFile, "entries", n)
		}
	}

	listCtx, listCancel := context.WithTimeout(parentCtx, 15*time.Second)
	entries, err := catalogStore.List(listCtx, false)
	listCancel()
	if err != nil {
		slog.Warn("catalog refresh failed", "error", err)
		return lastSeedHash
	}
	if onEntries != nil {
		onEntries(entries)
	}
	return lastSeedHash
}
