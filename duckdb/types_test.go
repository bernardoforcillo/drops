package duckdb_test

import (
	"testing"

	"github.com/bernardoforcillo/drops/duckdb"
)

func TestUUIDStringScansRawBytesAndText(t *testing.T) {
	raw := []byte{0x4b, 0x3c, 0x2a, 0x1e, 0, 0, 0x40, 0, 0x80, 0, 0, 0, 0, 0, 0, 1}
	var u duckdb.UUIDString
	if err := u.Scan(raw); err != nil || u != "4b3c2a1e-0000-4000-8000-000000000001" {
		t.Errorf("raw bytes: %q %v", u, err)
	}
	if err := u.Scan("4b3c2a1e-0000-4000-8000-000000000002"); err != nil || u != "4b3c2a1e-0000-4000-8000-000000000002" {
		t.Errorf("text: %q %v", u, err)
	}
	if err := u.Scan(42); err == nil {
		t.Error("an int scanned into a UUIDString")
	}
	if v, _ := u.Value(); v != "4b3c2a1e-0000-4000-8000-000000000002" {
		t.Errorf("value %v", v)
	}
}

func TestJSONDocScansTextAndDecodedValues(t *testing.T) {
	var j duckdb.JSONDoc
	if err := j.Scan(map[string]any{"a": float64(1)}); err != nil || j.String() != `{"a":1}` {
		t.Errorf("decoded map: %s %v", j, err)
	}
	if err := j.Scan(`[1,2]`); err != nil || j.String() != `[1,2]` {
		t.Errorf("text: %s %v", j, err)
	}
	var out []int
	if err := j.Unmarshal(&out); err != nil || len(out) != 2 {
		t.Errorf("unmarshal: %v %v", out, err)
	}
	if err := j.Scan(nil); err != nil || j != nil {
		t.Errorf("nil: %v", err)
	}
	if v, _ := j.Value(); v != nil {
		t.Errorf("empty document binds %v, want NULL", v)
	}
	if string(duckdb.JSONOf(map[string]int{"x": 1})) != `{"x":1}` {
		t.Error("JSONOf")
	}
}
