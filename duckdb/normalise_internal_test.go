package duckdb

import "testing"

func TestNormaliseType(t *testing.T) {
	for in, want := range map[string]string{
		"int":                                "INTEGER",
		"varchar(20)":                        "VARCHAR",
		"numeric":                            "DECIMAL(18,3)",
		"decimal(10)":                        "DECIMAL(10,0)",
		"INT[]":                              "INTEGER[]",
		"INTEGER[3]":                         "INTEGER[3]",
		"text[][]":                           "VARCHAR[][]",
		`STRUCT("a" INT, "B b" TIMESTAMPTZ)`: "STRUCT(a INTEGER,B b TIMESTAMP WITH TIME ZONE)",
		"STRUCT(a INTEGER, b TIMESTAMP WITH TIME ZONE)": "STRUCT(a INTEGER,b TIMESTAMP WITH TIME ZONE)",
		"MAP(TEXT, INT)":              "MAP(VARCHAR,INTEGER)",
		"MAP(VARCHAR, STRUCT(x INT))": "MAP(VARCHAR,STRUCT(x INTEGER))",
		"STRUCT(a INT)[]":             "STRUCT(a INTEGER)[]",
		"ENUM('a', 'it''s')":          "ENUM('a','it''s')",
		`"mood"`:                      "mood",
		"timestamptz":                 "TIMESTAMP WITH TIME ZONE",
	} {
		if got := normaliseType(in); got != want {
			t.Errorf("normaliseType(%q) = %q, want %q", in, got, want)
		}
	}
}
