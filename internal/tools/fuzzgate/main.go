// Command fuzz-gate runs the repository's registered fuzz targets in
// isolated go test processes. Keeping orchestration in Go makes the gate
// behave consistently on Windows and Unix hosts.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"time"
)

type target struct {
	pkg  string
	name string
}

var targets = []target{
	{"github.com/eslizn/cbs/engine/format", "FuzzDecodeVarint"},
	{"github.com/eslizn/cbs/engine/format", "FuzzDecodeDBHeader"},
	{"github.com/eslizn/cbs/engine/format", "FuzzDecodeRecord"},
	{"github.com/eslizn/cbs/engine/format", "FuzzDecodeBTreePage"},
	{"github.com/eslizn/cbs/sql/lexer", "FuzzLexer"},
	{"github.com/eslizn/cbs/sql/parser", "FuzzParser"},
	{"github.com/eslizn/cbs/cloud/manifest", "FuzzDecodeManifest"},
	{"github.com/eslizn/cbs/engine/btree", "FuzzCursorOp"},
	{"github.com/eslizn/cbs/exec", "FuzzJSONParse"},
	{"github.com/eslizn/cbs/exec", "FuzzJSONBRoundTrip"},
	{"github.com/eslizn/cbs/exec", "FuzzJSONBValidity"},
	{"github.com/eslizn/cbs/vtab", "FuzzFTS5Query"},
	{"github.com/eslizn/cbs/vtab", "FuzzFTS5DecodeStructure"},
	{"github.com/eslizn/cbs/vtab", "FuzzFTS5DecodeDoclist"},
}

func main() {
	fuzzTime := flag.Duration("fuzztime", 10*time.Second, "time per fuzz target")
	flag.Parse()
	if *fuzzTime <= 0 {
		fatal("fuzztime must be positive")
	}
	timeout := 3**fuzzTime + time.Minute
	for _, item := range targets {
		fmt.Printf("=== fuzz: %s %s (%s) ===\n", item.pkg, item.name, fuzzTime)
		cmd := exec.Command("go", "test", "-run=^$", "-fuzz="+item.name,
			"-fuzztime="+fuzzTime.String(), item.pkg, "-timeout="+timeout.String())
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			fatal(fmt.Sprintf("%s %s: %v", item.pkg, item.name, err))
		}
	}
	fmt.Println("=== all fuzz targets passed ===")
}

func fatal(message string) {
	fmt.Fprintln(os.Stderr, "fuzz-gate:", message)
	os.Exit(1)
}
