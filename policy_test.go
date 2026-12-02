package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testPolicy() Config {
	var c Config
	c.MySQL.Database = "appdb"
	c.MySQL.DSN = "reader:placeholder@tcp(127.0.0.1:3306)/appdb?timeout=3s&readTimeout=5s&tls=true"
	c.MySQL.Tables = map[string]Table{"orders": {Columns: []string{"id", "status"}, OrderBy: "id"}}
	return c
}
func validQuery() QueryInput {
	return QueryInput{Database: "appdb", Table: "orders", Columns: []string{"id"}, Filters: []Filter{{Column: "status", Value: "ok"}}}
}

func TestConfiguredDatabaseAndSQLGrammar(t *testing.T) {
	c := testPolicy()
	in := validQuery()
	q, _, e := buildQuery(c, in)
	if e != nil || !strings.Contains(q, "FROM `appdb`.`orders`") {
		t.Fatalf("%s %v", q, e)
	}
	cases := map[string]QueryInput{}
	for _, db := range []string{"", "otherdb", "mysql", "appdb; DROP DATABASE appdb"} {
		v := validQuery()
		v.Database = db
		cases["database/"+db] = v
	}
	for _, table := range []string{"other_table", "otherdb.orders", "orders; DELETE FROM orders"} {
		v := validQuery()
		v.Table = table
		cases["table/"+table] = v
	}
	for _, col := range []string{"password", "*", "SLEEP(5)", "id INTO OUTFILE '/tmp/x'", "id FOR UPDATE", "id; INSERT INTO orders VALUES (1)"} {
		v := validQuery()
		v.Columns = []string{col}
		cases["projection/"+col] = v
	}
	v := validQuery()
	v.Filters[0].Column = "password"
	cases["filter forbidden column"] = v
	for name, v := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, e := buildQuery(c, v); e == nil {
				t.Fatal("forbidden input accepted")
			}
		})
	}
	for _, payload := range []string{"UPDATE orders SET status='x'", "DELETE FROM orders", "INSERT INTO orders VALUES(1)", "DROP TABLE orders", "SELECT SLEEP(5)", "x'; SELECT * INTO OUTFILE '/tmp/x' FROM orders; --"} {
		v := validQuery()
		v.Filters[0].Value = payload
		sql, args, e := buildQuery(c, v)
		if e != nil || strings.Contains(sql, payload) || args[0] != payload {
			t.Fatal("value must remain a bound literal", e)
		}
	}
}

func TestConfigPolicy(t *testing.T) {
	valid := testPolicy()
	cases := map[string]Config{"valid": valid, "logs only": {Logs: map[string]LogSource{"app": {Root: "/REPLACE/logs", Files: []string{"app.log"}}}}}
	for _, option := range []string{"multiStatements=true", "interpolateParams=true", "allowAllFiles=true", "sql_mode=ANSI"} {
		v := testPolicy()
		v.MySQL.DSN += "&" + option
		cases[option] = v
	}
	v := testPolicy()
	v.MySQL.Database = "otherdb"
	cases["DSN mismatch"] = v
	v = testPolicy()
	v.MySQL.Database = "appdb.other"
	cases["invalid db"] = v
	v = testPolicy()
	v.MySQL.Tables = map[string]Table{"orders\x00": {Columns: []string{"id"}, OrderBy: "id"}}
	cases["invalid table"] = v
	v = testPolicy()
	v.MySQL.Tables = map[string]Table{"orders": {Columns: []string{"id", "invalid\x00"}, OrderBy: "id"}}
	cases["invalid column"] = v
	v = testPolicy()
	v.MySQL.Tables = map[string]Table{"orders": {Columns: []string{"id"}, OrderBy: "password"}}
	cases["invalid sort"] = v
	v = testPolicy()
	v.Logs = map[string]LogSource{"app": {Root: "relative", Files: []string{"app.log"}}}
	cases["relative root"] = v
	v = testPolicy()
	v.Logs = map[string]LogSource{"app": {Root: "/tmp", Files: []string{"../secret"}}}
	cases["file escape"] = v
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			b, e := json.Marshal(c)
			if e != nil {
				t.Fatal(e)
			}
			path := filepath.Join(t.TempDir(), "config.json")
			if e = os.WriteFile(path, b, 0600); e != nil {
				t.Fatal(e)
			}
			_, e = loadConfig(path)
			wantOK := name == "valid" || name == "logs only"
			if (e == nil) != wantOK {
				t.Fatalf("accepted=%t want=%t err=%v", e == nil, wantOK, e)
			}
		})
	}
}

func TestMCPRejectsWriteAndRawSQLInputs(t *testing.T) {
	ctx := context.Background()
	c := testPolicy()
	s := mcp.NewServer(&mcp.Implementation{Name: "policy-test", Version: "1"}, nil)
	calls := 0
	add(s, "table_query", "structured SELECT only", make(chan struct{}, 1), func(_ context.Context, in QueryInput) (map[string]string, error) {
		calls++
		_, _, e := buildQuery(c, in)
		return map[string]string{"status": "validated"}, e
	})
	a, b := mcp.NewInMemoryTransports()
	ss, e := s.Connect(ctx, a, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer ss.Close()
	cl := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "1"}, nil)
	cs, e := cl.Connect(ctx, b, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer cs.Close()
	for _, key := range []string{"sql", "operation", "command", "dsn", "schema", "order_by"} {
		t.Run(key, func(t *testing.T) {
			args := map[string]any{"database": "appdb", "table": "orders", "columns": []string{"id"}, "filters": []map[string]string{{"column": "id", "value": "1"}}, key: "DELETE FROM orders"}
			before := calls
			result, e := cs.CallTool(ctx, &mcp.CallToolParams{Name: "table_query", Arguments: args})
			if e == nil && (result == nil || !result.IsError) {
				t.Fatal("unexpected field accepted")
			}
			if calls != before {
				t.Fatal("invalid input reached query handler")
			}
		})
	}
	for _, tool := range []string{"update", "delete", "insert", "exec_sql", "shell"} {
		result, e := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: map[string]any{}})
		if e == nil && (result == nil || !result.IsError) {
			t.Fatal("write/command tool exists", tool)
		}
	}
}
