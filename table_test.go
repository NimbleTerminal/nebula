// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	_ "embed"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

//go:embed testdata/testprobe.wasm.gz
var tableTestProbeWASMGZ []byte

func TestTableImmutabilityAndOperations(t *testing.T) {
	names := []string{"alpha", "beta", "gamma"}
	scores := []float64{10.5, 42.0, 25.0}
	nulls := []bool{false, false, true}

	tbl, err := NewTable("demo", "metrics", []Column{
		{Name: "label", Kind: ColumnString, Strings: names},
		{Name: "score", Kind: ColumnNumber, Numbers: scores, Nulls: nulls},
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}

	// Mutating caller slices must not affect Table.
	names[0] = "MUTATED"
	scores[0] = -999
	nulls[2] = false

	labelCol, ok := tbl.ColumnByName("label")
	if !ok || labelCol.Strings[0] != "alpha" {
		t.Fatalf("expected immutable label[0]='alpha', got %+v", labelCol)
	}
	labelCol.Strings[0] = "MUTATED_GETTER"
	again, _ := tbl.ColumnAt(0)
	if again.Strings[0] != "alpha" {
		t.Fatalf("expected defensive copy on ColumnByName/ColumnAt, got %q", again.Strings[0])
	}

	scoreCol, ok := tbl.ColumnByNameFold("SCORE")
	if !ok || !scoreCol.IsNull(2) || scoreCol.Numbers[2] != 0 {
		t.Fatalf("expected canonicalized null score[2], got %+v", scoreCol)
	}

	val, err := TableValue(tbl)
	if err != nil {
		t.Fatalf("TableValue: %v", err)
	}
	if !val.Valid() || val.Type().String() != "table<metrics>" {
		t.Fatalf("unexpected TableValue type/validity: %v (%s)", val.Valid(), val.Type())
	}
	if gotSummary := val.Summary(); gotSummary != `table<metrics>(name="demo", 2cx3r)` {
		t.Fatalf("unexpected Summary(): %s", gotSummary)
	}

	// Sort descending: non-nulls sorted desc (42.0, 10.5), null always last.
	sorted, err := tbl.SortBy("score", true)
	if err != nil {
		t.Fatalf("SortBy: %v", err)
	}
	sortedLabels, _ := sorted.ColumnByName("label")
	if !slices.Equal(sortedLabels.Strings, []string{"beta", "alpha", "gamma"}) {
		t.Fatalf("unexpected sorted order: %v", sortedLabels.Strings)
	}

	sliced, err := sorted.SliceRows(0, 2)
	if err != nil {
		t.Fatalf("SliceRows: %v", err)
	}
	if sliced.NumRows() != 2 {
		t.Fatalf("expected 2 rows after SliceRows, got %d", sliced.NumRows())
	}

	proj, err := sliced.SelectColumns([]string{"score", "label"})
	if err != nil {
		t.Fatalf("SelectColumns: %v", err)
	}
	if !slices.Equal(proj.ColumnNames(), []string{"score", "label"}) {
		t.Fatalf("unexpected projected columns: %v", proj.ColumnNames())
	}
}

func TestParseTableCSVAndJSONDeterministic(t *testing.T) {
	csvRaw := "\xef\xbb\xbftime,symbol,close,active\n" +
		"2026-11-10T00:00:00Z,NEB,101.25,true\n" +
		"2026-11-11T00:00:00Z,NEB,NA,false\n" +
		"2026-11-12T00:00:00Z,NEB,108.50,true\n"

	tbl, err := ParseTableCSV("candles", []byte(csvRaw), ',')
	if err != nil {
		t.Fatalf("ParseTableCSV: %v", err)
	}
	if tbl.NumRows() != 3 || tbl.NumCols() != 4 {
		t.Fatalf("unexpected CSV shape %dc x %dr", tbl.NumCols(), tbl.NumRows())
	}
	tCol, _ := tbl.ColumnByName("time")
	cCol, _ := tbl.ColumnByName("close")
	aCol, _ := tbl.ColumnByName("active")
	if tCol.Kind != ColumnTime || cCol.Kind != ColumnNumber || aCol.Kind != ColumnBool {
		t.Fatalf("unexpected inferred kinds: time=%s close=%s active=%s", tCol.Kind, cCol.Kind, aCol.Kind)
	}
	if !cCol.IsNull(1) || cCol.Numbers[0] != 101.25 || cCol.Numbers[2] != 108.5 {
		t.Fatalf("unexpected close column values: %+v", cCol)
	}

	// Marshal to columnar JSON and round-trip losslessly.
	colJSON, err := tbl.MarshalColumnarJSON()
	if err != nil {
		t.Fatalf("MarshalColumnarJSON: %v", err)
	}
	rtTbl, err := ParseTableJSON("", colJSON, "")
	if err != nil {
		t.Fatalf("ParseTableJSON(columnar): %v", err)
	}
	rowsJSON1, err := tbl.MarshalRowsJSON()
	if err != nil {
		t.Fatalf("MarshalRowsJSON(1): %v", err)
	}
	rowsJSON2, err := rtTbl.MarshalRowsJSON()
	if err != nil {
		t.Fatalf("MarshalRowsJSON(2): %v", err)
	}
	if string(rowsJSON1) != string(rowsJSON2) {
		t.Fatalf("columnar round-trip mismatch:\n1: %s\n2: %s", rowsJSON1, rowsJSON2)
	}

	// Row-array JSON must preserve deterministic first-seen lexical key order across runs.
	envelope := `{"stories":[{"z_key":"first","a_key":10},{"b_key":true,"a_key":20,"z_key":"second"}]}`
	jTbl, err := ParseTableJSON("", []byte(envelope), "stories")
	if err != nil {
		t.Fatalf("ParseTableJSON(envelope): %v", err)
	}
	if !slices.Equal(jTbl.ColumnNames(), []string{"z_key", "a_key", "b_key"}) {
		t.Fatalf("expected deterministic lexical key order [z_key a_key b_key], got %v", jTbl.ColumnNames())
	}
	bCol, _ := jTbl.ColumnByName("b_key")
	if !bCol.IsNull(0) || !bCol.Bools[1] {
		t.Fatalf("expected missing row[0].b_key to be null and row[1].b_key=true, got %+v", bCol)
	}
}

func TestTableRejections(t *testing.T) {
	badCases := []struct {
		name string
		fn   func() error
	}{
		{
			name: "empty_columns",
			fn: func() error {
				_, err := NewTable("x", "", nil)
				return err
			},
		},
		{
			name: "duplicate_column",
			fn: func() error {
				_, err := NewTable("x", "", []Column{
					{Name: "dup", Kind: ColumnNumber, Numbers: []float64{1}},
					{Name: "dup", Kind: ColumnNumber, Numbers: []float64{2}},
				})
				return err
			},
		},
		{
			name: "nan_number",
			fn: func() error {
				_, err := NewTable("x", "", []Column{
					{Name: "v", Kind: ColumnNumber, Numbers: []float64{math.NaN()}},
				})
				return err
			},
		},
		{
			name: "invalid_utf8_cell",
			fn: func() error {
				_, err := NewTable("x", "", []Column{
					{Name: "s", Kind: ColumnString, Strings: []string{string([]byte{0xff, 0xfe})}},
				})
				return err
			},
		},
		{
			name: "ragged_length",
			fn: func() error {
				_, err := NewTable("x", "", []Column{
					{Name: "a", Kind: ColumnNumber, Numbers: []float64{1, 2}},
					{Name: "b", Kind: ColumnNumber, Numbers: []float64{1}},
				})
				return err
			},
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.fn(); !errors.Is(err, ErrInvalidValue) {
				t.Fatalf("expected ErrInvalidValue, got %v", err)
			}
		})
	}
}

func TestWASMTablePassthroughRoundTrip(t *testing.T) {
	wasmRaw, err := DecompressGzipWASM(tableTestProbeWASMGZ)
	if err != nil {
		t.Fatalf("DecompressGzipWASM: %v", err)
	}

	var (
		mu       sync.Mutex
		captured []Value
	)

	cat := NewCatalog()
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("source/emit@1"),
			Outlets: []nodegraph.PortDef{
				{Name: "tbl", Type: nodegraph.TypeTable},
			},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) { return noopNode{}, nil },
	})
	cat.MustRegister(NewWASMNodeDescriptor(
		nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("wasm/test.table@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "in", Type: nodegraph.TypeTable, Required: true},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "tbl", Type: nodegraph.TypeTable},
			},
			Params: []nodegraph.ParamDef{
				{Name: "action", Type: nodegraph.ParamString, Default: "table_passthrough"},
			},
			Backends: []string{BackendName},
		},
		WASMModuleConfig{
			Name:      "wasm/test.table@1",
			WASMBytes: wasmRaw,
		},
	))
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID: nodegraph.MustParseTypeID("surface/sink@1"),
			Inlets: []nodegraph.PortDef{
				{Name: "in", Type: nodegraph.TypeTable, Required: true},
			},
			Backends: []string{BackendName},
		},
		Factory: func(NodeInit) (Node, error) {
			return sinkFuncNode(func(_ context.Context, _ string, val Value, _ InletState, _ Emitter) error {
				mu.Lock()
				captured = append(captured, val)
				mu.Unlock()
				return nil
			}), nil
		},
	})

	const yamlSpec = `version: 1
name: wasm-table-roundtrip
nodes:
  src:
    type: source/emit@1
  guest:
    type: wasm/test.table@1
    params:
      action: table_passthrough
  sink:
    type: surface/sink@1
edges:
  - from: src.tbl
    to: guest.in
  - from: guest.tbl
    to: sink.in
`
	spec, err := nodegraph.ParseYAML([]byte(yamlSpec))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}

	eng, err := NewEngine(spec, cat, EngineOptions{
		Clock: NewManualClock(time.Time{}),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(init): %v", err)
	}

	srcTbl, err := ParseTableCSV("market", []byte("time,symbol,price\n2026-11-12T10:00:00Z,NEB,142.75\n2026-11-12T11:00:00Z,NT,NA\n"), ',')
	if err != nil {
		t.Fatalf("ParseTableCSV: %v", err)
	}
	tv, err := TableValue(srcTbl)
	if err != nil {
		t.Fatalf("TableValue: %v", err)
	}
	if err := eng.Inject(ctx, "src", "tbl", tv); err != nil {
		t.Fatalf("Inject: %v", err)
	}
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(after inject): %v", err)
	}

	cancel()
	if runErr := <-done; runErr != nil && !errors.Is(runErr, context.Canceled) {
		t.Fatalf("eng.Run: %v", runErr)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("expected 1 table at sink, got %d", len(captured))
	}
	gotTbl, ok := captured[0].Table()
	if !ok || gotTbl == nil {
		t.Fatalf("expected Table value, got %s", captured[0].Summary())
	}
	gotJSON, err := gotTbl.MarshalRowsJSON()
	if err != nil {
		t.Fatalf("MarshalRowsJSON: %v", err)
	}
	wantJSON, _ := srcTbl.MarshalRowsJSON()
	if string(gotJSON) != string(wantJSON) || !strings.Contains(string(gotJSON), `"price":142.75`) {
		t.Fatalf("WASM table round-trip mismatch:\ngot:  %s\nwant: %s", gotJSON, wantJSON)
	}
}

type sinkFuncNode func(context.Context, string, Value, InletState, Emitter) error

func (f sinkFuncNode) OnInput(ctx context.Context, inlet string, val Value, state InletState, out Emitter) error {
	return f(ctx, inlet, val, state, out)
}

func (f sinkFuncNode) Close() error { return nil }
