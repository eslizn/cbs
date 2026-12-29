package ast

import "testing"

func TestBatch3bSplitRecursiveCTEAndFromRefs(t *testing.T) {
	if !fromRefsTable(&ParenJoinRef{Inner: &TableRef{Name: "r"}}, "r") {
		t.Fatal("expected ParenJoinRef to reference r")
	}
	if fromRefsTable(&ValuesRef{}, "r") {
		t.Fatal("expected ValuesRef not to reference r")
	}
}
