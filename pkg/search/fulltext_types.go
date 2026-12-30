package search

import (
	"strings"
	"sync"

	"github.com/dd0wney/graphdb/pkg/storage"
)

// FullTextIndex provides full-text search capabilities
type FullTextIndex struct {
	gs *storage.GraphStorage

	// Inverted index: term -> list of (nodeID, positions)
	index   map[string]map[uint64][]int
	indexMu sync.RWMutex

	// Document frequency: term -> number of documents containing it
	docFreq map[string]int

	// Node content: nodeID -> the indexed text, in parts. Each part keeps the
	// name of its property, because a masking policy goes by that name.
	nodeContent map[uint64][]textPart

	// Reverse posting: nodeID -> set of terms the node contains. Lets
	// UpdateNode / RemoveNode touch only the terms that actually matter
	// instead of scanning the entire vocabulary under WLock.
	nodeTerms map[uint64]map[string]struct{}

	// Total documents indexed
	totalDocs int

	// Configuration
	indexedLabels []string
	indexedProps  []string
}

type textPart struct {
	property string
	text     string
}

// SearchResult represents a search result with score
type SearchResult struct {
	NodeID uint64
	Score  float64
	Node   *storage.Node
}

// NewFullTextIndex creates a new full-text search index
func NewFullTextIndex(gs *storage.GraphStorage) *FullTextIndex {
	return &FullTextIndex{
		gs:          gs,
		index:       make(map[string]map[uint64][]int),
		docFreq:     make(map[string]int),
		nodeContent: make(map[uint64][]textPart),
		nodeTerms:   make(map[uint64]map[string]struct{}),
	}
}

// NodeContent returns the concatenated indexed text for the given NodeID,
// or ("", false) if the node is not currently indexed. Read-locks the
// index so callers can safely read during concurrent updates. Exposed for
// snippet generation at query time (handlers reach into the index rather
// than hitting storage for every result).
//
// The text is not masked. A response to a user needs MaskedNodeContent.
func (fti *FullTextIndex) NodeContent(id uint64) (string, bool) {
	return fti.MaskedNodeContent(id, nil)
}

// MaskedNodeContent is NodeContent with mask applied to the text of each
// property. A nil mask changes nothing.
func (fti *FullTextIndex) MaskedNodeContent(id uint64, mask func(property, text string) string) (string, bool) {
	fti.indexMu.RLock()
	defer fti.indexMu.RUnlock()
	parts, ok := fti.nodeContent[id]
	if !ok {
		return "", false
	}
	return joinParts(parts, mask), true
}

func joinParts(parts []textPart, mask func(property, text string) string) string {
	texts := make([]string, len(parts))
	for i, part := range parts {
		texts[i] = part.text
		if mask != nil {
			texts[i] = mask(part.property, part.text)
		}
	}
	return strings.Join(texts, " ")
}
