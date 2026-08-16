// Package corpus runs pinned public SQLite and sqllogictest workloads
// differentially against the official SQLite reference runner. Cases whose
// features are outside the CBS compatibility profile are classified as
// explicit out-of-scope exclusions; every other case must match the
// reference without skips.
package corpus

import (
	"bufio"
	"fmt"
	"strings"
)

// Engine is the reference engine name used for onlyif/skipif filtering.
const Engine = "sqlite"

// Kind classifies a sqllogictest record.
type Kind int

const (
	StatementOK Kind = iota
	StatementError
	Query
)

// Record is one executable sqllogictest record filtered for the reference
// engine.
type Record struct {
	File         string
	Line         int
	Kind         Kind
	SQL          string
	ErrorPattern string // statement error pattern, may be empty
	SortMode     string // "", "rowsort" or "valuesort"
}

// ID returns a stable file:line identifier used for exclusions and reports.
func (r Record) ID() string { return fmt.Sprintf("%s:%d", r.File, r.Line) }

// File is a parsed sqllogictest file.
type File struct {
	Name    string
	Records []Record
}

type condition struct {
	onlyif []string
	skipif []string
}

func (c condition) allows(engine string) bool {
	if len(c.onlyif) > 0 {
		matched := false
		for _, e := range c.onlyif {
			if e == engine {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, e := range c.skipif {
		if e == engine {
			return false
		}
	}
	return true
}

// Parse parses sqllogictest data and returns the records applicable to the
// reference engine. Expected query results are not retained: comparison is
// differential against the reference runner, so embedded expectations
// (which in public mirrors may come from other engines) are irrelevant.
// onlyif/skipif conditions accumulate onto the next record; a halt record
// stops the file when its conditions match.
func Parse(name string, data []byte) (*File, error) {
	f := &File{Name: name}
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var cond condition
	var pending *Record
	flush := func() {
		if pending != nil {
			f.Records = append(f.Records, *pending)
			pending = nil
		}
	}

	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		switch {
		case strings.HasPrefix(line, "onlyif "):
			flush()
			fields := strings.Fields(line)
			if len(fields) < 2 {
				return nil, fmt.Errorf("%s:%d: malformed onlyif %q", name, lineNo, line)
			}
			cond.onlyif = append(cond.onlyif, fields[1])
		case strings.HasPrefix(line, "skipif "):
			flush()
			fields := strings.Fields(line)
			if len(fields) < 2 {
				return nil, fmt.Errorf("%s:%d: malformed skipif %q", name, lineNo, line)
			}
			cond.skipif = append(cond.skipif, fields[1])
		case line == "halt":
			flush()
			if cond.allows(Engine) {
				return f, nil
			}
			cond = condition{}
		case strings.HasPrefix(line, "statement "):
			flush()
			rest := strings.TrimSpace(strings.TrimPrefix(line, "statement "))
			var record *Record
			switch {
			case rest == "ok":
				record = &Record{File: name, Line: lineNo, Kind: StatementOK}
			case rest == "error" || strings.HasPrefix(rest, "error "):
				record = &Record{File: name, Line: lineNo, Kind: StatementError,
					ErrorPattern: strings.TrimSpace(strings.TrimPrefix(rest, "error"))}
			default:
				return nil, fmt.Errorf("%s:%d: unknown statement kind %q", name, lineNo, rest)
			}
			if cond.allows(Engine) {
				pending = record
			}
			cond = condition{}
		case strings.HasPrefix(line, "query "):
			flush()
			fields := strings.Fields(line)
			if len(fields) < 3 {
				return nil, fmt.Errorf("%s:%d: malformed query header %q", name, lineNo, line)
			}
			record := &Record{File: name, Line: lineNo, Kind: Query, SortMode: fields[1]}
			if cond.allows(Engine) {
				pending = record
			}
			cond = condition{}
		case line == "----":
			// Query result separator. The record SQL is complete; the
			// expected-value lines that follow are ignored until the
			// blank line flushes the record.
			flush()
			continue
		default:
			if pending == nil {
				continue // body of a record excluded by engine conditions
			}
			if pending.SQL != "" {
				pending.SQL += "\n"
			}
			pending.SQL += scanner.Text()
		}
	}
	flush()
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return f, nil
}

// Records returns the parsed records, verifying the file parses cleanly.
// It is a small helper for tests and tooling.
func Records(data []byte, name string) ([]Record, error) {
	f, err := Parse(name, data)
	if err != nil {
		return nil, err
	}
	return f.Records, nil
}
