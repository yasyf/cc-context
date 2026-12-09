//go:build windows

package index

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/yasyf/cc-context/internal/cache"
)

func mapRetainedOwnedAnswers(ctx context.Context, path, identity, generation string, documents, dims int) (*OwnedAnswerIndex, bool, error) {
	return mapOwnedAnswers(ctx, path, identity, generation, documents, dims)
}

func publishRetainedOwnedAnswers(ctx context.Context, path, latestPath, identity, binding, generation string, documents, dims int, data []byte) (*OwnedAnswerIndex, bool, error) {
	var idx *OwnedAnswerIndex
	var found bool
	dir := filepath.Dir(path)
	err := cache.WithLock(ctx, dir, "publication", func() error {
		history, err := ownedAnswerHistory(dir)
		if err != nil {
			return err
		}
		retained := []string{generation}
		for _, previous := range history {
			if previous != generation {
				retained = append(retained, previous)
				break
			}
		}
		if err := cache.Store(path, data, 0o600); err != nil {
			return err
		}
		idx, found, err = mapOwnedAnswers(ctx, path, identity, generation, documents, dims)
		if err != nil || !found {
			return err
		}
		manifest, _ := json.Marshal(retained)
		if err := cache.Store(filepath.Join(dir, "generations.json"), manifest, 0o600); err != nil {
			closeErr := idx.Close()
			idx = nil
			found = false
			return errors.Join(err, closeErr)
		}
		if err := storeOwnedAnswerLatest(latestPath, binding, generation); err != nil {
			closeErr := idx.Close()
			idx = nil
			found = false
			return errors.Join(err, closeErr)
		}
		idx.Binding = binding
		return nil
	})
	return idx, found, err
}
