package main

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

type Filter struct {
	Column string `json:"column"`
	Value  string `json:"value"`
}
type QueryInput struct {
	Database string   `json:"database"`
	Table    string   `json:"table"`
	Columns  []string `json:"columns"`
	Filters  []Filter `json:"filters,omitempty"`
	Limit    int      `json:"limit,omitempty"`
}

type SchemaInput struct {
	Database string `json:"database,omitempty"`
	Table    string `json:"table,omitempty"`
}

// Quote each identifier as one MySQL identifier, never as a SQL expression or qualified path.
func quoteIdentifier(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

func buildQuery(c Config, in QueryInput) (string, []any, error) {
	database, ok := databaseConfigs(c)[in.Database]
	if !ok {
		return "", nil, fmt.Errorf("database not allowed")
	}
	t, listed := database.Tables[in.Table]
	if !validIdentifier(in.Table) || (len(database.Tables) > 0 && !listed) {
		return "", nil, fmt.Errorf("table not allowed")
	}
	if len(in.Columns) == 0 || len(in.Columns) > 20 || len(in.Filters) > 8 {
		return "", nil, fmt.Errorf("require 1..20 columns and at most 8 equality filters")
	}
	if in.Limit == 0 {
		in.Limit = 50
	}
	if in.Limit < 1 || in.Limit > 200 {
		return "", nil, fmt.Errorf("limit must be 1..200")
	}
	cols := []string{}
	where := []string{}
	args := []any{}
	for _, v := range in.Columns {
		if !validIdentifier(v) || (listed && !slices.Contains(t.Columns, v)) {
			return "", nil, fmt.Errorf("column not allowed")
		}
		cols = append(cols, quoteIdentifier(v))
	}
	for _, f := range in.Filters {
		if !validIdentifier(f.Column) || (listed && !slices.Contains(t.Columns, f.Column)) || len(f.Value) > 1024 {
			return "", nil, fmt.Errorf("filter not allowed")
		}
		where = append(where, quoteIdentifier(f.Column)+" = ?")
		args = append(args, f.Value)
	}
	args = append(args, in.Limit)
	q := "SELECT /*+ MAX_EXECUTION_TIME(5000) */ " + strings.Join(cols, ",") + " FROM " + quoteIdentifier(in.Database) + "." + quoteIdentifier(in.Table)
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	if listed && t.OrderBy != "" {
		q += " ORDER BY " + quoteIdentifier(t.OrderBy) + " DESC"
	}
	return q + " LIMIT ?", args, nil
}

// Query only the pool belonging to the exact configured database; MySQL resolves real table/column names.
func queryDB(ctx context.Context, dbs map[string]*sql.DB, c Config, in QueryInput) ([]map[string]any, error) {
	q, args, e := buildQuery(c, in)
	if e != nil {
		return nil, e
	}
	db := dbs[in.Database]
	if db == nil {
		return nil, fmt.Errorf("database not configured")
	}
	tx, e := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if e != nil {
		return nil, fmt.Errorf("database unavailable")
	}
	defer tx.Rollback()
	rows, e := tx.QueryContext(ctx, q, args...)
	if e != nil {
		return nil, fmt.Errorf("query failed")
	}
	defer rows.Close()
	out := []map[string]any{}
	total := 0
	for rows.Next() {
		values := make([]any, len(in.Columns))
		ptr := make([]any, len(values))
		for i := range values {
			ptr[i] = &values[i]
		}
		if e = rows.Scan(ptr...); e != nil {
			return nil, fmt.Errorf("scan failed")
		}
		row := map[string]any{}
		for i, v := range values {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			total += len(fmt.Sprint(v))
			row[in.Columns[i]] = v
		}
		if total > responseBytes/4 {
			return nil, fmt.Errorf("result too large; narrow filters")
		}
		out = append(out, row)
	}
	if rows.Err() != nil {
		return nil, fmt.Errorf("query interrupted")
	}
	return out, nil
}

// Discover actual column and primary-key metadata, narrowed by legacy table/column policies when present.
func schemaDB(ctx context.Context, dbs map[string]*sql.DB, c Config, in SchemaInput) (map[string]map[string]Table, error) {
	policies := databaseConfigs(c)
	if in.Database != "" {
		policy, ok := policies[in.Database]
		if !ok {
			return nil, fmt.Errorf("database not allowed")
		}
		policies = map[string]DatabaseConfig{in.Database: policy}
	}
	out := map[string]map[string]Table{}
	for name, policy := range policies {
		if in.Table != "" && len(policy.Tables) > 0 {
			if _, ok := policy.Tables[in.Table]; !ok {
				return nil, fmt.Errorf("table not allowed")
			}
		}
		db := dbs[name]
		if db == nil {
			return nil, fmt.Errorf("database not configured")
		}
		q := "SELECT TABLE_NAME,COLUMN_NAME,COLUMN_KEY FROM information_schema.COLUMNS WHERE BINARY TABLE_SCHEMA = ?"
		args := []any{name}
		if in.Table != "" {
			q += " AND BINARY TABLE_NAME = ?"
			args = append(args, in.Table)
		}
		rows, err := db.QueryContext(ctx, q+" ORDER BY TABLE_NAME,ORDINAL_POSITION", args...)
		if err != nil {
			return nil, fmt.Errorf("schema query failed")
		}
		tables := map[string]Table{}
		for rows.Next() {
			var table, column, key string
			if err := rows.Scan(&table, &column, &key); err != nil {
				rows.Close()
				return nil, fmt.Errorf("schema scan failed")
			}
			allowed, listed := policy.Tables[table]
			if len(policy.Tables) > 0 && (!listed || !slices.Contains(allowed.Columns, column)) {
				continue
			}
			t := tables[table]
			t.Columns = append(t.Columns, column)
			if key == "PRI" {
				t.PrimaryKey = append(t.PrimaryKey, column)
			}
			t.OrderBy = allowed.OrderBy
			tables[table] = t
			// Stop large catalog responses before accumulating an unbounded schema in memory.
			out[name] = tables
			if size, err := responseSize(out); err != nil || size > responseBytes {
				rows.Close()
				return nil, fmt.Errorf("schema too large; specify database and table")
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("schema query interrupted")
		}
		out[name] = tables
	}
	return out, nil
}
