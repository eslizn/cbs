package manifest

import (
	"strings"
	"testing"
)

func validEntry(status string) Entry {
	return Entry{ID: "a", Category: "query", Title: "A", Reference: "https://www.sqlite.org/lang.html", Status: status, Packages: []string{"driver"}, PositiveCases: []string{"p"}, BoundaryCases: []string{"b"}, ErrorCases: []string{"e"}}
}

func validProfile(entry Entry) Profile {
	return Profile{Profile: "sqlite-3.53.4", SQLiteVersion: "3.53.4", SQLiteSourceID: "source", CompileOptions: []string{"TEST"}, Entries: []Entry{entry}}
}

func TestValidateRejectsMalformedEntries(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Profile)
	}{
		{"identity", func(p *Profile) { p.Entries[0].ID = "" }},
		{"uppercase id", func(p *Profile) { p.Entries[0].ID = "A" }},
		{"duplicate", func(p *Profile) { p.Entries = append(p.Entries, p.Entries[0]) }},
		{"unsorted", func(p *Profile) {
			p.Entries = []Entry{validEntry(StatusSupported), func() Entry { e := validEntry(StatusSupported); e.ID = "0"; return e }()}
		}},
		{"status", func(p *Profile) { p.Entries[0].Status = "unknown" }},
		{"scope reason", func(p *Profile) { p.Entries[0].Status = StatusOutOfScope; p.Entries[0].ScopeReason = "" }},
		{"reference", func(p *Profile) { p.Entries[0].Reference = "https://example.com" }},
		{"packages", func(p *Profile) { p.Entries[0].Packages = nil }},
		{"case arrays", func(p *Profile) { p.Entries[0].PositiveCases = nil }},
		{"supported cases", func(p *Profile) {
			p.Entries[0].PositiveCases = nil
			p.Entries[0].BoundaryCases = []string{}
			p.Entries[0].ErrorCases = []string{}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := validProfile(validEntry(StatusSupported))
			tc.mutate(&p)
			if err := Validate(p); err == nil {
				t.Fatal("Validate unexpectedly succeeded")
			}
		})
	}
}

func TestValidateTransitionRejectsRegression(t *testing.T) {
	before := validProfile(validEntry(StatusSupported))
	after := validProfile(validEntry(StatusPartial))
	if err := ValidateTransition(before, after); err == nil {
		t.Fatal("ValidateTransition unexpectedly accepted regression")
	}
}

func TestRenderSummaryIncludesSortedCategoriesAndStatusCounts(t *testing.T) {
	p := validProfile(validEntry(StatusSupported))
	partial := validEntry(StatusPartial)
	partial.ID = "b"
	partial.Category = "aggregate"
	p.Entries = append(p.Entries, partial)
	out := string(RenderSummary(p))
	if !strings.Contains(out, "| aggregate | 1 | 0 | 1 | 0 | 0 |") || !strings.Contains(out, "| query | 1 | 1 | 0 | 0 | 0 |") {
		t.Fatalf("RenderSummary missing category counts:\n%s", out)
	}
}

func TestDefaultManifest(t *testing.T) {
	profile, err := LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	minimums := map[string]int{
		"aggregate":     8,
		"date_time":     7,
		"json":          30,
		"pragma":        60,
		"query":         20,
		"scalar":        40,
		"schema":        15,
		"statement":     25,
		"storage":       12,
		"virtual_table": 8,
		"window":        11,
	}
	counts := Counts(profile)
	for category, minimum := range minimums {
		total := 0
		for _, count := range counts[category] {
			total += count
		}
		if total < minimum {
			t.Errorf("category %s has %d entries, want at least %d", category, total, minimum)
		}
	}
}

func TestSupportedEntriesHaveThreeCaseClasses(t *testing.T) {
	profile, err := LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range profile.Entries {
		if entry.Status != StatusSupported {
			continue
		}
		if len(entry.PositiveCases) == 0 || len(entry.BoundaryCases) == 0 || len(entry.ErrorCases) == 0 {
			t.Errorf("supported entry %s is missing a case class", entry.ID)
		}
	}
}

func TestOutOfScopeEntriesHaveReasons(t *testing.T) {
	profile, err := LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range profile.Entries {
		if entry.Status == StatusOutOfScope && entry.ScopeReason == "" {
			t.Errorf("out-of-scope entry %s is missing scope_reason", entry.ID)
		}
	}
}
