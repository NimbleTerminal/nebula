// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"bytes"
	"cmp"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// Bounded limits enforced on every runtime Table and tabular parser.
const (
	MaxTableColumns = 256
	MaxTableRows    = 100_000
	MaxTableCells   = 1_000_000
	MaxTableBytes   = 16 << 20 // 16 MiB
	maxTableNameLen = 256
)

// ColumnKind identifies the scalar storage type of a Table column.
type ColumnKind string

const (
	ColumnString ColumnKind = "string"
	ColumnNumber ColumnKind = "number"
	ColumnBool   ColumnKind = "bool"
	ColumnTime   ColumnKind = "time" // UTC Unix milliseconds
)

// Valid reports whether k is a supported ColumnKind.
func (k ColumnKind) Valid() bool {
	switch k {
	case ColumnString, ColumnNumber, ColumnBool, ColumnTime:
		return true
	default:
		return false
	}
}

// Column holds one typed vector of values in an immutable Table.
//
// Exactly the slice matching Kind (Strings, Numbers, Bools, or Times) has
// length equal to the table's row count. When Nulls is non-nil, Nulls[i] marks
// row i as missing/null and its corresponding typed slot is canonicalized to
// the zero value.
type Column struct {
	Name    string
	Kind    ColumnKind
	Strings []string
	Numbers []float64
	Bools   []bool
	Times   []int64
	Nulls   []bool
}

// Len returns the number of rows stored in c.
func (c Column) Len() int {
	switch c.Kind {
	case ColumnString:
		return len(c.Strings)
	case ColumnNumber:
		return len(c.Numbers)
	case ColumnBool:
		return len(c.Bools)
	case ColumnTime:
		return len(c.Times)
	default:
		return 0
	}
}

// IsNull reports whether row i is marked null.
func (c Column) IsNull(i int) bool {
	return i >= 0 && i < len(c.Nulls) && c.Nulls[i]
}

func cloneColumn(c Column) Column {
	out := Column{
		Name: c.Name,
		Kind: c.Kind,
	}
	if len(c.Strings) > 0 {
		out.Strings = slices.Clone(c.Strings)
	} else if c.Kind == ColumnString {
		out.Strings = []string{}
	}
	if len(c.Numbers) > 0 {
		out.Numbers = slices.Clone(c.Numbers)
	} else if c.Kind == ColumnNumber {
		out.Numbers = []float64{}
	}
	if len(c.Bools) > 0 {
		out.Bools = slices.Clone(c.Bools)
	} else if c.Kind == ColumnBool {
		out.Bools = []bool{}
	}
	if len(c.Times) > 0 {
		out.Times = slices.Clone(c.Times)
	} else if c.Kind == ColumnTime {
		out.Times = []int64{}
	}
	if len(c.Nulls) > 0 {
		hasAny := false
		for _, v := range c.Nulls {
			if v {
				hasAny = true
				break
			}
		}
		if hasAny {
			out.Nulls = slices.Clone(c.Nulls)
		}
	}
	return out
}

// Table is an immutable, bounded columnar relation matching nodegraph's
// "table" (and parameterized "table<format>") base type.
type Table struct {
	name    string
	format  string
	numRows int
	cols    []Column
	byName  map[string]int
}

// NewTable validates and constructs an immutable Table by defensively copying cols.
func NewTable(name, format string, cols []Column) (*Table, error) {
	if len(name) > maxTableNameLen || !utf8.ValidString(name) {
		return nil, fmt.Errorf("%w: invalid table name", ErrInvalidValue)
	}
	if format != "" {
		if _, err := nodegraph.ParseDataType("table<" + format + ">"); err != nil {
			return nil, fmt.Errorf("%w: invalid table format %q: %v", ErrInvalidValue, format, err)
		}
	}
	if len(cols) == 0 || len(cols) > MaxTableColumns {
		return nil, fmt.Errorf("%w: table column count %d outside 1..%d", ErrInvalidValue, len(cols), MaxTableColumns)
	}

	rowCount := cols[0].Len()
	if rowCount < 0 || rowCount > MaxTableRows {
		return nil, fmt.Errorf("%w: table row count %d exceeds %d", ErrInvalidValue, rowCount, MaxTableRows)
	}
	if int64(rowCount)*int64(len(cols)) > MaxTableCells {
		return nil, fmt.Errorf("%w: table cell count %d*%d exceeds %d", ErrInvalidValue, len(cols), rowCount, MaxTableCells)
	}

	copied := make([]Column, len(cols))
	byName := make(map[string]int, len(cols))
	approxBytes := int64(len(name) + len(format))

	for idx, src := range cols {
		if src.Name == "" || len(src.Name) > maxTableNameLen || !utf8.ValidString(src.Name) {
			return nil, fmt.Errorf("%w: invalid column[%d] name %q", ErrInvalidValue, idx, src.Name)
		}
		if _, dup := byName[src.Name]; dup {
			return nil, fmt.Errorf("%w: duplicate column name %q", ErrInvalidValue, src.Name)
		}
		if !src.Kind.Valid() {
			return nil, fmt.Errorf("%w: column %q has unsupported kind %q", ErrInvalidValue, src.Name, src.Kind)
		}
		if src.Len() != rowCount {
			return nil, fmt.Errorf("%w: column %q length %d != table row count %d", ErrInvalidValue, src.Name, src.Len(), rowCount)
		}
		if len(src.Nulls) != 0 && len(src.Nulls) != rowCount {
			return nil, fmt.Errorf("%w: column %q nulls length %d != table row count %d", ErrInvalidValue, src.Name, len(src.Nulls), rowCount)
		}

		// Ensure mismatched typed slices are empty.
		if (src.Kind != ColumnString && len(src.Strings) > 0) ||
			(src.Kind != ColumnNumber && len(src.Numbers) > 0) ||
			(src.Kind != ColumnBool && len(src.Bools) > 0) ||
			(src.Kind != ColumnTime && len(src.Times) > 0) {
			return nil, fmt.Errorf("%w: column %q carries values for non-%s slice", ErrInvalidValue, src.Name, src.Kind)
		}

		dst := cloneColumn(src)
		approxBytes += int64(len(dst.Name) + 16)
		if len(dst.Nulls) > 0 {
			approxBytes += int64(len(dst.Nulls))
		}

		switch dst.Kind {
		case ColumnString:
			for r, s := range dst.Strings {
				if dst.IsNull(r) {
					dst.Strings[r] = ""
					continue
				}
				if !utf8.ValidString(s) {
					return nil, fmt.Errorf("%w: column %q row %d is not valid UTF-8", ErrInvalidValue, dst.Name, r)
				}
				approxBytes += int64(len(s) + 8)
			}
		case ColumnNumber:
			approxBytes += int64(rowCount * 8)
			for r, n := range dst.Numbers {
				if dst.IsNull(r) {
					dst.Numbers[r] = 0
					continue
				}
				if math.IsNaN(n) || math.IsInf(n, 0) {
					return nil, fmt.Errorf("%w: column %q row %d has non-finite number %v", ErrInvalidValue, dst.Name, r, n)
				}
				if n == 0 {
					dst.Numbers[r] = 0
				}
			}
		case ColumnBool:
			approxBytes += int64(rowCount)
			for r := range dst.Bools {
				if dst.IsNull(r) {
					dst.Bools[r] = false
				}
			}
		case ColumnTime:
			approxBytes += int64(rowCount * 8)
			for r := range dst.Times {
				if dst.IsNull(r) {
					dst.Times[r] = 0
				}
			}
		}

		if approxBytes > MaxTableBytes {
			return nil, fmt.Errorf("%w: table payload exceeds %d bytes", ErrInvalidValue, MaxTableBytes)
		}

		copied[idx] = dst
		byName[dst.Name] = idx
	}

	return &Table{
		name:    name,
		format:  format,
		numRows: rowCount,
		cols:    copied,
		byName:  byName,
	}, nil
}

// Name returns the table's optional human-readable name.
func (t *Table) Name() string {
	if t == nil {
		return ""
	}
	return t.name
}

// Format returns the optional DataType specialization parameter (e.g. "ohlc").
func (t *Table) Format() string {
	if t == nil {
		return ""
	}
	return t.format
}

// NumCols returns the number of columns in t.
func (t *Table) NumCols() int {
	if t == nil {
		return 0
	}
	return len(t.cols)
}

// NumRows returns the number of rows in t.
func (t *Table) NumRows() int {
	if t == nil {
		return 0
	}
	return t.numRows
}

// ColumnNames returns t's ordered column names.
func (t *Table) ColumnNames() []string {
	if t == nil {
		return nil
	}
	names := make([]string, len(t.cols))
	for i, c := range t.cols {
		names[i] = c.Name
	}
	return names
}

// Columns returns a defensive copy of all columns in t.
func (t *Table) Columns() []Column {
	if t == nil {
		return nil
	}
	out := make([]Column, len(t.cols))
	for i, c := range t.cols {
		out[i] = cloneColumn(c)
	}
	return out
}

// ColumnAt returns a defensive copy of column i.
func (t *Table) ColumnAt(i int) (Column, bool) {
	if t == nil || i < 0 || i >= len(t.cols) {
		return Column{}, false
	}
	return cloneColumn(t.cols[i]), true
}

// ColumnByName returns a defensive copy of the named column (exact match).
func (t *Table) ColumnByName(name string) (Column, bool) {
	if t == nil {
		return Column{}, false
	}
	idx, ok := t.byName[name]
	if !ok {
		return Column{}, false
	}
	return cloneColumn(t.cols[idx]), true
}

// ColumnByNameFold returns a defensive copy of the named column, preferring an
// exact match and falling back to ASCII case-insensitive matching in column order.
func (t *Table) ColumnByNameFold(name string) (Column, bool) {
	if col, ok := t.ColumnByName(name); ok {
		return col, true
	}
	if t == nil {
		return Column{}, false
	}
	for _, c := range t.cols {
		if strings.EqualFold(c.Name, name) {
			return cloneColumn(c), true
		}
	}
	return Column{}, false
}

// SelectColumns returns a new Table projecting the requested column names in order.
func (t *Table) SelectColumns(names []string) (*Table, error) {
	if t == nil {
		return nil, fmt.Errorf("%w: nil table", ErrInvalidValue)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%w: empty column projection", ErrInvalidValue)
	}
	projected := make([]Column, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		col, ok := t.ColumnByNameFold(name)
		if !ok {
			return nil, fmt.Errorf("%w: unknown column %q", ErrInvalidValue, name)
		}
		projected = append(projected, col)
	}
	return NewTable(t.name, t.format, projected)
}

// SliceRows returns a new Table containing rows [offset : min(numRows, offset+limit)].
func (t *Table) SliceRows(offset, limit int) (*Table, error) {
	if t == nil {
		return nil, fmt.Errorf("%w: nil table", ErrInvalidValue)
	}
	if offset < 0 {
		offset = 0
	}
	if offset > t.numRows {
		offset = t.numRows
	}
	end := t.numRows
	if limit >= 0 && offset+limit < end {
		end = offset + limit
	}
	sliced := make([]Column, len(t.cols))
	for i, c := range t.cols {
		sc := Column{Name: c.Name, Kind: c.Kind}
		if len(c.Nulls) > 0 {
			sc.Nulls = slices.Clone(c.Nulls[offset:end])
		}
		switch c.Kind {
		case ColumnString:
			sc.Strings = slices.Clone(c.Strings[offset:end])
		case ColumnNumber:
			sc.Numbers = slices.Clone(c.Numbers[offset:end])
		case ColumnBool:
			sc.Bools = slices.Clone(c.Bools[offset:end])
		case ColumnTime:
			sc.Times = slices.Clone(c.Times[offset:end])
		}
		sliced[i] = sc
	}
	return NewTable(t.name, t.format, sliced)
}

// SortBy returns a new Table stably sorted by colName (with null cells ordered last).
func (t *Table) SortBy(colName string, desc bool) (*Table, error) {
	if t == nil {
		return nil, fmt.Errorf("%w: nil table", ErrInvalidValue)
	}
	col, ok := t.ColumnByNameFold(strings.TrimSpace(colName))
	if !ok {
		return nil, fmt.Errorf("%w: unknown sort column %q", ErrInvalidValue, colName)
	}
	if t.numRows <= 1 {
		return t, nil
	}

	order := make([]int, t.numRows)
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		na, nb := col.IsNull(a), col.IsNull(b)
		if na && nb {
			return 0
		}
		if na {
			return 1 // nulls always last
		}
		if nb {
			return -1
		}
		var c int
		switch col.Kind {
		case ColumnString:
			c = cmp.Compare(col.Strings[a], col.Strings[b])
		case ColumnNumber:
			c = cmp.Compare(col.Numbers[a], col.Numbers[b])
		case ColumnBool:
			switch {
			case col.Bools[a] == col.Bools[b]:
				c = 0
			case !col.Bools[a] && col.Bools[b]:
				c = -1
			default:
				c = 1
			}
		case ColumnTime:
			c = cmp.Compare(col.Times[a], col.Times[b])
		}
		if desc {
			return -c
		}
		return c
	})

	reordered := make([]Column, len(t.cols))
	for ci, src := range t.cols {
		dst := Column{Name: src.Name, Kind: src.Kind}
		if len(src.Nulls) > 0 {
			dst.Nulls = make([]bool, t.numRows)
			for ni, oi := range order {
				dst.Nulls[ni] = src.Nulls[oi]
			}
		}
		switch src.Kind {
		case ColumnString:
			dst.Strings = make([]string, t.numRows)
			for ni, oi := range order {
				dst.Strings[ni] = src.Strings[oi]
			}
		case ColumnNumber:
			dst.Numbers = make([]float64, t.numRows)
			for ni, oi := range order {
				dst.Numbers[ni] = src.Numbers[oi]
			}
		case ColumnBool:
			dst.Bools = make([]bool, t.numRows)
			for ni, oi := range order {
				dst.Bools[ni] = src.Bools[oi]
			}
		case ColumnTime:
			dst.Times = make([]int64, t.numRows)
			for ni, oi := range order {
				dst.Times[ni] = src.Times[oi]
			}
		}
		reordered[ci] = dst
	}
	return NewTable(t.name, t.format, reordered)
}

// MarshalRowsJSON serializes t into a deterministic UTF-8 JSON array of row
// objects whose keys appear in t's exact column order.
func (t *Table) MarshalRowsJSON() ([]byte, error) {
	if t == nil {
		return []byte("[]"), nil
	}
	var buf bytes.Buffer
	buf.WriteByte('[')
	for r := range t.numRows {
		if r > 0 {
			buf.WriteByte(',')
		}
		buf.WriteByte('{')
		for cIdx, c := range t.cols {
			if cIdx > 0 {
				buf.WriteByte(',')
			}
			writeJSONString(&buf, c.Name)
			buf.WriteByte(':')
			if c.IsNull(r) {
				buf.WriteString("null")
				continue
			}
			switch c.Kind {
			case ColumnString:
				writeJSONString(&buf, c.Strings[r])
			case ColumnNumber:
				buf.Write(strconv.AppendFloat(nil, c.Numbers[r], 'g', -1, 64))
			case ColumnBool:
				if c.Bools[r] {
					buf.WriteString("true")
				} else {
					buf.WriteString("false")
				}
			case ColumnTime:
				writeJSONString(&buf, formatTimestampMillis(c.Times[r]))
			}
		}
		buf.WriteByte('}')
		if buf.Len() > MaxTableBytes {
			return nil, fmt.Errorf("%w: serialized table JSON exceeds %d bytes", ErrInvalidValue, MaxTableBytes)
		}
	}
	buf.WriteByte(']')
	return buf.Bytes(), nil
}

type columnarJSONEnvelope struct {
	Name    string            `json:"name,omitempty"`
	Format  string            `json:"format,omitempty"`
	Columns []columnarJSONCol `json:"columns"`
}

type columnarJSONCol struct {
	Name   string     `json:"name"`
	Kind   ColumnKind `json:"kind"`
	Values []any      `json:"values"`
}

// MarshalColumnarJSON serializes t into a deterministic typed columnar JSON envelope.
func (t *Table) MarshalColumnarJSON() ([]byte, error) {
	if t == nil {
		return nil, fmt.Errorf("%w: nil table", ErrInvalidValue)
	}
	env := columnarJSONEnvelope{
		Name:    t.name,
		Format:  t.format,
		Columns: make([]columnarJSONCol, len(t.cols)),
	}
	for i, c := range t.cols {
		vals := make([]any, t.numRows)
		for r := range t.numRows {
			if c.IsNull(r) {
				vals[r] = nil
				continue
			}
			switch c.Kind {
			case ColumnString:
				vals[r] = c.Strings[r]
			case ColumnNumber:
				vals[r] = c.Numbers[r]
			case ColumnBool:
				vals[r] = c.Bools[r]
			case ColumnTime:
				vals[r] = formatTimestampMillis(c.Times[r])
			}
		}
		env.Columns[i] = columnarJSONCol{
			Name:   c.Name,
			Kind:   c.Kind,
			Values: vals,
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(env); err != nil {
		return nil, err
	}
	out := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(out) > MaxTableBytes {
		return nil, fmt.Errorf("%w: serialized columnar JSON exceeds %d bytes", ErrInvalidValue, MaxTableBytes)
	}
	return out, nil
}

// ParseTableCSV parses bounded UTF-8 CSV/TSV bytes (with header row) into an
// immutable Table, deterministically inferring each column's type across its
// non-null cells (time -> number -> bool -> string).
func ParseTableCSV(name string, raw []byte, delimiter rune) (*Table, error) {
	if len(raw) > MaxTableBytes {
		return nil, fmt.Errorf("%w: CSV input %dB exceeds limit %dB", ErrInvalidValue, len(raw), MaxTableBytes)
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("%w: CSV input is not valid UTF-8", ErrInvalidValue)
	}
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")) // optional UTF-8 BOM
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%w: empty CSV input", ErrInvalidValue)
	}
	if delimiter == 0 {
		delimiter = ','
	}

	r := csv.NewReader(bytes.NewReader(raw))
	r.Comma = delimiter
	r.ReuseRecord = true

	headerRec, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("%w: CSV header: %v", ErrInvalidValue, err)
	}
	numCols := len(headerRec)
	if numCols == 0 || numCols > MaxTableColumns {
		return nil, fmt.Errorf("%w: CSV column count %d outside 1..%d", ErrInvalidValue, numCols, MaxTableColumns)
	}

	headers := make([]string, numCols)
	seen := make(map[string]struct{}, numCols)
	for i, h := range headerRec {
		colName := strings.TrimSpace(h)
		if colName == "" {
			colName = fmt.Sprintf("col_%d", i+1)
		}
		if _, dup := seen[colName]; dup {
			return nil, fmt.Errorf("%w: duplicate CSV header %q", ErrInvalidValue, colName)
		}
		seen[colName] = struct{}{}
		headers[i] = colName
	}

	rawCols := make([][]string, numCols)
	numRows := 0
	for {
		rec, readErr := r.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, fmt.Errorf("%w: CSV row %d: %v", ErrInvalidValue, numRows+1, readErr)
		}
		numRows++
		if numRows > MaxTableRows {
			return nil, fmt.Errorf("%w: CSV row count exceeds %d", ErrInvalidValue, MaxTableRows)
		}
		if int64(numRows)*int64(numCols) > MaxTableCells {
			return nil, fmt.Errorf("%w: CSV cell count exceeds %d", ErrInvalidValue, MaxTableCells)
		}
		for c := range numCols {
			rawCols[c] = append(rawCols[c], rec[c])
		}
	}

	cols := make([]Column, numCols)
	for c := range numCols {
		cols[c] = inferCSVColumn(headers[c], rawCols[c])
	}
	return NewTable(name, "", cols)
}

func inferCSVColumn(name string, cells []string) Column {
	n := len(cells)
	if n == 0 {
		return Column{Name: name, Kind: ColumnString, Strings: []string{}}
	}

	allTime := true
	allNum := true
	allBool := true
	nonNullCount := 0

	for _, raw := range cells {
		trimmed := strings.TrimSpace(raw)
		if isCSVNullToken(trimmed) {
			continue
		}
		nonNullCount++
		if allTime {
			if _, ok := parseTimestampMillis(trimmed); !ok {
				allTime = false
			}
		}
		if allNum {
			if f, err := strconv.ParseFloat(trimmed, 64); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				allNum = false
			}
		}
		if allBool {
			if _, ok := parseStrictBool(trimmed); !ok {
				allBool = false
			}
		}
	}

	if nonNullCount > 0 {
		switch {
		case allTime:
			times := make([]int64, n)
			var nulls []bool
			for i, raw := range cells {
				trimmed := strings.TrimSpace(raw)
				if isCSVNullToken(trimmed) {
					if nulls == nil {
						nulls = make([]bool, n)
					}
					nulls[i] = true
					continue
				}
				ms, _ := parseTimestampMillis(trimmed)
				times[i] = ms
			}
			return Column{Name: name, Kind: ColumnTime, Times: times, Nulls: nulls}

		case allNum:
			nums := make([]float64, n)
			var nulls []bool
			for i, raw := range cells {
				trimmed := strings.TrimSpace(raw)
				if isCSVNullToken(trimmed) {
					if nulls == nil {
						nulls = make([]bool, n)
					}
					nulls[i] = true
					continue
				}
				f, _ := strconv.ParseFloat(trimmed, 64)
				if f == 0 {
					f = 0
				}
				nums[i] = f
			}
			return Column{Name: name, Kind: ColumnNumber, Numbers: nums, Nulls: nulls}

		case allBool:
			bools := make([]bool, n)
			var nulls []bool
			for i, raw := range cells {
				trimmed := strings.TrimSpace(raw)
				if isCSVNullToken(trimmed) {
					if nulls == nil {
						nulls = make([]bool, n)
					}
					nulls[i] = true
					continue
				}
				b, _ := parseStrictBool(trimmed)
				bools[i] = b
			}
			return Column{Name: name, Kind: ColumnBool, Bools: bools, Nulls: nulls}
		}
	}

	strs := make([]string, n)
	var nulls []bool
	for i, raw := range cells {
		trimmed := strings.TrimSpace(raw)
		if strings.EqualFold(trimmed, "null") {
			if nulls == nil {
				nulls = make([]bool, n)
			}
			nulls[i] = true
			continue
		}
		strs[i] = raw
	}
	return Column{Name: name, Kind: ColumnString, Strings: strs, Nulls: nulls}
}

func isCSVNullToken(trimmed string) bool {
	if trimmed == "" {
		return true
	}
	switch strings.ToLower(trimmed) {
	case "null", "na", "n/a", "nan":
		return true
	default:
		return false
	}
}

func parseStrictBool(s string) (bool, bool) {
	switch strings.ToLower(s) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

var supportedTimestampLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	"2006-01-02",
}

func parseTimestampMillis(s string) (int64, bool) {
	if len(s) < 10 || s[4] != '-' || s[7] != '-' {
		return 0, false
	}
	for _, idx := range []int{0, 1, 2, 3, 5, 6, 8, 9} {
		if s[idx] < '0' || s[idx] > '9' {
			return 0, false
		}
	}
	for _, layout := range supportedTimestampLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().UnixMilli(), true
		}
	}
	return 0, false
}

func formatTimestampMillis(ms int64) string {
	t := time.UnixMilli(ms).UTC()
	if ms%1000 == 0 {
		return t.Format(time.RFC3339)
	}
	return t.Format(time.RFC3339Nano)
}

var defaultTableEnvelopeFields = []string{
	"rows", "data", "items", "stories", "hits", "candles", "records", "results",
}

// ParseTableJSON parses bounded UTF-8 JSON into an immutable Table.
//
// Supported shapes:
//  1. Typed columnar JSON envelope: {"name": ..., "format": ..., "columns": [{"name": ..., "kind": ..., "values": [...]}]}
//  2. Array of row objects: [{"col": val, ...}, ...] (preserving deterministic first-seen key order)
//  3. Object envelope wrapping a row array at field (or a standard key such as "rows", "items", "stories", "hits", "candles")
func ParseTableJSON(name string, raw []byte, field string) (*Table, error) {
	if len(raw) > MaxTableBytes {
		return nil, fmt.Errorf("%w: JSON input %dB exceeds limit %dB", ErrInvalidValue, len(raw), MaxTableBytes)
	}
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil, fmt.Errorf("%w: input is not valid UTF-8 JSON", ErrInvalidValue)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty JSON input", ErrInvalidValue)
	}

	switch trimmed[0] {
	case '[':
		return parseRowArrayJSON(name, trimmed)
	case '{':
		topPairs, err := decodeOrderedJSONObject(trimmed)
		if err != nil {
			return nil, err
		}
		if field == "" {
			if colsRaw, ok := lookupOrderedField(topPairs, "columns"); ok && len(colsRaw) > 0 && colsRaw[0] == '[' {
				if tbl, okCol, colErr := tryParseColumnarEnvelope(name, topPairs); okCol || colErr != nil {
					return tbl, colErr
				}
			}
		}
		targetField := strings.TrimSpace(field)
		if targetField != "" {
			arrRaw, ok := lookupOrderedField(topPairs, targetField)
			if !ok {
				return nil, fmt.Errorf("%w: JSON object missing array field %q", ErrInvalidValue, targetField)
			}
			if len(arrRaw) == 0 || arrRaw[0] != '[' {
				return nil, fmt.Errorf("%w: JSON field %q is not an array", ErrInvalidValue, targetField)
			}
			effName := name
			if effName == "" {
				effName = targetField
			}
			return parseRowArrayJSON(effName, arrRaw)
		}
		for _, candidate := range defaultTableEnvelopeFields {
			if arrRaw, ok := lookupOrderedField(topPairs, candidate); ok && len(arrRaw) > 0 && arrRaw[0] == '[' {
				effName := name
				if effName == "" {
					effName = candidate
				}
				return parseRowArrayJSON(effName, arrRaw)
			}
		}
		// Fallback: if the object contains exactly one array field, use it;
		// otherwise treat the object itself as a single-row table.
		var arrayKey string
		var arrayRaw []byte
		arrayCount := 0
		for _, kv := range topPairs {
			if len(kv.raw) > 0 && kv.raw[0] == '[' {
				arrayKey = kv.key
				arrayRaw = kv.raw
				arrayCount++
			}
		}
		if arrayCount == 1 {
			effName := name
			if effName == "" {
				effName = arrayKey
			}
			return parseRowArrayJSON(effName, arrayRaw)
		}
		singleRow := append([]byte{'['}, trimmed...)
		singleRow = append(singleRow, ']')
		return parseRowArrayJSON(name, singleRow)
	default:
		return nil, fmt.Errorf("%w: expected JSON array or object for table, got %q", ErrInvalidValue, string(trimmed[:1]))
	}
}

type orderedJSONPair struct {
	key string
	raw json.RawMessage
}

func lookupOrderedField(pairs []orderedJSONPair, key string) ([]byte, bool) {
	for _, p := range pairs {
		if p.key == key {
			return bytes.TrimSpace(p.raw), true
		}
	}
	return nil, false
}

func decodeOrderedJSONObject(raw []byte) ([]orderedJSONPair, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidValue, err)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("%w: expected JSON object", ErrInvalidValue)
	}
	var out []orderedJSONPair
	index := make(map[string]int)
	for dec.More() {
		kt, kErr := dec.Token()
		if kErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidValue, kErr)
		}
		key, ok := kt.(string)
		if !ok {
			return nil, fmt.Errorf("%w: expected JSON object string key", ErrInvalidValue)
		}
		var val json.RawMessage
		if vErr := dec.Decode(&val); vErr != nil {
			return nil, fmt.Errorf("%w: field %q: %v", ErrInvalidValue, key, vErr)
		}
		if existing, exists := index[key]; exists {
			out[existing].raw = bytes.TrimSpace(val)
			continue
		}
		index[key] = len(out)
		out = append(out, orderedJSONPair{key: key, raw: bytes.TrimSpace(val)})
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidValue, err)
	}
	return out, nil
}

func tryParseColumnarEnvelope(overrideName string, topPairs []orderedJSONPair) (*Table, bool, error) {
	colsRaw, ok := lookupOrderedField(topPairs, "columns")
	if !ok {
		return nil, false, nil
	}
	var probe []struct {
		Name   string            `json:"name"`
		Kind   ColumnKind        `json:"kind"`
		Values []json.RawMessage `json:"values"`
	}
	if err := json.Unmarshal(colsRaw, &probe); err != nil || len(probe) == 0 {
		return nil, false, nil
	}
	for _, c := range probe {
		if c.Name == "" || !c.Kind.Valid() {
			return nil, false, nil
		}
	}

	tblName := overrideName
	if tblName == "" {
		if nr, okN := lookupOrderedField(topPairs, "name"); okN {
			_ = json.Unmarshal(nr, &tblName)
		}
	}
	var tblFmt string
	if fr, okF := lookupOrderedField(topPairs, "format"); okF {
		_ = json.Unmarshal(fr, &tblFmt)
	}

	if len(probe) > MaxTableColumns {
		return nil, true, fmt.Errorf("%w: columnar JSON column count %d exceeds %d", ErrInvalidValue, len(probe), MaxTableColumns)
	}
	rowCount := len(probe[0].Values)
	if rowCount > MaxTableRows {
		return nil, true, fmt.Errorf("%w: columnar JSON row count %d exceeds %d", ErrInvalidValue, rowCount, MaxTableRows)
	}
	if int64(rowCount)*int64(len(probe)) > MaxTableCells {
		return nil, true, fmt.Errorf("%w: columnar JSON cell count exceeds %d", ErrInvalidValue, MaxTableCells)
	}

	cols := make([]Column, len(probe))
	for i, pc := range probe {
		if len(pc.Values) != rowCount {
			return nil, true, fmt.Errorf("%w: column %q length %d != %d", ErrInvalidValue, pc.Name, len(pc.Values), rowCount)
		}
		col := Column{Name: pc.Name, Kind: pc.Kind}
		switch pc.Kind {
		case ColumnString:
			col.Strings = make([]string, rowCount)
		case ColumnNumber:
			col.Numbers = make([]float64, rowCount)
		case ColumnBool:
			col.Bools = make([]bool, rowCount)
		case ColumnTime:
			col.Times = make([]int64, rowCount)
		}
		for r, rawVal := range pc.Values {
			tv := bytes.TrimSpace(rawVal)
			if len(tv) == 0 || bytes.Equal(tv, []byte("null")) {
				if col.Nulls == nil {
					col.Nulls = make([]bool, rowCount)
				}
				col.Nulls[r] = true
				continue
			}
			switch pc.Kind {
			case ColumnString:
				var s string
				if err := json.Unmarshal(tv, &s); err != nil {
					return nil, true, fmt.Errorf("%w: column %q row %d: %v", ErrInvalidValue, pc.Name, r, err)
				}
				col.Strings[r] = s
			case ColumnNumber:
				var n float64
				if err := json.Unmarshal(tv, &n); err != nil {
					return nil, true, fmt.Errorf("%w: column %q row %d: %v", ErrInvalidValue, pc.Name, r, err)
				}
				col.Numbers[r] = n
			case ColumnBool:
				var b bool
				if err := json.Unmarshal(tv, &b); err != nil {
					return nil, true, fmt.Errorf("%w: column %q row %d: %v", ErrInvalidValue, pc.Name, r, err)
				}
				col.Bools[r] = b
			case ColumnTime:
				ms, err := decodeJSONTimeMillis(tv)
				if err != nil {
					return nil, true, fmt.Errorf("%w: column %q row %d: %v", ErrInvalidValue, pc.Name, r, err)
				}
				col.Times[r] = ms
			}
		}
		cols[i] = col
	}
	tbl, err := NewTable(tblName, tblFmt, cols)
	return tbl, true, err
}

func decodeJSONTimeMillis(raw []byte) (int64, error) {
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, err
		}
		ms, ok := parseTimestampMillis(strings.TrimSpace(s))
		if !ok {
			return 0, fmt.Errorf("invalid timestamp %q", s)
		}
		return ms, nil
	}
	var num float64
	if err := json.Unmarshal(raw, &num); err != nil || math.IsNaN(num) || math.IsInf(num, 0) {
		return 0, fmt.Errorf("invalid epoch milliseconds %q", string(raw))
	}
	return int64(math.Round(num)), nil
}

type jsonCell struct {
	present bool
	isNull  bool
	kind    ColumnKind
	str     string
	num     float64
	b       bool
	ts      int64
	rawText string
}

func parseRowArrayJSON(name string, raw []byte) (*Table, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidValue, err)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		return nil, fmt.Errorf("%w: expected JSON array", ErrInvalidValue)
	}

	var (
		colNames []string
		colIndex = make(map[string]int)
		rows     [][]jsonCell
	)

	for dec.More() {
		if len(rows)+1 > MaxTableRows {
			return nil, fmt.Errorf("%w: JSON row count exceeds %d", ErrInvalidValue, MaxTableRows)
		}
		var elemRaw json.RawMessage
		if err := dec.Decode(&elemRaw); err != nil {
			return nil, fmt.Errorf("%w: row %d: %v", ErrInvalidValue, len(rows), err)
		}
		trimmed := bytes.TrimSpace(elemRaw)
		if len(trimmed) == 0 {
			continue
		}
		if trimmed[0] != '{' {
			// Scalar element array -> single "value" column.
			cIdx, ok := colIndex["value"]
			if !ok {
				if len(colNames)+1 > MaxTableColumns {
					return nil, fmt.Errorf("%w: JSON column count exceeds %d", ErrInvalidValue, MaxTableColumns)
				}
				cIdx = len(colNames)
				colIndex["value"] = cIdx
				colNames = append(colNames, "value")
			}
			rowCells := make([]jsonCell, len(colNames))
			cell, cErr := classifyJSONScalar(trimmed)
			if cErr != nil {
				return nil, cErr
			}
			rowCells[cIdx] = cell
			rows = append(rows, rowCells)
			continue
		}

		pairs, pErr := decodeOrderedJSONObject(trimmed)
		if pErr != nil {
			return nil, pErr
		}
		for _, kv := range pairs {
			if kv.key == "" {
				continue
			}
			if _, exists := colIndex[kv.key]; !exists {
				if len(colNames)+1 > MaxTableColumns {
					return nil, fmt.Errorf("%w: JSON column count exceeds %d", ErrInvalidValue, MaxTableColumns)
				}
				colIndex[kv.key] = len(colNames)
				colNames = append(colNames, kv.key)
			}
		}
		if int64(len(rows)+1)*int64(max(1, len(colNames))) > MaxTableCells {
			return nil, fmt.Errorf("%w: JSON table cell count exceeds %d", ErrInvalidValue, MaxTableCells)
		}
		rowCells := make([]jsonCell, len(colNames))
		for _, kv := range pairs {
			cIdx, ok := colIndex[kv.key]
			if !ok {
				continue
			}
			cell, cErr := classifyJSONScalar(kv.raw)
			if cErr != nil {
				return nil, fmt.Errorf("field %q: %w", kv.key, cErr)
			}
			rowCells[cIdx] = cell
		}
		rows = append(rows, rowCells)
	}

	if len(colNames) == 0 {
		// Empty JSON array `[]`: construct a valid 0-row table with a placeholder column.
		return NewTable(name, "", []Column{{Name: "value", Kind: ColumnString, Strings: []string{}}})
	}

	numRows := len(rows)
	cols := make([]Column, len(colNames))
	for cIdx, cName := range colNames {
		cols[cIdx] = buildJSONColumn(cName, cIdx, rows, numRows)
	}
	return NewTable(name, "", cols)
}

func classifyJSONScalar(raw []byte) (jsonCell, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return jsonCell{present: true, isNull: true}, nil
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return jsonCell{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
		}
		if ts, ok := parseTimestampMillis(strings.TrimSpace(s)); ok {
			return jsonCell{present: true, kind: ColumnTime, ts: ts, str: s, rawText: s}, nil
		}
		return jsonCell{present: true, kind: ColumnString, str: s, rawText: s}, nil

	case 't', 'f':
		var b bool
		if err := json.Unmarshal(trimmed, &b); err != nil {
			return jsonCell{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
		}
		return jsonCell{present: true, kind: ColumnBool, b: b, rawText: strconv.FormatBool(b)}, nil

	case '{', '[':
		// Nested composite JSON values are compactly stringified rather than dropped.
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err != nil {
			return jsonCell{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
		}
		s := compact.String()
		return jsonCell{present: true, kind: ColumnString, str: s, rawText: s}, nil

	default:
		f, err := strconv.ParseFloat(string(trimmed), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return jsonCell{}, fmt.Errorf("%w: invalid JSON number %q", ErrInvalidValue, string(trimmed))
		}
		if f == 0 {
			f = 0
		}
		return jsonCell{present: true, kind: ColumnNumber, num: f, rawText: string(trimmed)}, nil
	}
}

func buildJSONColumn(name string, cIdx int, rows [][]jsonCell, numRows int) Column {
	var (
		seenTime   bool
		seenNum    bool
		seenBool   bool
		seenString bool
	)
	for _, row := range rows {
		if cIdx >= len(row) || !row[cIdx].present || row[cIdx].isNull {
			continue
		}
		switch row[cIdx].kind {
		case ColumnTime:
			seenTime = true
		case ColumnNumber:
			seenNum = true
		case ColumnBool:
			seenBool = true
		default:
			seenString = true
		}
	}

	// Homogeneous non-null types keep their native kind; mixed types widen to string.
	chosen := ColumnString
	typeCount := 0
	if seenTime {
		typeCount++
		chosen = ColumnTime
	}
	if seenNum {
		typeCount++
		chosen = ColumnNumber
	}
	if seenBool {
		typeCount++
		chosen = ColumnBool
	}
	if seenString {
		typeCount++
		chosen = ColumnString
	}
	if typeCount != 1 {
		chosen = ColumnString
	}

	col := Column{Name: name, Kind: chosen}
	switch chosen {
	case ColumnString:
		col.Strings = make([]string, numRows)
	case ColumnNumber:
		col.Numbers = make([]float64, numRows)
	case ColumnBool:
		col.Bools = make([]bool, numRows)
	case ColumnTime:
		col.Times = make([]int64, numRows)
	}

	for r, row := range rows {
		if cIdx >= len(row) || !row[cIdx].present || row[cIdx].isNull {
			if col.Nulls == nil {
				col.Nulls = make([]bool, numRows)
			}
			col.Nulls[r] = true
			continue
		}
		cell := row[cIdx]
		switch chosen {
		case ColumnString:
			col.Strings[r] = cell.rawText
		case ColumnNumber:
			col.Numbers[r] = cell.num
		case ColumnBool:
			col.Bools[r] = cell.b
		case ColumnTime:
			col.Times[r] = cell.ts
		}
	}
	return col
}

func writeJSONString(buf *bytes.Buffer, s string) {
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	b := bytes.TrimSuffix(tmp.Bytes(), []byte("\n"))
	buf.Write(b)
}
