package main

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	_ "github.com/eslizn/cbs"
)

func TestSQLCompleterIncludesSchemaAndKeywords(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(context.Background(), "CREATE TABLE users (user_id INTEGER, display_name TEXT)"); err != nil {
		t.Fatal(err)
	}
	c := &sqlCompleter{db: db}

	completions, offset := c.Do([]rune("SELECT us"), len([]rune("SELECT us")))
	if offset != 2 || !containsCompletion(completions, "ers") {
		t.Fatalf("table completion = %q, offset %d", completionStrings(completions), offset)
	}
	completions, offset = c.Do([]rune("SELECT dis"), len([]rune("SELECT dis")))
	if offset != 3 || !containsCompletion(completions, "TINCT") {
		t.Fatalf("keyword completion = %q, offset %d", completionStrings(completions), offset)
	}
	completions, offset = c.Do([]rune(".sch"), len([]rune(".sch")))
	if offset != 3 || !containsCompletion(completions, "ema") {
		t.Fatalf("meta-command completion = %q, offset %d", completionStrings(completions), offset)
	}
}

func containsCompletion(completions [][]rune, want string) bool {
	for _, completion := range completions {
		if string(completion) == want {
			return true
		}
	}
	return false
}

func completionStrings(completions [][]rune) []string {
	result := make([]string, len(completions))
	for i, completion := range completions {
		result[i] = strings.TrimSpace(string(completion))
	}
	return result
}
