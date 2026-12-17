package cache

import (
	"bytes"
	"context"
	"fmt"
	"go/token"
	"go/types"
	"path/filepath"

	"golang.org/x/tools/gopls/internal/filecache"
	"golang.org/x/tools/internal/event"
	"golang.org/x/tools/internal/exportdata"
)

const sharedExportKind = "shared-export-v1"

func loadTypeExport(ph *packageHandle) ([]byte, func(string) string, bool) {
	if ph.shareable && sharing.enabled.Load() {
		if record, ok := filecache.GetOrFatal(sharedExportKind, ph.sharedResultKey, filecache.Bytes); ok {
			origin, data, valid := bytes.Cut(record, []byte{0})
			from := string(origin)
			if valid && len(data) != 0 && filepath.IsAbs(from) {
				to := ph.shareRoot.Path()
				return data, func(name string) string { return relocateFileName(name, from, to) }, true
			}
		}
	}
	data, ok := filecache.GetOrFatal(exportDataKind, ph.key, filecache.Bytes)
	return data, nil, ok
}

func storeTypeExport(ctx context.Context, ph *packageHandle, fset *token.FileSet, pkg *types.Package) {
	data, err := exportdata.Encode(fset, pkg, exportdata.EncodeOptions{Shallow: true})
	if err != nil {
		event.Error(ctx, fmt.Sprintf("exporting package %s", ph.mp.ID), err)
		return
	}
	kind, key := exportDataKind, ph.key
	if ph.shareable && sharing.enabled.Load() {
		kind, key = sharedExportKind, ph.sharedResultKey
		// The package handle proved the relative layout of this package and
		// the identity of its reachable inputs. Keep the original root so
		// the importer can relocate positions within it.
		root := ph.shareRoot.Path()
		record := make([]byte, 0, len(root)+1+len(data))
		record = append(record, root...)
		record = append(record, 0)
		data = append(record, data...)
	}
	if err := filecache.Set(kind, key, data); err != nil {
		event.Error(ctx, fmt.Sprintf("storing export data for %s", ph.mp.ID), err)
	}
}
