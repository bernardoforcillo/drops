package duckdb

import (
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"time"
)

// Column type constructors. Each returns a *Col[T] whose T is the Go
// type a DuckDB driver hands back for that column, so a value read
// from the database scans into the field an entity declares for it.
//
// Where the obvious Go type does not survive the round trip — a UUID
// read into a string arrives as sixteen raw bytes, JSON arrives already
// decoded into a map — the constructor uses a small type of this
// package instead, whose Scan accepts every form a driver is known to
// produce. drops imports no driver, so those types depend on none.

// Boolean declares a BOOLEAN column.
func Boolean(name string) *Col[bool] { return newCol[bool](name, simpleType("BOOLEAN")) }

// TinyInt declares a TINYINT (1-byte signed) column.
func TinyInt(name string) *Col[int8] { return newCol[int8](name, simpleType("TINYINT")) }

// SmallInt declares a SMALLINT (2-byte signed) column.
func SmallInt(name string) *Col[int16] { return newCol[int16](name, simpleType("SMALLINT")) }

// Integer declares an INTEGER (4-byte signed) column.
func Integer(name string) *Col[int32] { return newCol[int32](name, simpleType("INTEGER")) }

// BigInt declares a BIGINT (8-byte signed) column.
func BigInt(name string) *Col[int64] { return newCol[int64](name, simpleType("BIGINT")) }

// HugeInt declares a HUGEINT (16-byte signed) column. It reads back as
// a *big.Int, which is what the value needs and what DuckDB's Go driver
// produces.
func HugeInt(name string) *Col[*big.Int] { return newCol[*big.Int](name, simpleType("HUGEINT")) }

// UTinyInt declares a UTINYINT (1-byte unsigned) column.
func UTinyInt(name string) *Col[uint8] { return newCol[uint8](name, simpleType("UTINYINT")) }

// USmallInt declares a USMALLINT (2-byte unsigned) column.
func USmallInt(name string) *Col[uint16] { return newCol[uint16](name, simpleType("USMALLINT")) }

// UInteger declares a UINTEGER (4-byte unsigned) column.
func UInteger(name string) *Col[uint32] { return newCol[uint32](name, simpleType("UINTEGER")) }

// UBigInt declares a UBIGINT (8-byte unsigned) column.
//
// Through database/sql — drops/stdlib — a value of 2^63 or more cannot
// be bound: database/sql's default argument conversion refuses a
// uint64 with the high bit set, whatever the driver would accept. It
// reads back fine; to write one, bind it as a string, which DuckDB
// casts.
func UBigInt(name string) *Col[uint64] { return newCol[uint64](name, simpleType("UBIGINT")) }

// Float declares a FLOAT (4-byte) column.
func Float(name string) *Col[float32] { return newCol[float32](name, simpleType("FLOAT")) }

// Double declares a DOUBLE (8-byte) column.
func Double(name string) *Col[float64] { return newCol[float64](name, simpleType("DOUBLE")) }

// Decimal declares a DECIMAL(precision, scale) column.
//
// It reads back as a float64. That is lossy past fifteen significant
// digits, and it is the type DuckDB's Go driver converts a DECIMAL to:
// the driver's own decimal value does not scan into a string. A column
// that must be exact — money — is better declared as an integer of the
// smallest unit, or read through Func("CAST", ...) to VARCHAR.
func Decimal(name string, precision, scale int) *Col[float64] {
	if precision < 1 || precision > 38 || scale < 0 || scale > precision {
		panic(fmt.Sprintf("drops/duckdb: DECIMAL(%d,%d) on %q: precision must be 1..38 and scale 0..precision",
			precision, scale, name))
	}
	return newCol[float64](name, simpleType("DECIMAL("+strconv.Itoa(precision)+","+strconv.Itoa(scale)+")"))
}

// Varchar declares a VARCHAR column. DuckDB strings are unbounded.
func Varchar(name string) *Col[string] { return newCol[string](name, simpleType("VARCHAR")) }

// Text declares a VARCHAR column under the name PostgreSQL schemas use
// for it; DuckDB treats TEXT as an alias and reports it back as VARCHAR.
func Text(name string) *Col[string] { return newCol[string](name, simpleType("VARCHAR")) }

// Blob declares a BLOB column.
func Blob(name string) *Col[[]byte] { return newCol[[]byte](name, simpleType("BLOB")) }

// Date declares a DATE column.
func Date(name string) *Col[time.Time] { return newCol[time.Time](name, simpleType("DATE")) }

// Time declares a TIME column.
func Time(name string) *Col[time.Time] { return newCol[time.Time](name, simpleType("TIME")) }

// Timestamp declares a TIMESTAMP (without time zone) column.
func Timestamp(name string) *Col[time.Time] { return newCol[time.Time](name, simpleType("TIMESTAMP")) }

// TimestampTZ declares a TIMESTAMP WITH TIME ZONE column.
func TimestampTZ(name string) *Col[time.Time] {
	return newCol[time.Time](name, simpleType("TIMESTAMP WITH TIME ZONE"))
}

// UUID declares a UUID column. Values are [UUIDString]s: a canonical
// textual UUID, which binds as text DuckDB casts on insert and scans
// back from the sixteen raw bytes the driver produces.
func UUID(name string) *Col[UUIDString] { return newCol[UUIDString](name, simpleType("UUID")) }

// JSON declares a JSON column. Values are [JSONDoc]s: the document's
// text, whichever way the driver hands it back.
func JSON(name string) *Col[JSONDoc] { return newCol[JSONDoc](name, simpleType("JSON")) }

// Enum declares a column of a named ENUM type created with
// CreateEnum. The type has to exist before the table does.
func Enum(name string, e *EnumType) *Col[string] {
	return newCol[string](name, enumColType{e})
}

// enumColType declares a column by its enum type's name. The catalogue
// reports such a column by the type's labels instead — ENUM('a', 'b') —
// so the snapshot records it that way too.
type enumColType struct{ e *EnumType }

func (t enumColType) TypeSQL() string      { return quoteTypeName(t.e.name) }
func (t enumColType) snapshotType() string { return formatEnumType(t.e.labels) }

// Custom declares a column of any type this package does not model —
// INTERVAL, BIT, a LIST, a STRUCT, a MAP — rendered verbatim:
//
//	duckdb.Custom[[]any]("tags", "VARCHAR[]")
//
// T is the Go type the driver produces for it; DuckDB's reads a LIST as
// []any and a STRUCT as map[string]any.
func Custom[T any](name, typeSQL string) *Col[T] { return newCol[T](name, simpleType(typeSQL)) }

// UUIDString is a UUID in its canonical textual form,
// "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx".
//
// It exists because the obvious type does not survive the round trip:
// DuckDB's Go driver returns a UUID column as sixteen raw bytes, and
// database/sql copies those bytes into a string without complaint — so
// a string field holds garbage and nothing fails. Scan accepts the raw
// bytes and the text form alike.
type UUIDString string

// Scan implements sql.Scanner.
func (u *UUIDString) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*u = ""
		return nil
	case string:
		*u = UUIDString(v)
		return nil
	case []byte:
		if len(v) == 16 {
			*u = UUIDString(formatUUID(v))
			return nil
		}
		*u = UUIDString(string(v))
		return nil
	case [16]byte:
		*u = UUIDString(formatUUID(v[:]))
		return nil
	case fmt.Stringer:
		*u = UUIDString(v.String())
		return nil
	}
	return fmt.Errorf("drops/duckdb: cannot scan %T into a UUIDString", src)
}

// Value implements driver.Valuer: the text form, which DuckDB casts to
// UUID wherever the column's type asks for one.
func (u UUIDString) Value() (driver.Value, error) { return string(u), nil }

func formatUUID(b []byte) string {
	var buf [36]byte
	hex.Encode(buf[0:8], b[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], b[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], b[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], b[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:], b[10:16])
	return string(buf[:])
}

// JSONDoc is a JSON document's text.
//
// DuckDB's Go driver decodes a JSON column before handing it over — a
// map, a slice, a number — so a string or json.RawMessage field fails
// to scan. Scan accepts the text and the decoded value alike, and
// re-encodes the latter; Unmarshal decodes into a type of the caller's.
type JSONDoc []byte

// Scan implements sql.Scanner.
func (j *JSONDoc) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*j = nil
		return nil
	case string:
		*j = JSONDoc(v)
		return nil
	case []byte:
		*j = append(JSONDoc(nil), v...)
		return nil
	}
	b, err := json.Marshal(src)
	if err != nil {
		return fmt.Errorf("drops/duckdb: re-encoding a decoded JSON value of type %T: %w", src, err)
	}
	*j = b
	return nil
}

// Value implements driver.Valuer: the document as text, or NULL for an
// empty document.
func (j JSONDoc) Value() (driver.Value, error) {
	if j == nil {
		return nil, nil
	}
	return string(j), nil
}

// Unmarshal decodes the document into v.
func (j JSONDoc) Unmarshal(v any) error { return json.Unmarshal(j, v) }

// MarshalJSON lets a JSONDoc embed in a document of its own verbatim.
func (j JSONDoc) MarshalJSON() ([]byte, error) {
	if j == nil {
		return []byte("null"), nil
	}
	return j, nil
}

// String returns the document text.
func (j JSONDoc) String() string { return string(j) }

// JSONOf encodes v as a JSONDoc, for binding a Go value to a JSON
// column. It panics on a value encoding/json cannot encode; a value
// that is only sometimes encodable belongs in json.Marshal at the call
// site, where the error can be handled.
func JSONOf(v any) JSONDoc {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("drops/duckdb: JSONOf(%T): %v", v, err))
	}
	return b
}
