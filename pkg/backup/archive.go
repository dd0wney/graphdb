// Package backup builds and verifies graphdb store backup archives.
//
// An archive is a gzip+tar of a store's dataDir: the snapshot file,
// rules.json (ADR 0001's uniqueness-rules registry), keycheck.json,
// tenants.marker and tenants.json if present, plus the wal/, auth/, lsa/, and
// edgestore/ trees, with a manifest trailer recording
// per-file size + SHA-256 for integrity. The package has no dependency on the
// HTTP server (pkg/api) or storage, so offline tooling (the graphdb-admin CLI)
// can build, verify, and restore archives without opening a graph.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/dd0wney/graphdb/pkg/vfs"
)

// ManifestVersion is the schema version of the manifest envelope. Bump when
// the manifest shape changes incompatibly; verify/restore tooling refuses
// versions it does not understand.
const ManifestVersion = 1

// ManifestName is the archive member holding the manifest.
const ManifestName = "manifest.json"

// File records one archived member with the integrity data needed to detect a
// corrupt or truncated archive before it is restored over live data.
type File struct {
	Path      string `json:"path"`       // path relative to dataDir, slash-separated
	SizeBytes int64  `json:"size_bytes"` // bytes written into the archive
	Sha256    string `json:"sha256"`     // hex SHA-256 of exactly those bytes
}

// Manifest is the provenance + integrity record. It is written as the
// archive's LAST entry (a trailer) so each file's recorded hash describes
// exactly the bytes streamed into the tar — immune to a WAL segment being
// appended between enumeration and streaming on a live backup.
type Manifest struct {
	ManifestVersion int    `json:"manifest_version"`
	GraphdbVersion  string `json:"graphdb_version"`
	CreatedAtUTC    string `json:"created_at_utc"`
	SnapshotMode    string `json:"snapshot_mode"` // "json" | "mmap" | "none"
	Files           []File `json:"files"`
}

// walkFilesWithFS visits every regular file at or under root, through fsys,
// in the same order os/filepath.Walk would: entries within one directory
// sorted lexically by name, subdirectories recursed depth-first before the
// next sibling.
//
// The sort is not optional. vfs.FileSystem.ReadDir's doc comment (pkg/vfs/vfs.go)
// makes no promise about the order it returns entries in — that is an
// os.ReadDir behaviour, not an interface contract — so a driver is free to
// return them in any order, including a different one on every call. Trusting
// that order would still enumerate the same files; it would just be free to
// reorder them between two runs, and a reordering changes which file lands
// where in the archive's tar stream for the same input. A consumer that
// compares two archives, or checks a manifest, would see that as corruption.
//
// visit is called once per regular file with its slash-independent
// filepath.Join'd path (native separators; callers normalise with
// filepath.ToSlash as needed). Directories and entries whose name ends in
// ".tmp" are never passed to visit — directories are still recursed into,
// matching filepath.Walk's behaviour of visiting a *.tmp-suffixed directory's
// contents even though it wouldn't be recorded as an archived member itself.
func walkFilesWithFS(fsys vfs.FileSystem, root string, visit func(path string) error) error {
	entries, err := fsys.ReadDir(root)
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		p := filepath.Join(root, e.Name())
		if e.IsDir() {
			if err := walkFilesWithFS(fsys, p, visit); err != nil {
				return err
			}
			continue
		}
		if strings.HasSuffix(e.Name(), ".tmp") {
			continue
		}
		if err := visit(p); err != nil {
			return err
		}
	}
	return nil
}

// entriesWithFS lists the files (relative to dataDir) that constitute a
// restorable backup: the snapshot file, rules.json, keycheck.json,
// tenants.marker and tenants.json if present, plus the wal/, auth/, lsa/, and
// edgestore/ trees. Transient *.tmp files are skipped.
//
// tenants.marker is first and tenants.json is last: a restore that stops
// anywhere between them leaves a directory that refuses to start, rather than
// one that starts with no masking policy.
func entriesWithFS(fsys vfs.FileSystem, dataDir string) (files []string, snapshotMode string, err error) {
	// Asked before tenants.json: the store writes the marker after the
	// document, so a marker seen here means the document is there below.
	marked, err := presentWithFS(fsys, filepath.Join(dataDir, "tenants.marker"))
	if err != nil {
		return nil, "", err
	}
	if marked {
		files = append(files, "tenants.marker")
	}
	switch {
	case fileExistsWithFS(fsys, filepath.Join(dataDir, "snapshot.mmap")):
		files, snapshotMode = append(files, "snapshot.mmap"), "mmap"
	case fileExistsWithFS(fsys, filepath.Join(dataDir, "snapshot.json")):
		files, snapshotMode = append(files, "snapshot.json"), "json"
	default:
		snapshotMode = "none"
	}
	// rules.json (ADR 0001) is a third on-disk artefact, independent of
	// both snapshot formats and versioned on its own (CLAUDE.md's
	// "Snapshot format stability" section) — optional, exactly like the
	// snapshot file itself: a store that never registered a rule has none.
	if fileExistsWithFS(fsys, filepath.Join(dataDir, "rules.json")) {
		files = append(files, "rules.json")
	}
	// keycheck.json is the fourth artefact, written only by an encrypted
	// store. Without it a restored directory would accept any key on its
	// first open, so the backup must carry it. Optional, like rules.json.
	if fileExistsWithFS(fsys, filepath.Join(dataDir, "keycheck.json")) {
		files = append(files, "keycheck.json")
	}
	for _, dir := range []string{"wal", "auth", "lsa", "edgestore"} {
		full := filepath.Join(dataDir, dir)
		info, statErr := fsys.Stat(full)
		if statErr != nil || !info.IsDir() {
			continue
		}
		walkErr := walkFilesWithFS(fsys, full, func(p string) error {
			rel, relErr := filepath.Rel(dataDir, p)
			if relErr != nil {
				return relErr
			}
			files = append(files, filepath.ToSlash(rel))
			return nil
		})
		if walkErr != nil {
			return nil, "", walkErr
		}
	}
	document, err := presentWithFS(fsys, filepath.Join(dataDir, "tenants.json"))
	if err != nil {
		return nil, "", err
	}
	if document {
		files = append(files, "tenants.json")
	}
	return files, snapshotMode, nil
}

// presentWithFS is fileExistsWithFS for a file that must not be left out by
// mistake: an error that is not "absent" stops the backup.
func presentWithFS(fsys vfs.FileSystem, p string) (bool, error) {
	info, err := fsys.Stat(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("stat %s: %w", p, err)
	}
	return !info.IsDir(), nil
}

func fileExistsWithFS(fsys vfs.FileSystem, p string) bool {
	info, err := fsys.Stat(p)
	return err == nil && !info.IsDir()
}

// WriteArchive streams a gzip+tar archive of the store's dataDir to w, on the
// default filesystem driver. See WriteArchiveWithFS.
func WriteArchive(w io.Writer, dataDir, version string) error {
	return WriteArchiveWithFS(vfs.Default(), w, dataDir, version)
}

// WriteArchiveWithFS streams a gzip+tar archive of the store's dataDir to w,
// through fsys: each backup file with its dataDir-relative path, then a
// manifest.json trailer.
//
// The driver exists so a test can observe the read, and so a fault or crash
// simulator can reach this path at all. Before it, WriteArchive called the os
// package (and filepath.Walk) directly: no driver saw a single one of its
// operations, so a crash sweep over graphdb ran, reported, and never observed
// this function. A path outside the seam produces no signal — "the sweep
// found nothing" and "the sweep never saw it" render identically.
func WriteArchiveWithFS(fsys vfs.FileSystem, w io.Writer, dataDir, version string) (err error) {
	src, err := OpenSource(fsys, dataDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, src.Close()) }()
	return src.WriteTo(w, version)
}

// Source holds the files of one backup, open, each with the size it had when it
// was opened. A later rename over one of them does not change what Source
// reads, so a caller that stops WAL compaction only while OpenSource runs gets
// the files of one moment and can stream them after it releases that hold.
type Source struct {
	files []sourceFile
	mode  string
}

type sourceFile struct {
	rel     string
	f       vfs.File
	size    int64
	modTime time.Time
}

// OpenSource lists the backup files of dataDir and opens all of them. The
// caller must Close the Source.
func OpenSource(fsys vfs.FileSystem, dataDir string) (*Source, error) {
	files, mode, err := entriesWithFS(fsys, dataDir)
	if err != nil {
		return nil, fmt.Errorf("enumerate backup files: %w", err)
	}
	src := &Source{mode: mode, files: make([]sourceFile, 0, len(files))}
	for _, rel := range files {
		sf, err := openSourceFile(fsys, dataDir, rel)
		if err != nil {
			return nil, errors.Join(err, src.Close())
		}
		src.files = append(src.files, sf)
	}
	return src, nil
}

func openSourceFile(fsys vfs.FileSystem, dataDir, rel string) (sf sourceFile, err error) {
	full := filepath.Join(dataDir, filepath.FromSlash(rel))
	f, err := fsys.Open(full, os.O_RDONLY, 0)
	if err != nil {
		return sourceFile{}, fmt.Errorf("open %s: %w", rel, err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, f.Close())
		}
	}()
	// The size comes from the handle. A size read by path belongs to a
	// different file when a rename lands between the open and that read.
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return sourceFile{}, fmt.Errorf("size of %s: %w", rel, err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return sourceFile{}, fmt.Errorf("rewind %s: %w", rel, err)
	}
	// By path, because vfs.File has no Stat. Only the tar header's timestamp
	// comes from it, so a rename in between does no harm.
	info, err := fsys.Stat(full)
	if err != nil {
		return sourceFile{}, fmt.Errorf("stat %s: %w", rel, err)
	}
	return sourceFile{rel: rel, f: f, size: size, modTime: info.ModTime()}, nil
}

// Close closes every file of the Source.
func (s *Source) Close() error {
	var errs []error
	for _, sf := range s.files {
		if err := sf.f.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close %s: %w", sf.rel, err))
		}
	}
	return errors.Join(errs...)
}

// WriteTo streams the archive to w. It consumes the open files, so call it one
// time.
func (s *Source) WriteTo(w io.Writer, version string) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)

	// Stream each file first, hashing the exact bytes archived, then emit the
	// manifest trailer describing them.
	manifestFiles := make([]File, 0, len(s.files))
	for _, sf := range s.files {
		bf, err := writeTarFromFile(tw, sf)
		if err != nil {
			return err
		}
		manifestFiles = append(manifestFiles, bf)
	}

	man := Manifest{
		ManifestVersion: ManifestVersion,
		GraphdbVersion:  version,
		CreatedAtUTC:    time.Now().UTC().Format(time.RFC3339),
		SnapshotMode:    s.mode,
		Files:           manifestFiles,
	}
	manBytes, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return err
	}
	if err := writeTarBytes(tw, ManifestName, manBytes); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func writeTarBytes(tw *tar.Writer, name string, b []byte) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(b))}); err != nil {
		return err
	}
	_, err := tw.Write(b)
	return err
}

// writeTarFromFile copies one file into the tar, computing its SHA-256 over
// exactly the bytes archived. It copies precisely sf.size bytes so a file that
// grows after the open (an actively-appended WAL segment) can neither corrupt
// the tar (header size mismatch) nor desync the recorded hash from the
// archived content.
func writeTarFromFile(tw *tar.Writer, sf sourceFile) (File, error) {
	if err := tw.WriteHeader(&tar.Header{Name: sf.rel, Mode: 0o600, Size: sf.size, ModTime: sf.modTime}); err != nil {
		return File{}, err
	}
	h := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(tw, h), sf.f, sf.size); err != nil {
		return File{}, fmt.Errorf("archive %s: %w", sf.rel, err)
	}
	return File{Path: sf.rel, SizeBytes: sf.size, Sha256: hex.EncodeToString(h.Sum(nil))}, nil
}
