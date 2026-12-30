package api

import (
	"github.com/dd0wney/graphdb/pkg/backup"
	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/vfs"
)

// openBackupSource flushes a snapshot and opens the files of the backup. The
// archive logic lives in pkg/backup so offline tooling can reuse it without
// importing the HTTP server.
//
// No WAL compaction can run between the two steps, so the files are of one
// moment. The snapshot is under the same hold because storage does not order it
// against a compaction: the two write one temporary file, and an older capture
// can replace the snapshot that a compaction wrote before it cut the WAL.
func openBackupSource(graph *storage.GraphStorage, dataDir string) (src *backup.Source, err error) {
	err = graph.HoldWALCompaction(func() error {
		if err := graph.Snapshot(); err != nil {
			return err
		}
		src, err = backup.OpenSource(vfs.Default(), dataDir)
		return err
	})
	return src, err
}
