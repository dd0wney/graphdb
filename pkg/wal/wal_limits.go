package wal

import (
	"errors"
	"fmt"
)

const (
	// walFilePerm and walDirPerm keep WAL files and directories
	// owner-only (security audit H-2). WAL entries contain the full
	// serialized JSON of every node and edge written since the last
	// snapshot — including all customer properties — so a world-readable
	// 0644 file exposed every tenant's data to any local OS user.
	walFilePerm = 0o600
	walDirPerm  = 0o700

	// MaxRecordSize bounds the data length of a single WAL record. The read
	// path checks it before allocation (security audit H-4). DataLen is encoded
	// as a uint32, so a corrupted or crafted record can claim up to 4 GiB;
	// allocating that before the CRC is even checked OOM-kills the server
	// on every restart (a persistent DoS). A record larger than this cap
	// is treated as corruption — replay stops at the last valid record,
	// the same recovery path as a CRC mismatch. Every append refuses such a
	// record for that reason: once written, it hides all records after it.
	MaxRecordSize = 64 << 20 // 64 MiB
)

// ErrRecordTooLarge is returned when the data length of a record exceeds
// MaxRecordSize: by an append before anything is written, and by the read path
// for the length that a record declares.
var ErrRecordTooLarge = errors.New("wal: record data length exceeds maximum")

// checkRecordSize refuses a record that the read path would refuse.
func checkRecordSize(data []byte) error {
	if len(data) > MaxRecordSize {
		return fmt.Errorf("%w: %d bytes, the limit is %d", ErrRecordTooLarge, len(data), MaxRecordSize)
	}
	return nil
}
