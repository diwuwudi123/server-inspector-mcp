package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
)

type LogSource struct {
	Root        string   `json:"root"`
	Description string   `json:"description,omitempty"`
	Files       []string `json:"files,omitempty"`
}
type ProjectConfig struct {
	Description string               `json:"description,omitempty"`
	Logs        map[string]LogSource `json:"logs"`
}

type Table struct {
	Columns    []string `json:"columns"`
	OrderBy    string   `json:"order_by"`
	PrimaryKey []string `json:"primary_key,omitempty"`
}
type DatabaseConfig struct {
	DSN    string           `json:"dsn"`
	Tables map[string]Table `json:"tables,omitempty"`
}
type Config struct {
	HTTP     HTTPConfig               `json:"http,omitempty"`
	Logs     map[string]LogSource     `json:"logs,omitempty"`
	Projects map[string]ProjectConfig `json:"projects,omitempty"`
	MySQL    struct {
		Database  string                    `json:"database"`
		DSN       string                    `json:"dsn"`
		Tables    map[string]Table          `json:"tables"`
		Databases map[string]DatabaseConfig `json:"databases,omitempty"`
	} `json:"mysql"`
}

// Database names are matched exactly; quoting supports legal MySQL names beyond ASCII identifiers.
func validIdentifier(name string) bool {
	return name != "" && !strings.ContainsRune(name, 0) && utf8.ValidString(name)
}

// Keep old single-database configurations usable without mutating shared config maps.
func databaseConfigs(c Config) map[string]DatabaseConfig {
	out := make(map[string]DatabaseConfig, len(c.MySQL.Databases)+1)
	for name, database := range c.MySQL.Databases {
		out[name] = database
	}
	if c.MySQL.Database != "" {
		out[c.MySQL.Database] = DatabaseConfig{DSN: c.MySQL.DSN, Tables: c.MySQL.Tables}
	}
	return out
}

func loadConfig(path string) (Config, error) {
	var c Config
	f, e := os.Open(path)
	if e != nil {
		return c, e
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if e = d.Decode(&c); e != nil {
		return c, e
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return c, fmt.Errorf("configuration must contain one JSON object")
	}
	for project, config := range c.Projects {
		if !validLogAlias(project) {
			return c, fmt.Errorf("invalid project name")
		}
		for source := range config.Logs {
			if !validLogAlias(source) {
				return c, fmt.Errorf("invalid project log source name")
			}
		}
	}
	sources, err := selectLogSources(c, "", "")
	if err != nil {
		return c, err
	}
	for _, source := range sources {
		if !filepath.IsAbs(source.Root) {
			return c, fmt.Errorf("log root must be absolute")
		}
		for _, file := range source.Files {
			if !validLogPath(file) {
				return c, fmt.Errorf("invalid log file policy")
			}
		}
	}

	if c.MySQL.DSN != "" || c.MySQL.Database != "" || len(c.MySQL.Tables) > 0 {
		if !validIdentifier(c.MySQL.Database) {
			return c, fmt.Errorf("invalid database policy")
		}
		if _, duplicate := c.MySQL.Databases[c.MySQL.Database]; duplicate {
			return c, fmt.Errorf("database configured twice")
		}
	}
	for name, database := range databaseConfigs(c) {
		if !validIdentifier(name) {
			return c, fmt.Errorf("invalid database policy")
		}
		dsn, err := mysql.ParseDSN(database.DSN)
		if err != nil || dsn.DBName != name {
			return c, fmt.Errorf("DSN must name configured database")
		}
		if dsn.MultiStatements || dsn.InterpolateParams || dsn.AllowAllFiles || len(dsn.Params) != 0 {
			return c, fmt.Errorf("unsafe DSN options")
		}
		for n, t := range database.Tables {
			if !validIdentifier(n) || len(t.Columns) == 0 || !slices.Contains(t.Columns, t.OrderBy) {
				return c, fmt.Errorf("invalid table policy")
			}
			for _, v := range append(slices.Clone(t.Columns), t.PrimaryKey...) {
				if !validIdentifier(v) || !slices.Contains(t.Columns, v) {
					return c, fmt.Errorf("invalid column")
				}
			}
		}
	}
	return c, nil
}

// Validate installation inputs without opening database connections or starting a listener.
func checkConfig(c Config, transport string) error {
	if transport != "stdio" && transport != "http" {
		return fmt.Errorf("transport must be stdio or http")
	}
	if transport == "http" {
		if _, err := validateHTTPConfig(c.HTTP); err != nil {
			return err
		}
	}
	sources, err := selectLogSources(c, "", "")
	if err != nil {
		return err
	}
	databases := databaseConfigs(c)
	if len(sources) == 0 && len(databases) == 0 {
		return fmt.Errorf("at least one log directory or database is required")
	}
	for _, database := range databases {
		if strings.Contains(database.DSN, "REPLACE_") {
			return fmt.Errorf("replace sample database credentials")
		}
	}
	return nil
}
