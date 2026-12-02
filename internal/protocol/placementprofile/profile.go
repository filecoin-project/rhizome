// Package placementprofile derives storage requirements without changing signed dataset metadata.
package placementprofile

import "fmt"

const Standard = "standard"

// FromDatasetMetadata interprets only keys with defined placement semantics.
func FromDatasetMetadata(keys []string) (string, error) {
	for _, key := range keys {
		if key == "withIPFSIndexing" {
			return "", fmt.Errorf("unsupported dataset placement requirement %q", key)
		}
	}
	return Standard, nil
}
