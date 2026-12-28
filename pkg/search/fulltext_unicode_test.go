package search

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/storage"
)

// indexTexts indexes one node for each text and returns the index.
func indexTexts(t *testing.T, texts ...string) *FullTextIndex {
	t.Helper()
	gs, err := storage.NewGraphStorageWithConfig(storage.StorageConfig{DataDir: t.TempDir(), BulkImportMode: true})
	if err != nil {
		t.Fatalf("create storage: %v", err)
	}
	t.Cleanup(func() { _ = gs.Close() })
	for _, text := range texts {
		if _, err := gs.CreateNode([]string{"Doc"}, map[string]storage.Value{"text": storage.StringValue(text)}); err != nil {
			t.Fatalf("create node %q: %v", text, err)
		}
	}
	index := NewFullTextIndex(gs)
	if err := index.IndexNodes([]string{"Doc"}, []string{"text"}); err != nil {
		t.Fatalf("index nodes: %v", err)
	}
	return index
}

// foundTexts returns the sorted texts of the results.
func foundTexts(t *testing.T, results []SearchResult, err error) []string {
	t.Helper()
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	texts := make([]string, 0, len(results))
	for _, result := range results {
		text, err := result.Node.Properties["text"].AsString()
		if err != nil {
			t.Fatalf("read text: %v", err)
		}
		texts = append(texts, text)
	}
	slices.Sort(texts)
	return texts
}

// A letter outside ASCII used to split its word, so each of these words was
// indexed as its ASCII pieces: "bó", "bé" and "bí" were all the term "b".
//
// CONSUMER CONTRACT: CC32-search-words-any-script — all REST and GraphQL consumers
func TestSearch_LettersOutsideASCIIBelongToTheWord(t *testing.T) {
	index := indexTexts(t, "bó", "bé", "bí", "fear", "féar", "grian", "grían", "gréan", "Ólann an cat bainne", "молоко", "牛乳")

	tests := map[string][]string{
		"bó":     {"bó"},
		"BÓ":     {"bó"},
		"b":      {},
		"fear":   {"fear"},
		"féar":   {"féar"},
		"grian":  {"grian"},
		"grían":  {"grían"},
		"ólann":  {"Ólann an cat bainne"},
		"молоко": {"молоко"},
		"牛乳":     {"牛乳"},
	}
	for query, want := range tests {
		t.Run(query, func(t *testing.T) {
			results, err := index.Search(query)
			if got := foundTexts(t, results, err); !slices.Equal(got, want) {
				t.Errorf("Search(%q) found %q, want %q", query, got, want)
			}
		})
	}
}

// One letter can be stored as one code point or as a base letter and a
// combining mark. The two look the same, so every search must treat them as equal.
//
// CONSUMER CONTRACT: CC32-search-words-any-script — all REST and GraphQL consumers
func TestSearch_ComposedAndDecomposedLettersAreEqual(t *testing.T) {
	const composed, decomposed = "an \u1e03\u00f3 donn", "an b\u0307o\u0301 donn"
	searches := map[string]func(*FullTextIndex, string) ([]SearchResult, error){
		"Search":           (*FullTextIndex).Search,
		"SearchTopK":       func(f *FullTextIndex, q string) ([]SearchResult, error) { return f.SearchTopK(q, 5) },
		"SearchPhrase":     func(f *FullTextIndex, q string) ([]SearchResult, error) { return f.SearchPhrase("an " + q + " donn") },
		"SearchBoolean":    func(f *FullTextIndex, q string) ([]SearchResult, error) { return f.SearchBoolean("donn AND " + q) },
		"SearchFuzzy":      func(f *FullTextIndex, q string) ([]SearchResult, error) { return f.SearchFuzzy(q, 0) },
		"SearchInProperty": func(f *FullTextIndex, q string) ([]SearchResult, error) { return f.SearchInProperty("text", q) },
	}
	want := []string{composed, decomposed}
	slices.Sort(want)
	index := indexTexts(t, composed, decomposed, "an bo donn")

	for name, search := range searches {
		for _, query := range []string{"\u1e03\u00f3", "b\u0307o\u0301"} {
			t.Run(name+"/"+query, func(t *testing.T) {
				results, err := search(index, query)
				if got := foundTexts(t, results, err); !slices.Equal(got, want) {
					t.Errorf("%s(%+q) found %+q, want %+q", name, query, got, want)
				}
			})
		}
	}
}

// Some letters do not survive a change to upper case and back: "ſ" returns as
// "s", "ς" as "σ" and "ı" as "i". A boolean search must keep the terms as they
// are, and it must still take its operators in any case.
func TestSearchBoolean_KeepsTheLettersOfTheTerms(t *testing.T) {
	for _, word := range []string{"ſean", "λόγος", "kapı"} {
		index := indexTexts(t, word+" donn", "bán")
		tests := map[string][]string{
			word:                {word + " donn"},
			word + " AND donn":  {word + " donn"},
			"donn and " + word:  {word + " donn"},
			"bán Or " + word:    {"bán", word + " donn"},
			"donn NOT " + word:  {},
			"bán not " + word:   {"bán"},
			"donn AND " + "bán": {},
		}
		for query, want := range tests {
			t.Run(query, func(t *testing.T) {
				slices.Sort(want)
				results, err := index.SearchBoolean(query)
				if got := foundTexts(t, results, err); !slices.Equal(got, want) {
					t.Errorf("SearchBoolean(%q) found %q, want %q", query, got, want)
				}
			})
		}
	}
}

// "İ" is the one letter whose lower case depends on its form: composed it
// gives "i", and decomposed it gives "i" with a dot above.
func TestTokenize_LowerCaseDoesNotDependOnTheForm(t *testing.T) {
	composed, decomposed := tokenize("\u0130zmir"), tokenize("I\u0307zmir")
	if !slices.Equal(composed, decomposed) {
		t.Errorf("composed gives %+q, decomposed gives %+q", composed, decomposed)
	}
}

// The distance counts letters. In UTF-8 "ó" has two bytes, so a count of bytes
// makes "bó" and "bo" two edits apart.
func TestSearchFuzzy_CountsLettersNotBytes(t *testing.T) {
	index := indexTexts(t, "bó", "bo", "bróga")
	results, err := index.SearchFuzzy("bo", 1)
	if got, want := foundTexts(t, results, err), []string{"bo", "bó"}; !slices.Equal(got, want) {
		t.Errorf("SearchFuzzy(bo, 1) found %q, want %q", got, want)
	}
}

func TestTokenize_LettersMarksAndSymbols(t *testing.T) {
	tests := []struct {
		name, text string
		want       []string
	}{
		{"accents", "Tá bó bhán ann", []string{"tá", "bó", "bhán", "ann"}},
		{"a mark with no composed form stays with its letter", "q\u0307y z", []string{"q\u0307y", "z"}},
		{"vowel signs are marks", "हिन्दी", []string{"हिन्दी"}},
		{"punctuation splits", "d'ól; bó-fir", []string{"d", "ól", "bó", "fir"}},
		// U+2764 U+FE0F: the second code point is a mark, but no letter carries it.
		{"a mark on a symbol is not a word", "bó \u2764\ufe0f bán", []string{"bó", "bán"}},
		{"no letters", "\u2764\ufe0f — …", []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tokenize(tt.text); !slices.Equal(got, tt.want) {
				t.Errorf("tokenize(%+q) = %+q, want %+q", tt.text, got, tt.want)
			}
		})
	}
}

// ASCII text must give the same terms as before the change, or existing
// users would see different results.
func TestTokenize_ASCIIIsUnchanged(t *testing.T) {
	before := func(text string) []string {
		return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
			return (r < 'a' || r > 'z') && (r < '0' || r > '9')
		})
	}
	for first := range rune(128) {
		for second := range rune(128) {
			text := "Ab" + string(first) + string(second) + "9z"
			if got, want := tokenize(text), before(text); !reflect.DeepEqual(got, want) {
				t.Fatalf("tokenize(%q) = %q, want %q", text, got, want)
			}
		}
	}
}
