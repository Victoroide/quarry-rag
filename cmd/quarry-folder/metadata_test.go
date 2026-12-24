package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSameNumberComparesByValue(t *testing.T) {
	for _, same := range [][2]string{
		{"1", "1"}, {"1E5", "100000"}, {"1e+5", "100000"}, {"1.50", "1.5"}, {"2024.0", "2024"}, {"-0", "0"}, {"0.00", "0e9"},
		{"0.001", "1e-3"}, {"-12.5e1", "-125"}, {"1e-9999", "10e-10000"}, {"1e99999999999999999999", "1e99999999999999999999"},
	} {
		require.True(t, sameNumber(same[0], same[1]), "%v", same)
	}
	for _, different := range [][2]string{
		{"1", "-1"}, {"1", "10"}, {"12", "120"}, {"0.1", "0.01"}, {"9007199254740993", "9007199254740992"}, {"1e-9999", "1e-9998"},
		{"1e99999999999999999999", "1e99999999999999999998"}, {"0", "1e-9999"},
	} {
		require.False(t, sameNumber(different[0], different[1]), "%v", different)
	}
}

func TestSameNumberAgreesWithExactArithmetic(t *testing.T) {
	var numbers []string
	var values []*big.Rat
	for _, sign := range []string{"", "-"} {
		for _, whole := range []string{"0", "1", "2", "10", "100", "105"} {
			for _, fraction := range []string{"", ".0", ".5", ".50", ".05", ".001"} {
				for _, exponent := range []string{"", "e0", "E1", "e+2", "E-1", "e-2"} {
					number := sign + whole + fraction + exponent
					value, ok := new(big.Rat).SetString(number)
					require.True(t, ok)
					numbers, values = append(numbers, number), append(values, value)
				}
			}
		}
	}
	for i, a := range numbers {
		for j, b := range numbers {
			if sameNumber(a, b) != (values[i].Cmp(values[j]) == 0) {
				t.Fatalf("%s and %s", a, b)
			}
		}
	}
}

func decodeMetadata(t *testing.T, text string) map[string]any {
	t.Helper()
	var metadata map[string]any
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&metadata))
	return metadata
}

func TestChangeOf(t *testing.T) {
	for name, tc := range map[string]struct {
		wanted, stored string
		fields         []string
		want           string
		set            []string
		remove         []string
	}{
		"nothing": {wanted: `{}`, stored: `{"doc_type":"a","source_file":"b","by_hand":1}`},
		"equal values in another form": {
			wanted: `{"a":1E3,"b":{"x":[1.50,null,true]},"c":"Ä"}`, stored: `{"c":"\u00c4","b":{"x":[1.5,null,true]},"a":1000}`,
			fields: []string{"a", "b", "c"},
		},
		"new, changed and removed field": {
			wanted: `{"new":1,"changed":"b","same":2}`, stored: `{"changed":"a","same":2,"old":3,"by_hand":4}`,
			fields: []string{"changed", "old", "same"},
			want:   "set changed, new; remove old", set: []string{"changed", markField, "new"}, remove: []string{"old"},
		},
		"another type is another value": {
			wanted: `{"a":"1","b":[1],"c":null}`, stored: `{"a":1,"b":{"0":1},"c":false}`,
			fields: []string{"a", "b", "c"}, want: "set a, b, c", set: []string{"a", "b", "c"},
		},
		"null is a value": {
			wanted: `{"a":null}`, stored: `{}`, fields: []string{"a"}, want: "set a", set: []string{"a"},
		},
		"field that somebody else had": {
			wanted: `{"a":1}`, stored: `{"a":1}`,
		},
		"removed field that is gone already": {
			wanted: `{}`, stored: `{}`, fields: []string{"a"}, want: "update folder_sync", set: []string{markField},
		},
		"names that only the service writes": {
			wanted: `{}`, stored: `{"doc_type":"a","source_file":"b","folder_sync":{}}`, fields: []string{"doc_type", "folder_sync", "source_file"},
			want: "update folder_sync", set: []string{markField},
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := testMark()
			m.Fields = tc.fields
			change := changeOf(decodeMetadata(t, tc.wanted), m, decodeMetadata(t, tc.stored))
			if tc.want == "" {
				require.Nil(t, change)
				return
			}
			require.NotNil(t, change)
			require.Equal(t, tc.want, change.String())
			require.Equal(t, tc.set, fieldNames(change.set))
			require.Equal(t, append([]string{}, tc.remove...), change.remove)
		})
	}
}

// setMetadata replaces the metadata in the settings file of a folder.
func setMetadata(t *testing.T, dir string, metadata map[string]any) {
	t.Helper()
	root := openFolder(t, dir)
	s, err := readSettings(root)
	require.NoError(t, err)
	s.Metadata = metadata
	require.NoError(t, os.Remove(filepath.Join(dir, settingsName)))
	require.NoError(t, writeSettings(root, s))
}

func TestApplyKeepsMetadataInStep(t *testing.T) {
	dir := preparedFolder(t)
	setMetadata(t, dir, map[string]any{"department": "legal", "draft": true, "year": json.Number("2E3")})
	writeFile(t, dir, "a.md", "one")
	writeFile(t, dir, "b.md", "two")
	var s service
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	require.Equal(t, exitInStep, s.run(t, "plan", dir).code)
	s.add("49485ecf-d9d8-538b-852e-eda5274f7725", "handbook", "document", statusCompleted, map[string]any{"department": "own"})
	first := s.documents[0]
	if metadataMap(first)[markField] == nil {
		first = s.documents[1]
	}
	metadataMap(first)["by_hand"] = "stays"

	setMetadata(t, dir, map[string]any{"department": "sales", "year": 2000, "list": []any{1, "a"}})
	s.requests = nil
	got := s.run(t, "plan", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "metadata a.md (set department, list; remove draft; ")
	require.Contains(t, got.stdout, "0 unchanged, 2 metadata, ")
	require.Empty(t, s.writes())

	got = s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout)
	require.Len(t, s.writes(), 2)
	require.True(t, strings.HasPrefix(s.writes()[0], "PATCH "))
	for _, d := range s.documents {
		metadata := metadataMap(d)
		if metadata[markField] == nil {
			require.Equal(t, map[string]any{"department": "own"}, metadata, "the document of somebody else")
			continue
		}
		data, err := json.Marshal(metadata)
		require.NoError(t, err)
		require.Contains(t, string(data), `"department":"sales"`)
		require.Contains(t, string(data), `"fields":["department","list","year"]`)
		require.NotContains(t, metadata, "draft")
	}
	require.Equal(t, "stays", metadataMap(first)["by_hand"])

	s.requests = nil
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	require.Empty(t, s.writes())
}

func TestApplyRemovesManyFields(t *testing.T) {
	dir := preparedFolder(t)
	many := map[string]any{}
	for i := range 250 {
		many[fmt.Sprintf("field%03d", i)] = i
	}
	setMetadata(t, dir, many)
	writeFile(t, dir, "a.md", "one")
	var s service
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	setMetadata(t, dir, map[string]any{"new": 1})
	s.requests = nil
	got := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout)
	require.Len(t, s.writes(), 3)
	require.Equal(t, []string{markField, "new"}, slices.Sorted(maps.Keys(metadataMap(s.documents[0]))))
}

func TestApplyWritesARemovedMarkAgain(t *testing.T) {
	for name, damage := range map[string]func(metadata map[string]any){
		"removed": func(metadata map[string]any) { delete(metadata, markField) },
		"changed": func(metadata map[string]any) { metadata[markField] = map[string]any{"path": "other.md"} },
	} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			setMetadata(t, dir, map[string]any{"department": "legal"})
			writeFile(t, dir, "a.md", "one")
			writeFile(t, dir, "b.md", "two")
			writeFile(t, dir, "c.md", "three")
			var s service
			require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
			for _, d := range s.documents {
				if d["text"] != "two" {
					damage(metadataMap(d))
				}
			}
			writeFile(t, dir, "b.md", "two again")
			require.NoError(t, os.Remove(filepath.Join(dir, "c.md")))

			got := s.run(t, "apply", "--delete-up-to", "1000", dir)
			require.Equal(t, exitInStep, got.code, got.stdout)
			require.Contains(t, got.stdout, "upload   a.md (wrote folder_sync again; ")
			require.Contains(t, got.stdout, "1 documents of others", "a document whose file is gone cannot be recognized and stays")
			require.Len(t, s.documents, 3)

			s.requests = nil
			require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
			require.Empty(t, s.writes())
		})
	}
}

func TestApplyDoesNotTakeADocumentOfAnotherType(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "sub/a.md", "test")
	var s service
	s.store(testFolder, "other.md", "other")
	id := testMark().documentID("handbook", "document").String()
	s.add(id, "handbook", "contract", statusCompleted, map[string]any{})
	s.documents[s.find(id)]["text"] = "test"
	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    sub/a.md (its document "+id+` has the type "contract"; delete it by hand)`)
	require.Empty(t, metadataMap(s.documents[s.find(id)]))
}

func TestApplyWithAServiceThatCannotChangeMetadata(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "one")
	writeFile(t, dir, "b.md", "two")
	s := service{old: true}
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	setMetadata(t, dir, map[string]any{"department": "legal"})
	writeFile(t, dir, "new.md", "three")
	s.requests = nil
	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	for _, name := range []string{"a.md", "b.md"} {
		require.Contains(t, got.stdout, "error    "+name+" (change the metadata (set department): the service cannot change metadata; it needs version 0.9.0; ")
	}
	require.Contains(t, got.stdout, "upload   new.md (")
	require.Len(t, s.writes(), 2, "one upload and one attempt")
	require.Len(t, s.documents, 3)
}

func TestApplyReportsMetadataThatWasNotChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		status        int
		body          string
		changes       int
		early, errors int
	}{
		"paused writes":     {http.StatusServiceUnavailable, `{"error":"frozen","message":"document writes are paused"}`, 1, 2, 3},
		"another lifetime":  {http.StatusPreconditionFailed, `{"error":"precondition","message":"no"}`, 2, 0, 2},
		"too much metadata": {http.StatusBadRequest, `{"error":"validation","message":"metadata exceeds maximum size of 65536 bytes"}`, 2, 0, 2},
	} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			writeFile(t, dir, "a.md", "one")
			writeFile(t, dir, "b.md", "two")
			var s service
			require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
			s.store(testFolder, "b.md", "old")
			setMetadata(t, dir, map[string]any{"department": "legal"})
			s.requests, s.before = nil, refuse(http.MethodPatch, "/documents/", tc.status, tc.body)
			got := s.run(t, "apply", dir)
			require.Equal(t, exitDifferent, got.code)
			changes := slices.DeleteFunc(s.writes(), func(r string) bool { return !strings.HasPrefix(r, "PATCH ") })
			require.Len(t, changes, tc.changes)
			require.Equal(t, tc.early, strings.Count(got.stdout, "not done, because the run ended early"))
			require.Contains(t, got.stdout, fmt.Sprintf(", %d error, ", tc.errors))
		})
	}
}

func TestApplyBeginsNoChangeAfterASignal(t *testing.T) {
	dir := preparedFolder(t)
	for _, file := range []string{"a.md", "b.md", "c.md"} {
		writeFile(t, dir, file, file)
	}
	var s service
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	setMetadata(t, dir, map[string]any{"department": "legal"})
	ctx, cancel := context.WithCancel(t.Context())
	s.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPatch {
			cancel()
		}
		return false
	}
	got := s.runWith(ctx, t, testToken, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Equal(t, 2, strings.Count(got.stdout, "not done, because the run ended early"), "only the change that was on its way")
}

// Another caller can remove a field again while the program changes the metadata.
func TestApplyDoesNotRepeatAChangeForEver(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "one")
	var s service
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	setMetadata(t, dir, map[string]any{"department": "legal"})
	d := s.documents[0]
	s.requests, s.before = nil, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPatch {
			return false
		}
		data, _ := json.Marshal(map[string]any{"document_id": d["document_id"], "incarnation": d["incarnation"], "metadata": d["metadata"]})
		_, _ = w.Write(data)
		return true
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "somebody else changed the metadata at the same time; the next run repeats it")
	require.Len(t, s.writes(), 1)
}

// The program removes only what it wrote.
func TestApplyKeepsAFieldThatHadTheValueBefore(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "one")
	var s service
	s.store(testFolder, "a.md", "one")
	metadataMap(s.documents[0])["department"] = "legal"
	setMetadata(t, dir, map[string]any{"department": "legal", "year": 2026})
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	require.Equal(t, exitInStep, s.run(t, "plan", dir).code)

	setMetadata(t, dir, map[string]any{})
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	metadata := metadataMap(s.documents[0])
	require.Equal(t, "legal", metadata["department"])
	require.NotContains(t, metadata, "year")
	require.Equal(t, exitInStep, s.run(t, "plan", dir).code)
}
