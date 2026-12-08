package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/internal/cache/internal/trace"
	"github.com/klauspost/compress/zip"
	"github.com/wolfeidau/quickzip"
	"go.opentelemetry.io/otel/attribute"
)

func ListArchive(ctx context.Context, zipFile *os.File, zipFileLen int64) ([]string, error) {
	_, span := trace.Start(ctx, "ListArchive")
	defer span.End()

	reader, err := zip.NewReader(zipFile, zipFileLen)
	if err != nil {
		return nil, fmt.Errorf("failed to open zip reader: %w", err)
	}

	entries := make([]string, 0, len(reader.File))
	for _, f := range reader.File {
		entries = append(entries, f.Name)
	}

	span.SetAttributes(
		attribute.Int("entryCount", len(entries)),
	)

	return entries, nil
}

// ExtractFiles extracts a cache archive to the given target paths, with
// relative paths resolved against dir.
func ExtractFiles(ctx context.Context, zipFile *os.File, zipFileLen int64, paths []string, dir string) (*ArchiveInfo, error) {
	return ExtractFilesTo(ctx, zipFile, zipFileLen, paths, nil, dir)
}

// ExtractFilesTo extracts a cache archive, writing the contents of paths[i] to
// dests[i] instead of the target itself. A nil dests extracts in place.
// Relative paths are resolved against dir.
func ExtractFilesTo(ctx context.Context, zipFile *os.File, zipFileLen int64, paths, dests []string, dir string) (*ArchiveInfo, error) {
	_, span := trace.Start(ctx, "ExtractFiles")
	defer span.End()

	start := time.Now()

	reader, err := zip.NewReader(zipFile, zipFileLen)
	if err != nil {
		return nil, fmt.Errorf("failed to open zip reader: %w", err)
	}

	manifest, err := readManifest(reader)
	if err != nil {
		return nil, err
	}

	// Normalise the configured target paths so archive destinations can be
	// matched against them regardless of spelling ("~/cache" vs "$HOME/cache").
	configPaths := make([]string, len(paths))
	// Only expand templates from the local config, never arbitrary variables
	// named by an archive or a namespace the caller didn't request.
	templates := make(map[string]string)
	for i, p := range paths {
		resolved, err := ResolveConfigPath(p, dir)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve config path %q: %w", p, err)
		}
		configPaths[i] = resolved
		if anchor := templateAnchor(p); anchor != "" {
			base, err := ResolveConfigPath(anchor, dir)
			if err != nil {
				return nil, err
			}
			templates[anchor] = base
		}
	}

	// Entries that are not restored (the manifest, and namespaces absent from
	// local config) are routed to a throwaway directory that is removed when we
	// return, since quickzip's path mapper cannot skip an entry outright.
	discardDir, err := os.MkdirTemp("", "cache-extract-discard-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create discard directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(discardDir) }()

	discard := func(name string) string {
		return discardName(discardDir, name)
	}

	extract, err := quickzip.NewExtractorFromReader(zipFile, zipFileLen)
	if err != nil {
		return nil, fmt.Errorf("failed to create extractor: %w", err)
	}

	foundPaths := make(map[string]bool)

	err = extract.ExtractWithPathMapper(ctx, func(file *zip.File) (string, error) {
		if file.Name == ManifestPath {
			return discard(file.Name), nil
		}

		namespace, rest, _ := strings.Cut(file.Name, "/")
		anchor, ok := manifest.Mappings[namespace]
		if !ok {
			slog.Warn("archive entry namespace not in manifest, skipping", "entry", file.Name)
			return discard(file.Name), nil
		}

		base, ok := templates[anchor]
		if !ok {
			// Only a template can name a file or directory to restore at
			// the anchor itself. Leave home and cwd untouched.
			if rest == "" || templateAnchor(anchor) != "" {
				return discard(file.Name), nil
			}
			var err error
			base, err = resolveAnchor(anchor, dir)
			if err != nil {
				return "", err
			}
		}

		dest := filepath.Clean(filepath.Join(base, filepath.FromSlash(rest)))

		// Containment: an entry must stay within its own anchor. This rejects
		// zip-slip payloads (e.g. "_0/../../etc/passwd") before they escape.
		if !isUnder(dest, base) {
			return "", fmt.Errorf("entry %q escapes its anchor %q", file.Name, base)
		}

		// Restore an entry only if it falls under a configured target; otherwise discard
		// it (as it is a namespace this job didn't ask for). Targets can't overlap here, so an
		// entry matches at most one.
		matched := -1
		for i, cfg := range configPaths {
			if isUnder(dest, cfg) {
				matched = i
				break
			}
		}
		if matched == -1 {
			return discard(file.Name), nil
		}
		foundPaths[paths[matched]] = true

		if dests != nil {
			rel, err := filepath.Rel(configPaths[matched], dest)
			if err != nil {
				return "", err
			}
			return filepath.Join(dests[matched], rel), nil
		}
		return dest, nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to extract zip file: %w", err)
	}

	for _, path := range paths {
		if !foundPaths[path] {
			slog.Warn("requested path not found in archive", "path", path)
		}
	}

	bytesExtracted, countExtracted := extract.Written()

	span.SetAttributes(
		attribute.Int64("zipFileLen", zipFileLen),
		attribute.Int64("fileExtracted", countExtracted),
		attribute.Int64("bytesExtracted", bytesExtracted),
	)

	return &ArchiveInfo{
		ArchivePath:    zipFile.Name(),
		Size:           zipFileLen,
		WrittenBytes:   bytesExtracted,
		WrittenEntries: countExtracted,
		Duration:       time.Since(start),
	}, nil
}

// discardName maps a not-restored entry (the manifest, or an unconfigured
// namespace) to an opaque, separator-free path under discardDir. Hashing keeps
// it inside discardDir even if the name contains "/", "\" or ".." segments.
func discardName(discardDir, name string) string {
	sum := sha256.Sum256([]byte(name))
	return filepath.Join(discardDir, hex.EncodeToString(sum[:]))
}

// isUnder reports whether p is root itself or a path beneath it.
func isUnder(p, root string) bool {
	if p == root {
		return true
	}
	// A root that already ends in a separator — the POSIX root "/" or a Windows
	// volume root like "C:\" — needs no extra separator. Otherwise require one
	// so "/home/user2" isn't treated as under "/home/user".
	if strings.HasSuffix(root, string(filepath.Separator)) {
		return strings.HasPrefix(p, root)
	}
	return strings.HasPrefix(p, root+string(filepath.Separator))
}
