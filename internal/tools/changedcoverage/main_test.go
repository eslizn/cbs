package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseChangedSourceLines_SamePkgMoveDetection(t *testing.T) {
	diff := "" +
		// 1. Remove a 4-line moved helper and an old 3-line block from driver/exec.go,
		//    and modify one line in place.
		"--- a/driver/exec.go\n" +
		"+++ b/driver/exec.go\n" +
		"@@ -10,6 +10,1 @@\n" +
		"-func movedHelper() error {\n" +
		"-\tif err := step1(); err != nil {\n" +
		"-\t\treturn err\n" +
		"-\t}\n" +
		"-\treturn step2()\n" +
		"-}\n" +
		"+\treturn newLine\n" +
		// 2. Alphabetically earlier file adds a NEW boilerplate `if err != nil { return err }`
		//    (only 2 non-trivial lines): MUST NOT steal from movedHelper in exec_z.go and MUST be reported.
		"--- /dev/null\n" +
		"+++ b/driver/exec_a.go\n" +
		"@@ -0,0 +1,4 @@\n" +
		"+func brandNew() error {\n" +
		"+\tif err := step1(); err != nil {\n" +
		"+\t\treturn err\n" +
		"+\t}\n" +
		// 3. Alphabetically later file receives movedHelper verbatim once (exempted),
		//    plus a duplicate copy (NOT exempted), plus a modified line (NOT exempted).
		"--- /dev/null\n" +
		"+++ b/driver/exec_z.go\n" +
		"@@ -0,0 +1,12 @@\n" +
		"+func movedHelper() error {\n" +
		"+\tif err := step1(); err != nil {\n" +
		"+\t\treturn err\n" +
		"+\t}\n" +
		"+\treturn step2()\n" +
		"+}\n" +
		"+func movedHelper() error {\n" +
		"+\tif err := step1(); err != nil {\n" +
		"+\t\treturn err\n" +
		"+\t}\n" +
		"+\treturn step2()\n" +
		"+}\n" +
		// 4. Cross-package move (driver -> exec) MUST NOT be exempted.
		"--- a/driver/other.go\n" +
		"+++ b/driver/other.go\n" +
		"@@ -5,4 +5,0 @@\n" +
		"-func crossPkg() error {\n" +
		"-\ta := 1\n" +
		"-\tb := 2\n" +
		"-\treturn f(a, b)\n" +
		"--- /dev/null\n" +
		"+++ b/exec/other.go\n" +
		"@@ -0,0 +1,4 @@\n" +
		"+func crossPkg() error {\n" +
		"+\ta := 1\n" +
		"+\tb := 2\n" +
		"+\treturn f(a, b)\n" +
		// 5. Same-file delete+add of identical block MUST NOT be exempted.
		"--- a/exec/self.go\n" +
		"+++ b/exec/self.go\n" +
		"@@ -1,4 +1,0 @@\n" +
		"-func selfMoved() {\n" +
		"-\ta := 1\n" +
		"-\tb := 2\n" +
		"-\tuse(a, b)\n" +
		"@@ -20,0 +20,4 @@\n" +
		"+func selfMoved() {\n" +
		"+\ta := 1\n" +
		"+\tb := 2\n" +
		"+\tuse(a, b)\n"

	got, err := parseChangedSourceLines(diff)
	require.NoError(t, err)
	require.Equal(t, []changedLine{
		{file: "driver/exec.go", line: 10},
		{file: "driver/exec_a.go", line: 1},
		{file: "driver/exec_a.go", line: 2},
		{file: "driver/exec_a.go", line: 3},
		{file: "driver/exec_a.go", line: 4},
		{file: "driver/exec_z.go", line: 7},
		{file: "driver/exec_z.go", line: 8},
		{file: "driver/exec_z.go", line: 9},
		{file: "driver/exec_z.go", line: 10},
		{file: "driver/exec_z.go", line: 11},
		{file: "driver/exec_z.go", line: 12},
		{file: "exec/other.go", line: 1},
		{file: "exec/other.go", line: 2},
		{file: "exec/other.go", line: 3},
		{file: "exec/other.go", line: 4},
		{file: "exec/self.go", line: 20},
		{file: "exec/self.go", line: 21},
		{file: "exec/self.go", line: 22},
		{file: "exec/self.go", line: 23},
	}, got)
}
