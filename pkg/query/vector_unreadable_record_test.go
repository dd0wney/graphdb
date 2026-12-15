package query

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/storage/storagetest"
	"github.com/dd0wney/graphdb/pkg/vector"
)

// A record that the vector index returns but that does not decode must fail
// the query with the error. VectorSearchStep skipped it, so the answer was one
// row short and looked complete (CC11: unreadable is not missing).
func TestVectorSearchStep_UnreadableRecordFailsTheQuery(t *testing.T) {
	dir := t.TempDir()
	cfg := storage.DefaultStorageConfig(dir)
	cfg.UseMmapSnapshot = true // the JSON path has no record to damage

	gs, err := storage.NewGraphStorageWithConfig(cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := gs.CreateVectorIndex("embedding", 3, 4, 50, vector.MetricCosine); err != nil {
		t.Fatalf("CreateVectorIndex: %v", err)
	}
	var ids []uint64
	for i, e := range [][]float32{{1, 0, 0}, {0.9, 0.1, 0}, {0.8, 0.2, 0}} {
		n, err := gs.CreateNode([]string{"C"}, map[string]storage.Value{
			"i": storage.IntValue(int64(i)), "embedding": storage.VectorValue(e),
		})
		if err != nil {
			t.Fatalf("CreateNode %d: %v", i, err)
		}
		ids = append(ids, n.ID)
	}
	if err := gs.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := storage.NewGraphStorageWithConfig(cfg)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	// The record goes bad after the open, as bit rot under a mapped snapshot
	// would: the index rebuilt at open already holds the node, and the mmap
	// snapshot decodes a record only when it is read. A record damaged before
	// the open never reaches the index, so the step would never fetch it.
	//
	// DamageNodeRecord asks for a closed store, because it truncates the file
	// and then rewrites it at the same size, and a read of the shared mapping
	// between the two would fault. No goroutine reads the mapping here: the
	// store is idle, and this test is the only caller until the write returns.
	damaged := ids[1]
	storagetest.DamageNodeRecord(t, dir, damaged)

	// Positive controls: the damage took, and the index still returns the
	// damaged node, so the step reaches the fetch that fails.
	if _, err := reopened.GetNode(damaged); !errors.Is(err, storage.ErrRecordUnreadable) {
		t.Fatalf("GetNode(%d) = %v, want ErrRecordUnreadable: the damage did not take", damaged, err)
	}
	hits, err := reopened.VectorSearch("embedding", []float32{1, 0, 0}, 10, 50)
	if err != nil {
		t.Fatalf("VectorSearch: %v", err)
	}
	if !slices.ContainsFunc(hits, func(h vector.SearchResult) bool { return h.ID == damaged }) {
		t.Fatalf("the index does not return the damaged node %d (hits %v), so this test cannot reach the fetch", damaged, hits)
	}

	ex := NewExecutor(reopened)
	wireVectorSearch(t, reopened, ex)
	q := parseCallInput(t, "MATCH (c:C) WHERE vector.similarity(c.embedding, $q) > 0.5 RETURN c.i")
	if !usesVectorStep(ex, q) {
		t.Fatal("the plan has no VectorSearchStep, so this test does not reach the step")
	}
	res, err := ex.ExecuteWithParams(q, map[string]any{"q": []float32{1, 0, 0}})
	if !errors.Is(err, storage.ErrRecordUnreadable) {
		var rows []map[string]any
		if res != nil {
			rows = res.Rows
		}
		t.Fatalf("query gave rows %v and error %v, want ErrRecordUnreadable", rows, err)
	}
}

// usesVectorStep reports whether the optimised plan of q starts the vector step.
func usesVectorStep(ex *Executor, q *Query) bool {
	for _, step := range ex.optimizer.Optimize(ex.buildExecutionPlan(q), q).Steps {
		if _, ok := step.(*VectorSearchStep); ok {
			return true
		}
	}
	return false
}

// A node that is not found when the step fetches it (deleted since the
// search, or another tenant's) is not a row and not an error. Only an
// unreadable record stops the query.
func TestVectorSearchStep_NodeNotFoundIsSkipped(t *testing.T) {
	step := &VectorSearchStep{
		variable:             "c",
		propertyName:         "embedding",
		queryVectorParamName: "q",
		searchFn: func(_, _ string, _ []float32, _, _ int) ([]VectorSearchResult, error) {
			return []VectorSearchResult{{NodeID: 1, Distance: 0}, {NodeID: 2, Distance: 0}}, nil
		},
		getNodeFn: func(_ string, id uint64) (any, error) {
			if id == 1 {
				return nil, storage.ErrNodeNotFound
			}
			return &storage.Node{ID: id, Labels: []string{"C"}}, nil
		},
		k:              100,
		ef:             50,
		distanceMetric: "cosine",
	}
	execCtx := &ExecutionContext{
		context:  context.Background(),
		tenantID: "default",
		results:  []*BindingSet{{bindings: map[string]any{"$q": []float32{1, 0, 0}}}},
	}

	if err := step.Execute(execCtx); err != nil {
		t.Fatalf("a node that is not found must be skipped, got error %v", err)
	}
	if len(execCtx.results) != 1 {
		t.Fatalf("got %d rows, want 1 (node 2 only)", len(execCtx.results))
	}
	if n := execCtx.results[0].bindings["c"].(*storage.Node); n.ID != 2 {
		t.Fatalf("got node %d, want node 2", n.ID)
	}
}
