// Package declared loads the PromQL compatibility lane's declared
// differences: the queries cerberus intentionally answers differently from
// one of the lane's two reference servers, each pinned to the concrete
// answer of cerberus and of both references.
//
// The lane runs its corpus against two references, Prometheus with its
// default flags (Stock) and Prometheus with `promql-unquoted-utf8-names`
// (UnquotedNames). A corpus query that is a declared difference from a
// reference is left out of that reference's corpus run
// (cmd/assemble-queries -declared), and cmd/declared-differences asks every
// declared query of cerberus and of both references and fails when any
// answer is not the one recorded. Every entry records all three answers
// and differs from at least one reference; an entry that differs from none
// fails [Load].
package declared

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
)

// The answer keys of an entry: cerberus and the two reference servers.
const (
	Cerberus      = "cerberus"
	Stock         = "stock"
	UnquotedNames = "unquoted_names"
)

// References are the reference servers an entry can differ from, in the
// order the lane runs them.
var References = []string{Stock, UnquotedNames}

// Answer is one server's answer to an instant `/api/v1/query` at the lane's
// end time: the HTTP status, and the response's `data` on success or its
// `error` text otherwise.
type Answer struct {
	Status int             `json:"status"`
	Data   json.RawMessage `json:"data,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// Equal reports whether a and b are the same answer; Data compares as JSON
// values, so key order and number spelling do not matter.
func (a Answer) Equal(b Answer) bool {
	if a.Status != b.Status || a.Error != b.Error || (len(a.Data) == 0) != (len(b.Data) == 0) {
		return false
	}
	if len(a.Data) == 0 {
		return true
	}
	var av, bv any
	if json.Unmarshal(a.Data, &av) != nil || json.Unmarshal(b.Data, &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

// Difference is one declared query and the answer of each server.
type Difference struct {
	Query   string            `json:"query"`
	Answers map[string]Answer `json:"answers"`
}

// DiffersFrom reports whether cerberus's answer differs from reference's.
func (d Difference) DiffersFrom(reference string) bool {
	return !d.Answers[Cerberus].Equal(d.Answers[reference])
}

// File is the declared-differences document.
type File struct {
	Comment     string       `json:"_comment"`
	Differences []Difference `json:"differences"`
}

// Load reads and validates the declared-differences file at path.
func Load(path string) (File, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the caller names the repository's declared-differences file
	if err != nil {
		return File{}, fmt.Errorf("read declared differences: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var f File
	if err := decoder.Decode(&f); err != nil {
		return File{}, fmt.Errorf("decode %s: %w", path, err)
	}
	if len(f.Differences) == 0 {
		return File{}, fmt.Errorf("%s declares no difference", path)
	}
	seen := map[string]bool{}
	for _, d := range f.Differences {
		if d.Query == "" {
			return File{}, fmt.Errorf("%s: a declared difference has no query", path)
		}
		if seen[d.Query] {
			return File{}, fmt.Errorf("%s declares %q twice", path, d.Query)
		}
		seen[d.Query] = true
		keys := make([]string, 0, len(d.Answers))
		for k := range d.Answers {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		want := append([]string{Cerberus}, References...)
		slices.Sort(want)
		if !slices.Equal(keys, want) {
			return File{}, fmt.Errorf("%s: %q records answers %v, want exactly %v", path, d.Query, keys, want)
		}
		if !slices.ContainsFunc(References, d.DiffersFrom) {
			return File{}, fmt.Errorf("%s: cerberus answers %q as every reference does; it is not a difference", path, d.Query)
		}
	}
	return f, nil
}

// Excluded returns the declared queries cerberus answers differently from
// reference, which that reference's corpus run leaves out.
func (f File) Excluded(reference string) (map[string]bool, error) {
	if !slices.Contains(References, reference) {
		return nil, errors.New("unknown reference " + reference)
	}
	out := map[string]bool{}
	for _, d := range f.Differences {
		if d.DiffersFrom(reference) {
			out[d.Query] = true
		}
	}
	return out, nil
}
