package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"
)

// Row types are plain structs whose fields carry a `db:"column"` tag.

// Select returns every row of a query. Each column must have a tagged field.
func Select[T any](ctx context.Context, q Queryer, query string, args ...any) ([]T, error) {
	rows, err := q.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // rows.Err reports the failure that matters
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	fields := fieldsOf(reflect.TypeFor[T]())
	index := make([][]int, len(cols))
	for i, c := range cols {
		f, ok := fields.byColumn[c]
		if !ok {
			return nil, fmt.Errorf("store: %s has no field for column %q", reflect.TypeFor[T](), c)
		}
		index[i] = f
	}
	out := []T{}
	dest := make([]any, len(cols))
	for rows.Next() {
		var row T
		v := reflect.ValueOf(&row).Elem()
		for i, f := range index {
			dest[i] = v.FieldByIndex(f).Addr().Interface()
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("store: scan %s: %w", reflect.TypeFor[T](), err)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// Get returns the first row of a query, or ErrNotFound.
func Get[T any](ctx context.Context, q Queryer, query string, args ...any) (T, error) {
	rows, err := Select[T](ctx, q, query, args...)
	if err != nil {
		var zero T
		return zero, err
	}
	if len(rows) == 0 {
		var zero T
		return zero, ErrNotFound
	}
	return rows[0], nil
}

// Scalar reads a single value. A query without rows leaves dest unchanged.
func Scalar(ctx context.Context, q Queryer, dest any, query string, args ...any) error {
	rows, err := q.query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close() //nolint:errcheck // rows.Err reports the failure that matters
	if rows.Next() {
		if err := rows.Scan(dest); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Insert adds rows of one struct type to a table.
func Insert[T any](ctx context.Context, q Queryer, table string, rows ...T) error {
	return insert(ctx, q, table, "", rows)
}

// Upsert inserts rows and, where the key columns already exist, replaces the
// other tagged columns. Key columns are a comma-separated list.
func Upsert[T any](ctx context.Context, q Queryer, table, key string, rows ...T) error {
	keys := make(map[string]bool)
	for k := range strings.SplitSeq(key, ",") {
		keys[strings.TrimSpace(k)] = true
	}
	var set []string
	for _, c := range fieldsOf(reflect.TypeFor[T]()).columns {
		if !keys[c] {
			set = append(set, c+" = excluded."+c)
		}
	}
	return insert(ctx, q, table, " ON CONFLICT ("+key+") DO UPDATE SET "+strings.Join(set, ", "), rows)
}

// maxArgs stays below the 65,535 parameters PostgreSQL and the 32,766 SQLite
// accept in one statement.
const maxArgs = 30_000

func insert[T any](ctx context.Context, q Queryer, table, suffix string, rows []T) error {
	fields := fieldsOf(reflect.TypeFor[T]())
	marks := "(" + strings.TrimSuffix(strings.Repeat("?, ", len(fields.columns)), ", ") + ")"
	head := "INSERT INTO " + table + " (" + strings.Join(fields.columns, ", ") + ") VALUES "
	for batch := maxArgs / len(fields.columns); len(rows) > 0; {
		n := min(batch, len(rows))
		args := make([]any, 0, n*len(fields.columns))
		for _, row := range rows[:n] {
			v := reflect.ValueOf(row)
			for _, f := range fields.index {
				args = append(args, v.FieldByIndex(f).Interface())
			}
		}
		query := head + strings.TrimSuffix(strings.Repeat(marks+", ", n), ", ") + suffix
		if _, err := q.Exec(ctx, query, args...); err != nil {
			return fmt.Errorf("store: insert into %s: %w", table, err)
		}
		rows = rows[n:]
	}
	return nil
}

// Columns lists the tagged columns of T, for use in SELECT statements.
func Columns[T any]() string {
	return strings.Join(fieldsOf(reflect.TypeFor[T]()).columns, ", ")
}

type fieldSet struct {
	columns  []string
	index    [][]int
	byColumn map[string][]int
}

var fieldCache sync.Map // reflect.Type -> *fieldSet

func fieldsOf(t reflect.Type) *fieldSet {
	if cached, ok := fieldCache.Load(t); ok {
		return cached.(*fieldSet)
	}
	fs := &fieldSet{byColumn: make(map[string][]int)}
	for _, f := range reflect.VisibleFields(t) { // includes the fields of embedded structs
		if col := f.Tag.Get("db"); col != "" && col != "-" {
			fs.columns = append(fs.columns, col)
			fs.index = append(fs.index, f.Index)
			fs.byColumn[col] = f.Index
		}
	}
	if len(fs.columns) == 0 {
		panic("store: " + t.String() + " has no db tags")
	}
	actual, _ := fieldCache.LoadOrStore(t, fs)
	return actual.(*fieldSet)
}

// Time is stored as Unix milliseconds. The zero time is stored as 0.
type Time struct{ time.Time }

// Now returns the current time at the precision the database keeps.
func Now() Time { return At(time.Now()) }

// At truncates t to the precision the database keeps.
func At(t time.Time) Time { return Time{t.UTC().Truncate(time.Millisecond)} }

// Value implements driver.Valuer.
func (t Time) Value() (driver.Value, error) {
	if t.IsZero() {
		return int64(0), nil
	}
	return t.UnixMilli(), nil
}

// Scan implements sql.Scanner.
func (t *Time) Scan(src any) error {
	var ms sql.NullInt64
	if err := ms.Scan(src); err != nil {
		return err
	}
	if ms.Int64 == 0 {
		t.Time = time.Time{}
	} else {
		t.Time = time.UnixMilli(ms.Int64).UTC()
	}
	return nil
}

// JSON stores a value of any type as JSON text.
type JSON[T any] struct{ V T }

// Value implements driver.Valuer.
func (j JSON[T]) Value() (driver.Value, error) {
	b, err := json.Marshal(j.V, json.Deterministic(true), jsontext.AllowInvalidUTF8(true))
	return string(b), err
}

// Scan implements sql.Scanner.
func (j *JSON[T]) Scan(src any) error {
	var s sql.NullString
	if err := s.Scan(src); err != nil {
		return err
	}
	if s.String == "" {
		return nil
	}
	return json.Unmarshal([]byte(s.String), &j.V)
}

// MarshalJSON keeps the wrapper invisible in API responses.
func (j JSON[T]) MarshalJSON() ([]byte, error) { return json.Marshal(j.V, json.Deterministic(true)) }

// UnmarshalJSON keeps the wrapper invisible in API requests.
func (j *JSON[T]) UnmarshalJSON(b []byte) error { return json.Unmarshal(b, &j.V) }

// IsZero supports the omitzero tag option.
func (j JSON[T]) IsZero() bool { return reflect.ValueOf(&j.V).Elem().IsZero() }
