package main

import "github.com/candelahq/candela/pkg/catalog"

// loadCatalogFile reads model entries from an external YAML or JSON file.
// Delegates to catalog.LoadFile so seed-catalog and candela-server share
// identical schema and validation behavior.
func loadCatalogFile(path string) ([]catalog.Entry, error) {
	return catalog.LoadFile(path)
}
