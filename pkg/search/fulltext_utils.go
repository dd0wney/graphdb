package search

import (
	"math"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// scoreResults calculates TF-IDF scores, sorts by score descending, then
// hydrates the (up to `limit`) top results via GetNode. Passing limit <= 0
// hydrates every candidate (legacy behavior).
//
// The split matters because hydration is the expensive part: scoring uses
// only in-memory posting data, but GetNode is an LSM read. Sorting scores
// before hydration lets a caller with a small K avoid storage round-trips
// for candidates that could not make the top-K.
func (fti *FullTextIndex) scoreResults(nodeIDs map[uint64]bool, queryTokens []string, limit int) []SearchResult {
	type scored struct {
		id    uint64
		score float64
	}
	cands := make([]scored, 0, len(nodeIDs))
	for nodeID := range nodeIDs {
		cands = append(cands, scored{nodeID, fti.calculateScore(nodeID, queryTokens)})
	}
	// Sort by score desc, then NodeID asc as tie-breaker. The tie-breaker
	// makes top-K a deterministic prefix of top-(K+N), which matters for
	// paginated search where callers expect offset/limit slices to be
	// stable across successive calls with different K.
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].id < cands[j].id
	})

	if limit > 0 && limit < len(cands) {
		cands = cands[:limit]
	}

	results := make([]SearchResult, 0, len(cands))
	for _, c := range cands {
		node, err := fti.gs.GetNode(c.id)
		if err != nil {
			continue
		}
		results = append(results, SearchResult{
			NodeID: c.id,
			Score:  c.score,
			Node:   node,
		})
	}
	return results
}

// calculateScore calculates TF-IDF score for a document
func (fti *FullTextIndex) calculateScore(nodeID uint64, queryTokens []string) float64 {
	score := 0.0

	for _, token := range queryTokens {
		term := normalize(token)
		if term == "" {
			continue
		}

		// Term frequency in document (defensive: check nested map existence)
		tf := 0.0
		if termMap, termExists := fti.index[term]; termExists {
			if positions, nodeExists := termMap[nodeID]; nodeExists {
				tf = float64(len(positions))
			}
		}

		// Inverse document frequency
		df := float64(fti.docFreq[term])
		idf := 1.0 // Default IDF of 1.0
		if df > 0 && fti.totalDocs > 0 {
			// Add 1 to avoid log(1) = 0 for terms in all documents
			idf = math.Log(float64(fti.totalDocs+1) / (df + 1))
		}

		// Even if IDF is low, TF still contributes to score
		score += tf * (1.0 + idf)
	}

	return score
}

// tokenize splits text into words, in the form that the index stores.
//
// A combining mark belongs to the letter before it: not every letter with a
// mark has a composed form, and in some scripts the vowels are marks. A mark
// that follows no letter, such as the variation selector of an emoji, is not a
// word.
func tokenize(text string) []string {
	words := strings.FieldsFunc(foldText(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
	})
	tokens := words[:0]
	for _, word := range words {
		if word = strings.TrimLeftFunc(word, unicode.IsMark); word != "" {
			tokens = append(tokens, word)
		}
	}
	return tokens
}

// normalize normalizes a term for indexing
func normalize(term string) string {
	return strings.TrimSpace(foldText(term))
}

// foldText returns text in lower case and in composed form (NFC). One letter
// can arrive as one code point or as a base letter and a combining mark, and
// both must reach the same index term. The text is composed before the change
// of case too, because the lower case of "İ" depends on its form.
func foldText(text string) string {
	return norm.NFC.String(strings.ToLower(norm.NFC.String(text)))
}

// levenshteinDistance calculates the edit distance between two strings,
// counted in code points: a letter outside ASCII is one edit and not one for
// each of its bytes.
func levenshteinDistance(text1, text2 string) int {
	s1, s2 := []rune(text1), []rune(text2)
	if len(s1) == 0 {
		return len(s2)
	}
	if len(s2) == 0 {
		return len(s1)
	}

	// Create matrix
	matrix := make([][]int, len(s1)+1)
	for i := range matrix {
		matrix[i] = make([]int, len(s2)+1)
	}

	// Initialize first row and column
	for i := 0; i <= len(s1); i++ {
		matrix[i][0] = i
	}
	for j := 0; j <= len(s2); j++ {
		matrix[0][j] = j
	}

	// Fill matrix
	for i := 1; i <= len(s1); i++ {
		for j := 1; j <= len(s2); j++ {
			cost := 1
			if s1[i-1] == s2[j-1] {
				cost = 0
			}

			matrix[i][j] = minInt(
				matrix[i-1][j]+1,      // deletion
				matrix[i][j-1]+1,      // insertion
				matrix[i-1][j-1]+cost, // substitution
			)
		}
	}

	return matrix[len(s1)][len(s2)]
}

func minInt(a, b, c int) int {
	if a < b {
		if a < c {
			return a
		}
		return c
	}
	if b < c {
		return b
	}
	return c
}
