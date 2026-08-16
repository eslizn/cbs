// Package manifest loads and validates the machine-readable SQLite
// compatibility profile.
package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const (
	StatusUnsupported = "unsupported"
	StatusPartial     = "partial"
	StatusSupported   = "supported"
	StatusOutOfScope  = "out_of_scope"
)

type Profile struct {
	Profile        string   `json:"profile"`
	SQLiteVersion  string   `json:"sqlite_version"`
	SQLiteSourceID string   `json:"sqlite_source_id"`
	CompileOptions []string `json:"compile_options"`
	Entries        []Entry  `json:"entries"`
}

type Entry struct {
	ID            string   `json:"id"`
	Category      string   `json:"category"`
	Title         string   `json:"title"`
	Reference     string   `json:"reference"`
	Status        string   `json:"status"`
	ScopeReason   string   `json:"scope_reason,omitempty"`
	Packages      []string `json:"packages"`
	PositiveCases []string `json:"positive_cases"`
	BoundaryCases []string `json:"boundary_cases"`
	ErrorCases    []string `json:"error_cases"`
}

func DefaultPath() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("manifest: cannot locate package source")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
	return filepath.Join(root, "conformance", "sqlite-3.53.4.json"), nil
}

func Load(path string) (Profile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Profile{}, err
	}
	var profile Profile
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&profile); err != nil {
		return Profile{}, fmt.Errorf("manifest: decode: %w", err)
	}
	if err := Validate(profile); err != nil {
		return Profile{}, err
	}
	return profile, nil
}

func LoadDefault() (Profile, error) {
	path, err := DefaultPath()
	if err != nil {
		return Profile{}, err
	}
	return Load(path)
}

func Validate(profile Profile) error {
	if profile.Profile != "sqlite-3.53.4" || profile.SQLiteVersion != "3.53.4" {
		return fmt.Errorf("manifest: unexpected profile/version %q/%q", profile.Profile, profile.SQLiteVersion)
	}
	if profile.SQLiteSourceID == "" || len(profile.CompileOptions) == 0 || len(profile.Entries) == 0 {
		return errors.New("manifest: source ID, compile options, and entries are required")
	}
	seen := make(map[string]struct{}, len(profile.Entries))
	previous := ""
	for i, entry := range profile.Entries {
		if entry.ID == "" || entry.Category == "" || entry.Title == "" {
			return fmt.Errorf("manifest: entry %d has empty identity fields", i)
		}
		if entry.ID != strings.ToLower(entry.ID) || strings.ContainsAny(entry.ID, " ") {
			return fmt.Errorf("manifest: entry ID %q must be lowercase and space-free", entry.ID)
		}
		if _, ok := seen[entry.ID]; ok {
			return fmt.Errorf("manifest: duplicate entry ID %q", entry.ID)
		}
		seen[entry.ID] = struct{}{}
		if previous != "" && previous >= entry.ID {
			return fmt.Errorf("manifest: entries are not sorted: %q before %q", previous, entry.ID)
		}
		previous = entry.ID
		if entry.Status != StatusUnsupported && entry.Status != StatusPartial && entry.Status != StatusSupported && entry.Status != StatusOutOfScope {
			return fmt.Errorf("manifest: entry %q has invalid status %q", entry.ID, entry.Status)
		}
		if entry.Status == StatusOutOfScope && entry.ScopeReason == "" {
			return fmt.Errorf("manifest: out-of-scope entry %q must declare scope_reason", entry.ID)
		}
		if !strings.HasPrefix(entry.Reference, "https://www.sqlite.org/") && !strings.HasPrefix(entry.Reference, "https://sqlite.org/") {
			return fmt.Errorf("manifest: entry %q has non-official reference %q", entry.ID, entry.Reference)
		}
		if len(entry.Packages) == 0 {
			return fmt.Errorf("manifest: entry %q has no owner packages", entry.ID)
		}
		if entry.PositiveCases == nil || entry.BoundaryCases == nil || entry.ErrorCases == nil {
			return fmt.Errorf("manifest: entry %q must declare all case arrays", entry.ID)
		}
		if entry.Status == StatusSupported && (len(entry.PositiveCases) == 0 || len(entry.BoundaryCases) == 0 || len(entry.ErrorCases) == 0) {
			return fmt.Errorf("manifest: supported entry %q lacks positive/boundary/error cases", entry.ID)
		}
	}
	return nil
}

func Counts(profile Profile) map[string]map[string]int {
	counts := make(map[string]map[string]int)
	for _, entry := range profile.Entries {
		if counts[entry.Category] == nil {
			counts[entry.Category] = map[string]int{}
		}
		counts[entry.Category][entry.Status]++
	}
	return counts
}

func Categories(profile Profile) []string {
	set := make(map[string]struct{})
	for _, entry := range profile.Entries {
		set[entry.Category] = struct{}{}
	}
	result := make([]string, 0, len(set))
	for category := range set {
		result = append(result, category)
	}
	sort.Strings(result)
	return result
}

func ValidateTransition(before, after Profile) error {
	old := make(map[string]string, len(before.Entries))
	for _, entry := range before.Entries {
		old[entry.ID] = entry.Status
	}
	rank := map[string]int{StatusUnsupported: 0, StatusPartial: 1, StatusSupported: 2, StatusOutOfScope: 2}
	for _, entry := range after.Entries {
		status, ok := old[entry.ID]
		if !ok {
			continue
		}
		if rank[entry.Status] < rank[status] {
			return fmt.Errorf("manifest: entry %q regressed from %s to %s", entry.ID, status, entry.Status)
		}
	}
	return nil
}

func RenderSummary(profile Profile) []byte {
	counts := Counts(profile)
	var out bytes.Buffer
	fmt.Fprintf(&out, "# SQLite %s compatibility status\n\n", profile.SQLiteVersion)
	fmt.Fprintf(&out, "Generated from `conformance/sqlite-%s.json`; do not edit manually.\n\n", profile.SQLiteVersion)
	out.WriteString("| Category | Total | Supported | Partial | Unsupported | Out of scope |\n")
	out.WriteString("|---|---:|---:|---:|---:|---:|\n")
	for _, category := range Categories(profile) {
		categoryCounts := counts[category]
		total := categoryCounts[StatusSupported] + categoryCounts[StatusPartial] + categoryCounts[StatusUnsupported] + categoryCounts[StatusOutOfScope]
		fmt.Fprintf(&out, "| %s | %d | %d | %d | %d | %d |\n",
			category, total, categoryCounts[StatusSupported], categoryCounts[StatusPartial], categoryCounts[StatusUnsupported], categoryCounts[StatusOutOfScope])
	}
	out.WriteString("\nA feature is supported only when its positive, boundary, and error differential cases pass against the pinned reference runner.\n")
	return out.Bytes()
}
