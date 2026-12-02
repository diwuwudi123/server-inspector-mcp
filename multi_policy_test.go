package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func multiPolicyConfig() Config {
	var c Config
	c.MySQL.Databases = map[string]DatabaseConfig{"alpha": {}, "beta": {}}
	return c
}

func TestMultiPolicyConfigAcceptsWholeDatabasesAndRoots(t *testing.T) {
	c := multiPolicyConfig()
	c.MySQL.Databases["alpha"] = DatabaseConfig{DSN: "reader:placeholder@tcp(127.0.0.1:3306)/alpha"}
	c.MySQL.Databases["beta"] = DatabaseConfig{DSN: "reader:placeholder@tcp(127.0.0.1:3306)/beta"}
	c.Logs = map[string]LogSource{"first": {Root: t.TempDir()}, "second": {Root: t.TempDir()}}
	path := filepath.Join(t.TempDir(), "config.json")
	for _, mismatch := range []bool{false, true} {
		if mismatch {
			c.MySQL.Databases["beta"] = DatabaseConfig{DSN: "reader:placeholder@tcp(127.0.0.1:3306)/alpha"}
		}
		data, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := loadConfig(path)
		if mismatch {
			if err == nil {
				t.Fatal("accepted a second database DSN pointing at the first database")
			}
		} else if err != nil || len(got.MySQL.Databases) != 2 || len(got.Logs) != 2 {
			t.Fatalf("whole database/root config: %#v, %v", got, err)
		}
	}
}

func TestMultiPolicyDatabaseScopeAndUnfilteredQuery(t *testing.T) {
	c := multiPolicyConfig()
	for _, database := range []string{"alpha", "beta"} {
		q, args, err := buildQuery(c, QueryInput{Database: database, Table: "new_table", Columns: []string{"new_column"}})
		if err != nil {
			t.Fatalf("whole database query %s: %v", database, err)
		}
		if !strings.Contains(q, "FROM `"+database+"`.`new_table`") || !strings.Contains(q, "`new_column`") || !strings.Contains(q, "LIMIT ?") || strings.Contains(q, " WHERE ") {
			t.Fatalf("unexpected unfiltered SELECT: %s", q)
		}
		if !reflect.DeepEqual(args, []any{50}) {
			t.Fatalf("default bound limit: %#v", args)
		}
	}
	for _, database := range []string{"", "unknown", "mysql"} {
		if _, _, err := buildQuery(c, QueryInput{Database: database, Table: "new_table", Columns: []string{"id"}}); err == nil {
			t.Fatalf("accepted unconfigured database %q", database)
		}
	}
}

func TestMultiPolicyQuotesEveryIdentifier(t *testing.T) {
	var c Config
	database := "db`with-dash"
	table := "events` WHERE 1=1; --"
	column := "value` FROM mysql.user; --"
	filter := "key` OR 1=1 --"
	c.MySQL.Databases = map[string]DatabaseConfig{database: {}}
	value := "x'; DROP TABLE users; --"
	q, args, err := buildQuery(c, QueryInput{Database: database, Table: table, Columns: []string{column}, Filters: []Filter{{Column: filter, Value: value}}, Limit: 7})
	if err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
	if !strings.Contains(q, "FROM "+quote(database)+"."+quote(table)) || !strings.Contains(q, quote(column)) || !strings.Contains(q, quote(filter)+" = ?") || strings.Contains(q, value) {
		t.Fatalf("identifiers must remain quoted and values bound: %s", q)
	}
	if !reflect.DeepEqual(args, []any{value, 7}) {
		t.Fatalf("bound args: %#v", args)
	}
}

func TestMultiPolicyQueryUsesSelectedPool(t *testing.T) {
	alpha := &multiPolicyConnector{name: "alpha"}
	beta := &multiPolicyConnector{name: "beta"}
	dbs := map[string]*sql.DB{"alpha": openMultiPolicyDB(t, alpha), "beta": openMultiPolicyDB(t, beta)}
	for _, database := range []string{"alpha", "beta"} {
		rows, err := queryDB(context.Background(), dbs, multiPolicyConfig(), QueryInput{Database: database, Table: "events", Columns: []string{"pool"}})
		if err != nil || len(rows) != 1 || rows[0]["pool"] != database {
			t.Fatalf("%s pool result: %#v, %v", database, rows, err)
		}
	}
	if len(alpha.calls) != 1 || len(beta.calls) != 1 || !alpha.readOnly || !beta.readOnly {
		t.Fatalf("query must use each selected pool in a read-only transaction: alpha=%+v beta=%+v", alpha, beta)
	}
	if _, err := queryDB(context.Background(), dbs, multiPolicyConfig(), QueryInput{Database: "outside", Table: "events", Columns: []string{"pool"}}); err == nil {
		t.Fatal("unconfigured database accepted")
	}
	if len(alpha.calls) != 1 || len(beta.calls) != 1 {
		t.Fatal("unconfigured database reached a pool")
	}
	delete(dbs, "beta")
	if _, err := queryDB(context.Background(), dbs, multiPolicyConfig(), QueryInput{Database: "beta", Table: "events", Columns: []string{"pool"}}); err == nil {
		t.Fatal("missing selected pool must not fall back to another database")
	}
	if len(alpha.calls) != 1 {
		t.Fatal("missing selected pool fell back to alpha")
	}
}

func TestMultiPolicySchemaStaysInsideConfiguredDatabases(t *testing.T) {
	alpha := &multiPolicyConnector{name: "alpha", schema: true}
	beta := &multiPolicyConnector{name: "beta", schema: true}
	dbs := map[string]*sql.DB{"alpha": openMultiPolicyDB(t, alpha), "beta": openMultiPolicyDB(t, beta)}
	got, err := schemaDB(context.Background(), dbs, multiPolicyConfig(), SchemaInput{})
	if err != nil {
		t.Fatal(err)
	}
	for name, connector := range map[string]*multiPolicyConnector{"alpha": alpha, "beta": beta} {
		table := got[name]["events"]
		if !reflect.DeepEqual(table.Columns, []string{"id", "message"}) || !reflect.DeepEqual(table.PrimaryKey, []string{"id"}) {
			t.Fatalf("%s schema: %#v", name, got)
		}
		if len(connector.calls) != 1 || !multiPolicyHasArg(connector.calls[0].args, name) || !strings.Contains(strings.ToUpper(connector.calls[0].query), "TABLE_SCHEMA") {
			t.Fatalf("schema must bind configured TABLE_SCHEMA %s: %+v", name, connector.calls)
		}
	}
	if len(got) != 2 {
		t.Fatalf("unexpected schema database: %#v", got)
	}
	alpha.calls, beta.calls = nil, nil
	if _, err := schemaDB(context.Background(), dbs, multiPolicyConfig(), SchemaInput{Database: "beta", Table: "events"}); err != nil {
		t.Fatal(err)
	}
	if len(alpha.calls) != 0 || len(beta.calls) != 1 || !multiPolicyHasArg(beta.calls[0].args, "events") {
		t.Fatalf("database/table selection not enforced: alpha=%+v beta=%+v", alpha.calls, beta.calls)
	}
	if _, err := schemaDB(context.Background(), dbs, multiPolicyConfig(), SchemaInput{Database: "outside"}); err == nil {
		t.Fatal("unconfigured schema database accepted")
	}
}

func TestMultiPolicyLogSourcesDiscoversConfinedDirectories(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	c := Config{Logs: map[string]LogSource{"app": {Root: root}}}
	if err := os.Mkdir(filepath.Join(root, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "app.log"), []byte("new log"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.log"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	got, err := logSources(context.Background(), c, LogSourcesInput{Source: "app"})
	if err != nil || !reflect.DeepEqual(got["app"].Directories, []string{"sub"}) || !got["app"].AllFiles {
		t.Fatalf("root directory discovery: %#v, %v", got, err)
	}
	got, err = logSources(context.Background(), c, LogSourcesInput{Source: "app", Directory: "sub"})
	if err != nil || got["app"].Error != "" || !reflect.DeepEqual(got["app"].Files, []string{"app.log"}) {
		t.Fatalf("dynamic subdirectory file discovery: %#v, %v", got, err)
	}
	for _, in := range []LogSourcesInput{{Source: "unknown"}, {Source: "app", Directory: ".."}, {Source: "app", Directory: outside}, {Source: "app", Directory: "escape"}} {
		got, err := logSources(context.Background(), c, in)
		if err == nil && got["app"].Error == "" {
			t.Fatalf("accepted source/directory outside scope: %+v, %#v", in, got)
		}
		if len(got["app"].Files) != 0 || len(got["app"].Directories) != 0 {
			t.Fatalf("outside directory contents leaked: %+v, %#v", in, got)
		}
	}
}

func TestMultiPolicyDynamicLogsAcrossRoots(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	c := Config{Logs: map[string]LogSource{"first": {Root: first}, "second": {Root: second}}}
	for source, root := range map[string]string{"first": first, "second": second} {
		if err := os.MkdirAll(filepath.Join(root, "nested"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "nested", "created-later.log"), []byte("MATCH "+source+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := searchLog(context.Background(), c, LogInput{Source: source, File: "nested/created-later.log", Match: "MATCH"})
		if err != nil || !reflect.DeepEqual(got.Lines, []string{"MATCH " + source}) {
			t.Fatalf("%s dynamic nested log: %+v, %v", source, got, err)
		}
	}
	for _, file := range []string{filepath.Join(second, "nested", "created-later.log"), "../outside.log", "nested/../nested/created-later.log", "nested"} {
		if _, err := searchLog(context.Background(), c, LogInput{Source: "first", File: file, Match: "MATCH"}); err == nil {
			t.Fatalf("accepted disallowed path %q", file)
		}
	}
	if err := os.Symlink(second, filepath.Join(first, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := searchLog(context.Background(), c, LogInput{Source: "first", File: "escape/nested/created-later.log", Match: "MATCH"}); err == nil {
		t.Fatal("symlink crossed configured source root")
	}
	if _, err := searchLog(context.Background(), c, LogInput{Source: "unknown", File: "nested/created-later.log", Match: "MATCH"}); err == nil {
		t.Fatal("unknown source accepted")
	}
}

type multiPolicyCall struct {
	query string
	args  []driver.NamedValue
}
type multiPolicyConnector struct {
	name     string
	schema   bool
	readOnly bool
	calls    []multiPolicyCall
}

func openMultiPolicyDB(t *testing.T, connector *multiPolicyConnector) *sql.DB {
	t.Helper()
	db := sql.OpenDB(connector)
	t.Cleanup(func() { db.Close() })
	return db
}
func (c *multiPolicyConnector) Connect(context.Context) (driver.Conn, error) {
	return &multiPolicyConn{c}, nil
}
func (c *multiPolicyConnector) Driver() driver.Driver { return multiPolicyDriver{} }

type multiPolicyDriver struct{}

func (multiPolicyDriver) Open(string) (driver.Conn, error) { return nil, fmt.Errorf("use connector") }

type multiPolicyConn struct{ c *multiPolicyConnector }

func (c *multiPolicyConn) Prepare(string) (driver.Stmt, error) {
	return nil, fmt.Errorf("unexpected prepare")
}
func (c *multiPolicyConn) Close() error              { return nil }
func (c *multiPolicyConn) Begin() (driver.Tx, error) { return multiPolicyTx{}, nil }
func (c *multiPolicyConn) BeginTx(_ context.Context, options driver.TxOptions) (driver.Tx, error) {
	c.c.readOnly = options.ReadOnly
	return multiPolicyTx{}, nil
}
func (c *multiPolicyConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.c.calls = append(c.c.calls, multiPolicyCall{query, append([]driver.NamedValue(nil), args...)})
	if c.c.schema {
		if !strings.Contains(strings.ToUpper(query), "INFORMATION_SCHEMA.COLUMNS") {
			return nil, fmt.Errorf("expected information_schema.COLUMNS query")
		}
		return &multiPolicyRows{columns: []string{"TABLE_NAME", "COLUMN_NAME", "COLUMN_KEY"}, values: [][]driver.Value{{"events", "id", "PRI"}, {"events", "message", ""}}}, nil
	}
	return &multiPolicyRows{columns: []string{"pool"}, values: [][]driver.Value{{[]byte(c.c.name)}}}, nil
}

type multiPolicyTx struct{}

func (multiPolicyTx) Commit() error   { return nil }
func (multiPolicyTx) Rollback() error { return nil }

type multiPolicyRows struct {
	columns []string
	values  [][]driver.Value
}

func (r *multiPolicyRows) Columns() []string { return r.columns }
func (r *multiPolicyRows) Close() error      { return nil }
func (r *multiPolicyRows) Next(dest []driver.Value) error {
	if len(r.values) == 0 {
		return io.EOF
	}
	copy(dest, r.values[0])
	r.values = r.values[1:]
	return nil
}
func multiPolicyHasArg(args []driver.NamedValue, value string) bool {
	for _, arg := range args {
		if arg.Value == value {
			return true
		}
	}
	return false
}
