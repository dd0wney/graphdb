package wal

import (
	"errors"
	"math/rand"
	"testing"
	"time"
)

// Replay treats a record above MaxRecordSize as corruption and stops there, so
// it also drops every record after it. A writer that accepts such a record
// answers "durable" for data that the next open cannot read.

func oversized(n int) []byte {
	data := make([]byte, n)
	rand.New(rand.NewSource(1)).Read(data) // snappy must not shrink it
	return data
}

// surviving closes w and returns the payloads that a replay of it gives.
func surviving(t *testing.T, w interface {
	ReadAll() ([]*Entry, error)
	Close() error
}) []string {
	t.Helper()
	entries, err := w.ReadAll()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return payloads(entries)
}

func payloads(entries []*Entry) []string {
	got := make([]string, len(entries))
	for i, e := range entries {
		got[i] = string(e.Data)
		if len(got[i]) > 20 {
			got[i] = "big"
		}
	}
	return got
}

func assertPayloads(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("replay gave %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("replay gave %q, want %q", got, want)
		}
	}
}

func TestWAL_RefusesARecordThatReplayCannotRead(t *testing.T) {
	dir := t.TempDir()
	w, err := NewWAL(dir)
	if err != nil {
		t.Fatal(err)
	}
	appendOK := func(s string) {
		t.Helper()
		if _, err := w.Append(OpCreateNode, []byte(s)); err != nil {
			t.Fatalf("Append(%q): %v", s, err)
		}
	}
	big := oversized(MaxRecordSize + 1)
	appendOK("one")
	before := w.GetCurrentLSN()
	if _, err := w.Append(OpCreateNode, big); !errors.Is(err, ErrRecordTooLarge) {
		t.Errorf("Append: err = %v, want ErrRecordTooLarge", err)
	}
	batch := []BatchEntry{{OpCreateNode, []byte("lost")}, {OpCreateNode, big}}
	if err := w.AppendBatchAtomic(batch); !errors.Is(err, ErrRecordTooLarge) {
		t.Errorf("AppendBatchAtomic: err = %v, want ErrRecordTooLarge", err)
	}
	if got := w.GetCurrentLSN(); got != before {
		t.Errorf("a refused record moved the LSN from %d to %d", before, got)
	}
	if _, err := w.Append(OpCreateNode, big[:MaxRecordSize]); err != nil {
		t.Errorf("a record of exactly MaxRecordSize was refused: %v", err)
	}
	appendOK("two")
	assertPayloads(t, surviving(t, w), "one", "big", "two")
}

// One oversized record must not fail the other writers that share its flush.
func TestBatchedWAL_RefusesAnOversizedRecordAlone(t *testing.T) {
	w, err := NewBatchedWAL(t.TempDir(), 100, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	one := w.Enqueue(OpCreateNode, []byte("one"))
	big := w.Enqueue(OpCreateNode, oversized(MaxRecordSize+1))
	two := w.Enqueue(OpCreateNode, []byte("two"))
	w.flush()
	if err := big.Wait(); !errors.Is(err, ErrRecordTooLarge) {
		t.Errorf("oversized: err = %v, want ErrRecordTooLarge", err)
	}
	for name, p := range map[string]*Pending{"one": one, "two": two} {
		if err := p.Wait(); err != nil {
			t.Errorf("%s shared a flush with the oversized record and failed: %v", name, err)
		}
	}
	entries, err := w.wal.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	assertPayloads(t, payloads(entries), "one", "two")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCompressedWAL_RefusesARecordThatReplayCannotRead(t *testing.T) {
	w, err := NewCompressedWAL(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append(OpCreateNode, []byte("one")); err != nil {
		t.Fatal(err)
	}
	before := w.GetCurrentLSN()
	if _, err := w.Append(OpCreateNode, oversized(MaxRecordSize+1)); !errors.Is(err, ErrRecordTooLarge) {
		t.Errorf("Append: err = %v, want ErrRecordTooLarge", err)
	}
	if got := w.GetCurrentLSN(); got != before {
		t.Errorf("a refused record moved the LSN from %d to %d", before, got)
	}
	if _, err := w.Append(OpCreateNode, []byte("two")); err != nil {
		t.Fatal(err)
	}
	assertPayloads(t, surviving(t, w), "one", "two")
}
