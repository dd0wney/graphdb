package api

import (
	"github.com/dd0wney/graphdb/pkg/backup"
	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/vfs"
)

// openBackupSource writes a snapshot and opens the files of the backup. The
// archive logic lives in pkg/backup so offline tooling can reuse it without
// importing the HTTP server.
//
// The open runs under a hold, because a cut of the WAL between the open of the
// snapshot and the open of the WAL would leave a gap between the two. The
// snapshot needs no hold: a newer one in its place is as good.
func openBackupSource(graph *storage.GraphStorage, dataDir string) (src *backup.Source, err error) {
	if err := graph.Snapshot(); err != nil {
		return nil, err
	}
	err = graph.HoldWALCompaction(func() (err error) {
		src, err = backup.OpenSource(vfs.Default(), dataDir)
		return err
	})
	return src, err
}
