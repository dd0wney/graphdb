package query

import (
	"reflect"
	"testing"
)

func exposuresOfText(t *testing.T, text string) map[string]Exposure {
	t.Helper()
	tokens, err := NewLexer(text).Tokenize()
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	q, err := NewParser(tokens).Parse()
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	var columns []string
	if q.Return != nil {
		for _, item := range q.Return.Items {
			columns = append(columns, buildColumnName(item))
		}
	} else {
		columns = []string{"x"}
	}
	return ColumnExposures(q, columns)
}

func TestColumnExposures(t *testing.T) {
	property := func(name string, depth int) Exposure {
		return Exposure{Kind: ExposesProperty, Properties: []string{name}, ListDepth: depth}
	}
	derived := func(names ...string) Exposure { return Exposure{Kind: ExposesDerived, Properties: names} }
	anything := Exposure{}
	entity := Exposure{Kind: ExposesEntity}
	propertyMap := Exposure{Kind: ExposesPropertyMap}
	nothing := noExposure

	tests := map[string]Exposure{
		"MATCH (p) RETURN p AS x":                                                                                         entity,
		"MATCH (p) RETURN p.a AS x":                                                                                       property("a", 0),
		"MATCH (p) RETURN MIN(p.a) AS x":                                                                                  property("a", 0),
		"MATCH (p) RETURN COLLECT(p.a) AS x":                                                                              property("a", 1),
		"MATCH (p) RETURN COLLECT(p) AS x":                                                                                {Kind: ExposesEntity, ListDepth: 1},
		"MATCH (p) RETURN COUNT(p.a) AS x":                                                                                nothing,
		"MATCH (p) RETURN SUM(p.a) AS x":                                                                                  derived("a"),
		"MATCH (p) RETURN AVG(p.a) AS x":                                                                                  derived("a"),
		"MATCH (p) CALL algo.scc() YIELD x UNWIND p.a AS x":                                                               derived("a"),
		"MATCH (p) CALL algo.scc() UNWIND p.a AS x":                                                                       derived("a"),
		"RETURN 1 AS x UNION ALL MATCH (p) CALL algo.scc() UNWIND p.a AS y":                                               derived("a"),
		"MATCH (p) WITH p.a AS s CALL algo.scc()":                                                                         nothing,
		"MATCH (p) WHERE vector.similarity(p.v, $q) > 0.5 RETURN p.similarity_score AS x":                                 derived("similarity_score", "v"),
		"MATCH (p) WHERE vector.similarity(p.v, $q) > 0.5 WITH p AS d RETURN d.similarity_score AS x":                     derived("similarity_score", "v"),
		"MATCH (p) RETURN p.similarity_score AS x":                                                                        property("similarity_score", 0),
		"MATCH (p) RETURN p.b + p.a * p.b AS x":                                                                           derived("a", "b"),
		"MATCH (p) RETURN toString(p) AS x":                                                                               anything,
		"MATCH (p) RETURN toString(id(p)) AS x":                                                                           nothing,
		"MATCH (p) RETURN properties(p) AS x":                                                                             propertyMap,
		"MATCH (p) RETURN size(properties(p)) AS x":                                                                       anything,
		"MATCH (p), (q) RETURN p = q AS x":                                                                                nothing,
		"MATCH (p) RETURN p.a IS NULL AS x":                                                                               nothing,
		"MATCH (p) RETURN p.a > 3 AS x":                                                                                   derived("a"),
		"MATCH (p) RETURN CASE WHEN true THEN p.a ELSE 1 END AS x":                                                        property("a", 0),
		"MATCH (p) RETURN CASE WHEN p.b = 1 THEN p.a END AS x":                                                            derived("a", "b"),
		"MATCH (p) RETURN CASE p.b WHEN 1 THEN 'y' END AS x":                                                              derived("b"),
		"MATCH (p) RETURN CASE WHEN true THEN p ELSE null END AS x":                                                       entity,
		"MATCH (p) WITH p.a AS v RETURN v AS x":                                                                           property("a", 0),
		"MATCH (p) WITH p.a RETURN p AS x":                                                                                property("a", 0), // WITH p.a without AS binds p
		"MATCH (p) WITH p AS q RETURN q.a AS x":                                                                           property("a", 0),
		"MATCH (p) WITH properties(p) AS m RETURN m.a AS x":                                                               property("a", 0),
		"MATCH (p) WITH p.m AS m RETURN m.a AS x":                                                                         derived("a", "m"),
		"MATCH (p) WITH COLLECT(p.a) AS l UNWIND l AS v RETURN v AS x":                                                    property("a", 0),
		"MATCH (p) WITH COLLECT(p) AS l UNWIND l AS q RETURN q.a AS x":                                                    property("a", 0),
		"MATCH (p) UNWIND p.a AS v RETURN v AS x":                                                                         derived("a"),
		"MATCH (p)-[r:T*1..2]->(q) UNWIND r AS e RETURN e.a AS x":                                                         property("a", 0),
		"UNWIND $rows AS row RETURN row.a AS x":                                                                           nothing,
		"WITH 5 AS p MATCH (p) RETURN p.a AS x":                                                                           property("a", 0), // the pattern can bind p again
		"MATCH (q) WITH q.b AS p MATCH (p) RETURN toString(p) AS x":                                                       anything,
		"CALL algo.pageRank() YIELD scores RETURN toString(scores) AS x":                                                  nothing,
		"MATCH (p) RETURN 1 AS x UNION ALL MATCH (p) RETURN p.a AS y":                                                     property("a", 0),
		"MATCH (p) RETURN p.a AS x UNION MATCH (p) RETURN p.b AS y":                                                       derived("a", "b"),
		"MATCH (p) RETURN 1 AS x UNION RETURN 2 AS y UNION MATCH (p) RETURN p.a AS z":                                     property("a", 0),
		"MATCH (p) RETURN 1 AS x, 2 AS w UNION MATCH (p) RETURN 3 AS y, 4 AS y UNION MATCH (p) RETURN p.b AS z, p.a AS v": derived("a", "b"),
		"MATCH (p) SET p.a = 1 UNION ALL MATCH (p) RETURN p.a AS y":                                                       property("a", 0),
		"CALL algo.scc() YIELD s UNION ALL MATCH (p) RETURN p.a AS y":                                                     property("a", 0),
		"EXPLAIN MATCH (p) RETURN p.b AS x UNION ALL MATCH (p) RETURN p.a AS y":                                           property("a", 0),
		"EXPLAIN MATCH (p) RETURN p.b AS x":                                                                               nothing,
		"MATCH (p) CALL algo.kHop(p.a, 1)":                                                                                derived("a"),
		"MATCH (p) CALL algo.kHop(p.a, 1) RETURN found AS x":                                                              derived("a"),
		"MATCH (p) CALL algo.kHop(p.a, 1) CREATE (q)":                                                                     nothing,
		"CALL algo.eMeans(2, 'a') YIELD objective RETURN objective AS x":                                                  anything,
		"CALL other.procedure() YIELD y RETURN y AS x":                                                                    anything,
		"CALL algo.scc() YIELD s MERGE (s:T) RETURN s.a AS x":                                                             property("a", 0),
		"MATCH (p) WITH p.a AS s MATCH (q)-[s:T*1..2]->(r) RETURN s AS x":                                                 anything,
		"MATCH (p) WITH MIN(p.a) AS m, p.b AS m RETURN m AS x":                                                            derived("a", "b"),
		"MATCH (p) WITH COLLECT(p) AS l RETURN size(l) AS x":                                                              nothing,
		"MATCH (p) WITH COLLECT(p.a) AS l RETURN size(l) AS x":                                                            nothing,
		"MATCH (p) RETURN size(p.a) AS x":                                                                                 derived("a"),
		"MATCH (p)-[r:T*1..2]->(q) RETURN size(r) AS x":                                                                   nothing,
	}
	for text, want := range tests {
		t.Run(text, func(t *testing.T) {
			got, ok := exposuresOfText(t, text)["x"]
			if !ok {
				t.Fatal("no column x")
			}
			if len(got.Properties) == 0 {
				got.Properties = nil
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}

// Two columns can have one name, and a GROUP BY expression is in the row even
// when the query does not return it.
func TestColumnExposures_SharedAndHiddenRowKeys(t *testing.T) {
	got := exposuresOfText(t, "MATCH (p) RETURN toUpper(p.a), toUpper(p.b)")["toUpper(...)"]
	if want := []string{"a", "b"}; !reflect.DeepEqual(got.Properties, want) {
		t.Errorf("shared name: properties %v, want %v", got.Properties, want)
	}
	if got := exposuresOfText(t, "MATCH (p) RETURN COUNT(p) AS n GROUP BY p.a")["p.a"]; got.Kind != ExposesProperty {
		t.Errorf("GROUP BY key: %+v, want the property a", got)
	}
}

type unknownExpression struct{ Expression }

func TestColumnExposures_UnknownExpressionCanHoldAnything(t *testing.T) {
	if got := expressionExposure(unknownExpression{}, exposureScope{}); got.Kind != ExposesAnything {
		t.Errorf("got %+v, want anything", got)
	}
}
