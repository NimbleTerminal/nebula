// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// TableTransformID is the node type identifier for CSV/TSV/JSON-to-table normalization.
var TableTransformID = nodegraph.MustParseTypeID("transform/table@1")

// AggregateTransformID is the node type identifier for declarative tabular grouping & metrics.
var AggregateTransformID = nodegraph.MustParseTypeID("transform/aggregate@1")

// TableTransformDescriptor returns the NodeDescriptor for transform/table@1.
func TableTransformDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          TableTransformID,
			Description: "Parses CSV, TSV, JSON records, or scalar streams into a typed columnar table with optional column selection, sorting, and row limits.",
			Inlets: []nodegraph.PortDef{
				{Name: "in", Type: nodegraph.TypeAny, Required: true, Description: "CSV/TSV bytes/string, JSON array/envelope, scalar number, or table (hot)."},
				{Name: "limit", Type: nodegraph.TypeNumber, Description: "Dynamic row cap override 0..100000 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "table", Type: nodegraph.TypeTable, Description: "Normalized columnar table."},
				{Name: "json", Type: nodegraph.TypeJSON, Description: "Deterministic JSON array of row objects."},
				{Name: "rows", Type: nodegraph.TypeNumber, Description: "Row count of the emitted table."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "name",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional table name.",
				},
				{
					Name:        "format",
					Type:        nodegraph.ParamString,
					Default:     "auto",
					Enum:        []string{"auto", "csv", "tsv", "json"},
					Description: "Input parse format for bytes/string payloads.",
				},
				{
					Name:        "field",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional JSON envelope array key (e.g. stories, items, candles).",
				},
				{
					Name:        "columns",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional comma-separated column names to project in order.",
				},
				{
					Name:        "sort_by",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional column name to sort rows by.",
				},
				{
					Name:        "sort_desc",
					Type:        nodegraph.ParamBool,
					Default:     false,
					Description: "Sort descending when sort_by is set.",
				},
				{
					Name:        "limit",
					Type:        nodegraph.ParamInt,
					Default:     0,
					Min:         nodegraph.FloatBound(0),
					Max:         nodegraph.FloatBound(nebula.MaxTableRows),
					Description: "Maximum rows to emit (0 keeps all rows, or 64 rolling samples for scalar number streams).",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		Factory: newTableTransformNode,
	}
}

type tableTransformNode struct {
	name         string
	format       string
	field        string
	columns      []string
	sortBy       string
	sortDesc     bool
	defaultLimit int

	seqCounter uint64
	ringSeq    []float64
	ringVals   []float64
}

func newTableTransformNode(init nebula.NodeInit) (nebula.Node, error) {
	format := strings.ToLower(strings.TrimSpace(init.Params.String("format", "auto")))
	switch format {
	case "auto", "csv", "tsv", "json":
	default:
		return nil, fmt.Errorf("%w: unsupported format %q", nodegraph.ErrInvalidParam, format)
	}
	limit := int(init.Params.Int("limit", 0))
	if limit < 0 || limit > nebula.MaxTableRows {
		return nil, fmt.Errorf("%w: limit %d outside 0..%d", nodegraph.ErrInvalidParam, limit, nebula.MaxTableRows)
	}

	var cols []string
	if rawCols := strings.TrimSpace(init.Params.String("columns", "")); rawCols != "" {
		for _, part := range strings.Split(rawCols, ",") {
			if c := strings.TrimSpace(part); c != "" {
				cols = append(cols, c)
			}
		}
	}

	return &tableTransformNode{
		name:         strings.TrimSpace(init.Params.String("name", "")),
		format:       format,
		field:        strings.TrimSpace(init.Params.String("field", "")),
		columns:      cols,
		sortBy:       strings.TrimSpace(init.Params.String("sort_by", "")),
		sortDesc:     init.Params.Bool("sort_desc", false),
		defaultLimit: limit,
	}, nil
}

func (n *tableTransformNode) OnInput(
	ctx context.Context,
	_ string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	effLimit := n.defaultLimit
	if lv, ok := state.Get("limit"); ok {
		if f, okN := lv.Number(); okN && !math.IsNaN(f) && !math.IsInf(f, 0) {
			effLimit = max(0, min(nebula.MaxTableRows, int(math.Round(f))))
		}
	}

	var (
		tbl          *nebula.Table
		err          error
		fromRingVals bool
	)

	switch val.Type().Base {
	case nodegraph.BaseTable:
		srcTbl, ok := val.Table()
		if !ok || srcTbl == nil {
			return fmt.Errorf("%w: expected table payload", nebula.ErrInvalidValue)
		}
		if n.name != "" && n.name != srcTbl.Name() {
			tbl, err = nebula.NewTable(n.name, srcTbl.Format(), srcTbl.Columns())
		} else {
			tbl = srcTbl
		}

	case nodegraph.BaseJSON:
		raw, _ := val.JSON()
		tbl, err = nebula.ParseTableJSON(n.name, raw, n.field)

	case nodegraph.BaseBytes:
		raw, _ := val.Bytes()
		tbl, err = parseBytesAsTable(n.name, raw, n.format, n.field)

	case nodegraph.BaseString:
		s, _ := val.StringVal()
		tbl, err = parseBytesAsTable(n.name, []byte(s), n.format, n.field)

	case nodegraph.BaseNumber:
		num, _ := val.Number()
		window := effLimit
		if window <= 0 {
			window = 64
		}
		window = min(window, 4096)
		n.seqCounter++
		n.ringSeq = append(n.ringSeq, float64(n.seqCounter))
		n.ringVals = append(n.ringVals, num)
		if len(n.ringVals) > window {
			drop := len(n.ringVals) - window
			n.ringSeq = slices.Clone(n.ringSeq[drop:])
			n.ringVals = slices.Clone(n.ringVals[drop:])
		}
		effName := n.name
		if effName == "" {
			effName = "stream"
		}
		tbl, err = nebula.NewTable(effName, "", []nebula.Column{
			{Name: "seq", Kind: nebula.ColumnNumber, Numbers: n.ringSeq},
			{Name: "value", Kind: nebula.ColumnNumber, Numbers: n.ringVals},
		})
		fromRingVals = true

	default:
		return fmt.Errorf("%w: transform/table cannot ingest %s", nebula.ErrInvalidValue, val.Type())
	}
	if err != nil {
		return err
	}

	if len(n.columns) > 0 {
		tbl, err = tbl.SelectColumns(n.columns)
		if err != nil {
			return err
		}
	}
	if n.sortBy != "" {
		tbl, err = tbl.SortBy(n.sortBy, n.sortDesc)
		if err != nil {
			return err
		}
	}
	if effLimit > 0 && !fromRingVals && tbl.NumRows() > effLimit {
		tbl, err = tbl.SliceRows(0, effLimit)
		if err != nil {
			return err
		}
	}

	tblVal, err := nebula.TableValue(tbl)
	if err != nil {
		return err
	}
	rowsJSON, err := tbl.MarshalRowsJSON()
	if err != nil {
		return err
	}
	jsonVal, err := nebula.JSONValue(rowsJSON)
	if err != nil {
		return err
	}
	numVal, err := nebula.NumberValue(float64(tbl.NumRows()))
	if err != nil {
		return err
	}

	if err := out.Emit(ctx, "table", tblVal); err != nil {
		return err
	}
	if err := out.Emit(ctx, "json", jsonVal); err != nil {
		return err
	}
	return out.Emit(ctx, "rows", numVal)
}

func (n *tableTransformNode) Close() error { return nil }

func parseBytesAsTable(name string, raw []byte, format, field string) (*nebula.Table, error) {
	switch format {
	case "csv":
		return nebula.ParseTableCSV(name, raw, ',')
	case "tsv":
		return nebula.ParseTableCSV(name, raw, '\t')
	case "json":
		return nebula.ParseTableJSON(name, raw, field)
	default: // "auto"
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && (trimmed[0] == '[' || trimmed[0] == '{') && json.Valid(trimmed) {
			return nebula.ParseTableJSON(name, trimmed, field)
		}
		firstLine := trimmed
		if nl := bytes.IndexByte(trimmed, '\n'); nl >= 0 {
			firstLine = trimmed[:nl]
		}
		if bytes.ContainsRune(firstLine, '\t') && !bytes.ContainsRune(firstLine, ',') {
			return nebula.ParseTableCSV(name, raw, '\t')
		}
		return nebula.ParseTableCSV(name, raw, ',')
	}
}

// AggregateTransformDescriptor returns the NodeDescriptor for transform/aggregate@1.
func AggregateTransformDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          AggregateTransformID,
			Description: "Groups a table by an optional column and computes deterministic summary metrics (count, sum, mean, min, max).",
			Inlets: []nodegraph.PortDef{
				{Name: "table", Type: nodegraph.TypeTable, Required: true, Description: "Input table to aggregate (hot)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "table", Type: nodegraph.TypeTable, Description: "Aggregated summary table."},
				{Name: "json", Type: nodegraph.TypeJSON, Description: "Deterministic JSON array of aggregated rows."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "group_by",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional column name to group rows by (empty produces a single whole-table summary row).",
				},
				{
					Name:        "value",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Numeric column to aggregate (required for sum, mean, min, max).",
				},
				{
					Name:        "op",
					Type:        nodegraph.ParamString,
					Default:     "count",
					Enum:        []string{"count", "sum", "mean", "min", "max"},
					Description: "Aggregation reducer.",
				},
				{
					Name:        "as",
					Type:        nodegraph.ParamString,
					Default:     "",
					Description: "Optional output metric column name.",
				},
				{
					Name:        "sort_desc",
					Type:        nodegraph.ParamBool,
					Default:     true,
					Description: "Sort aggregated rows descending instead of ascending.",
				},
				{
					Name:        "sort_by_group",
					Type:        nodegraph.ParamBool,
					Default:     false,
					Description: "Sort by group key instead of aggregated metric value.",
				},
				{
					Name:        "limit",
					Type:        nodegraph.ParamInt,
					Default:     0,
					Min:         nodegraph.FloatBound(0),
					Max:         nodegraph.FloatBound(10000),
					Description: "Maximum aggregated groups to emit (0 keeps all).",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		Factory: newAggregateTransformNode,
	}
}

type aggregateTransformNode struct {
	groupBy     string
	valueCol    string
	op          string
	asName      string
	sortDesc    bool
	sortByGroup bool
	limit       int
}

func newAggregateTransformNode(init nebula.NodeInit) (nebula.Node, error) {
	op := strings.ToLower(strings.TrimSpace(init.Params.String("op", "count")))
	switch op {
	case "count", "sum", "mean", "min", "max":
	default:
		return nil, fmt.Errorf("%w: unsupported aggregate op %q", nodegraph.ErrInvalidParam, op)
	}
	valCol := strings.TrimSpace(init.Params.String("value", ""))
	if op != "count" && valCol == "" {
		return nil, fmt.Errorf("%w: aggregate op %q requires non-empty 'value' column parameter", nodegraph.ErrInvalidParam, op)
	}
	limit := int(init.Params.Int("limit", 0))
	if limit < 0 || limit > 10000 {
		return nil, fmt.Errorf("%w: limit %d outside 0..10000", nodegraph.ErrInvalidParam, limit)
	}
	return &aggregateTransformNode{
		groupBy:     strings.TrimSpace(init.Params.String("group_by", "")),
		valueCol:    valCol,
		op:          op,
		asName:      strings.TrimSpace(init.Params.String("as", "")),
		sortDesc:    init.Params.Bool("sort_desc", true),
		sortByGroup: init.Params.Bool("sort_by_group", false),
		limit:       limit,
	}, nil
}

type aggGroupKey struct {
	kind nebula.ColumnKind
	str  string
	num  float64
	b    bool
	ts   int64
}

func compareAggGroupKey(a, b aggGroupKey) int {
	switch a.kind {
	case nebula.ColumnNumber:
		return cmp.Compare(a.num, b.num)
	case nebula.ColumnBool:
		if a.b == b.b {
			return 0
		}
		if !a.b && b.b {
			return -1
		}
		return 1
	case nebula.ColumnTime:
		return cmp.Compare(a.ts, b.ts)
	default:
		return cmp.Compare(a.str, b.str)
	}
}

type aggBucket struct {
	key        aggGroupKey
	rowCount   int
	validCount int
	sum        float64
	minVal     float64
	maxVal     float64
	metric     float64
	metricNull bool
}

func (n *aggregateTransformNode) OnInput(
	ctx context.Context,
	_ string,
	val nebula.Value,
	_ nebula.InletState,
	out nebula.Emitter,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tbl, ok := val.Table()
	if !ok || tbl == nil {
		return fmt.Errorf("%w: transform/aggregate expected table input", nebula.ErrInvalidValue)
	}

	var (
		hasGroup bool
		gCol     nebula.Column
	)
	if n.groupBy != "" {
		var found bool
		gCol, found = tbl.ColumnByNameFold(n.groupBy)
		if !found {
			return fmt.Errorf("%w: unknown group_by column %q", nebula.ErrInvalidValue, n.groupBy)
		}
		hasGroup = true
	}

	var (
		hasVal bool
		vCol   nebula.Column
	)
	if n.valueCol != "" {
		var found bool
		vCol, found = tbl.ColumnByNameFold(n.valueCol)
		if !found {
			return fmt.Errorf("%w: unknown value column %q", nebula.ErrInvalidValue, n.valueCol)
		}
		if n.op != "count" && vCol.Kind != nebula.ColumnNumber {
			return fmt.Errorf("%w: aggregate op %q requires numeric column %q (got %s)", nebula.ErrInvalidValue, n.op, vCol.Name, vCol.Kind)
		}
		hasVal = true
	}

	metricName := n.asName
	if metricName == "" {
		if n.op == "count" {
			metricName = "count"
		} else {
			metricName = vCol.Name + "_" + n.op
		}
	}
	if hasGroup && metricName == gCol.Name {
		metricName = metricName + "_agg"
	}

	var (
		buckets []*aggBucket
		byKey   = make(map[aggGroupKey]*aggBucket)
	)
	if !hasGroup {
		b := &aggBucket{
			key:    aggGroupKey{kind: nebula.ColumnString, str: "all"},
			minVal: math.Inf(1),
			maxVal: math.Inf(-1),
		}
		buckets = append(buckets, b)
		byKey[b.key] = b
	}

	numRows := tbl.NumRows()
	for r := range numRows {
		var key aggGroupKey
		if !hasGroup {
			key = aggGroupKey{kind: nebula.ColumnString, str: "all"}
		} else {
			if gCol.IsNull(r) {
				continue
			}
			key.kind = gCol.Kind
			switch gCol.Kind {
			case nebula.ColumnString:
				key.str = gCol.Strings[r]
			case nebula.ColumnNumber:
				key.num = gCol.Numbers[r]
			case nebula.ColumnBool:
				key.b = gCol.Bools[r]
			case nebula.ColumnTime:
				key.ts = gCol.Times[r]
			}
		}

		b, exists := byKey[key]
		if !exists {
			b = &aggBucket{
				key:    key,
				minVal: math.Inf(1),
				maxVal: math.Inf(-1),
			}
			byKey[key] = b
			buckets = append(buckets, b)
		}
		b.rowCount++
		if hasVal && !vCol.IsNull(r) {
			b.validCount++
			if vCol.Kind == nebula.ColumnNumber {
				fv := vCol.Numbers[r]
				b.sum += fv
				if fv < b.minVal {
					b.minVal = fv
				}
				if fv > b.maxVal {
					b.maxVal = fv
				}
			}
		}
	}

	for _, b := range buckets {
		switch n.op {
		case "count":
			if hasVal {
				b.metric = float64(b.validCount)
			} else {
				b.metric = float64(b.rowCount)
			}
		case "sum":
			b.metric = b.sum
		case "mean":
			if b.validCount == 0 {
				b.metricNull = true
			} else {
				b.metric = b.sum / float64(b.validCount)
			}
		case "min":
			if b.validCount == 0 {
				b.metricNull = true
			} else {
				b.metric = b.minVal
			}
		case "max":
			if b.validCount == 0 {
				b.metricNull = true
			} else {
				b.metric = b.maxVal
			}
		}
	}

	// Deterministic sort (never depends on map order).
	slices.SortFunc(buckets, func(a, b *aggBucket) int {
		if n.sortByGroup {
			c := compareAggGroupKey(a.key, b.key)
			if n.sortDesc {
				return -c
			}
			return c
		}
		if a.metricNull != b.metricNull {
			if a.metricNull {
				return 1
			}
			return -1
		}
		if !a.metricNull {
			if c := cmp.Compare(a.metric, b.metric); c != 0 {
				if n.sortDesc {
					return -c
				}
				return c
			}
		}
		return compareAggGroupKey(a.key, b.key)
	})

	if n.limit > 0 && len(buckets) > n.limit {
		buckets = buckets[:n.limit]
	}

	outRows := len(buckets)
	groupColName := "group"
	groupKind := nebula.ColumnString
	if hasGroup {
		groupColName = gCol.Name
		groupKind = gCol.Kind
	}

	outGroupCol := nebula.Column{Name: groupColName, Kind: groupKind}
	switch groupKind {
	case nebula.ColumnString:
		outGroupCol.Strings = make([]string, outRows)
		for i, b := range buckets {
			outGroupCol.Strings[i] = b.key.str
		}
	case nebula.ColumnNumber:
		outGroupCol.Numbers = make([]float64, outRows)
		for i, b := range buckets {
			outGroupCol.Numbers[i] = b.key.num
		}
	case nebula.ColumnBool:
		outGroupCol.Bools = make([]bool, outRows)
		for i, b := range buckets {
			outGroupCol.Bools[i] = b.key.b
		}
	case nebula.ColumnTime:
		outGroupCol.Times = make([]int64, outRows)
		for i, b := range buckets {
			outGroupCol.Times[i] = b.key.ts
		}
	}

	outMetricCol := nebula.Column{
		Name:    metricName,
		Kind:    nebula.ColumnNumber,
		Numbers: make([]float64, outRows),
	}
	for i, b := range buckets {
		if b.metricNull {
			if outMetricCol.Nulls == nil {
				outMetricCol.Nulls = make([]bool, outRows)
			}
			outMetricCol.Nulls[i] = true
			continue
		}
		outMetricCol.Numbers[i] = b.metric
	}

	outName := tbl.Name()
	if outName == "" {
		outName = "summary"
	}
	aggTbl, err := nebula.NewTable(outName, "", []nebula.Column{outGroupCol, outMetricCol})
	if err != nil {
		return err
	}
	tblVal, err := nebula.TableValue(aggTbl)
	if err != nil {
		return err
	}
	rowsJSON, err := aggTbl.MarshalRowsJSON()
	if err != nil {
		return err
	}
	jsonVal, err := nebula.JSONValue(rowsJSON)
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "table", tblVal); err != nil {
		return err
	}
	return out.Emit(ctx, "json", jsonVal)
}

func (n *aggregateTransformNode) Close() error { return nil }
