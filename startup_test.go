package main

import (
	"strings"
	"testing"
)

func TestInstallationConfigValidation(t *testing.T) {
	c := Config{Logs: map[string]LogSource{"app": {Root: "/absolute/logs"}}, HTTP: HTTPConfig{Listen: "127.0.0.1:18080", Token: "local-test-token"}}
	if err := checkConfig(c, "http"); err != nil {
		t.Fatal(err)
	}
	c.HTTP.Listen = "0.0.0.0:18080"
	if err := checkConfig(c, "http"); err == nil {
		t.Fatal("public listener accepted")
	}
	if err := checkConfig(c, "stdio"); err != nil {
		t.Fatal("stdio incorrectly required HTTP fields", err)
	}
	c.HTTP.Listen = "127.0.0.1:18080"
	c.HTTP.Token = "REPLACE_TOKEN"
	if err := checkConfig(c, "http"); err == nil || strings.Contains(err.Error(), c.HTTP.Token) {
		t.Fatal("placeholder accepted or echoed", err)
	}
	if err := checkConfig(Config{}, "stdio"); err == nil {
		t.Fatal("empty installation accepted")
	}
	if err := checkConfig(c, "unknown"); err == nil {
		t.Fatal("unknown transport accepted")
	}
	c.MySQL.Databases = map[string]DatabaseConfig{"example_db": {DSN: "REPLACE_USER:REPLACE_PASSWORD@tcp(127.0.0.1:3306)/example_db"}}
	if err := checkConfig(c, "stdio"); err == nil {
		t.Fatal("sample credentials accepted")
	}
}
