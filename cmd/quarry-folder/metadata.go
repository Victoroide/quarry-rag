package main

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// maxRemovals is the number of fields that one request to the service can remove.
const maxRemovals = 100

// serviceFields are written by the service or name the mark, so the settings file cannot set them.
var serviceFields = []string{"doc_type", "source_file", markField}

// metadataChange is what the metadata of a document needs to follow the settings file.
type metadataChange struct {
	set    map[string]any
	remove []string
}

// changeOf compares the metadata of a document with the settings file. A field
// is removed only if its name is in the mark, so fields that somebody else added
// stay. It returns nil when there is nothing to change.
func changeOf(wanted map[string]any, m mark, stored map[string]any) *metadataChange {
	set := map[string]any{}
	for name, value := range wanted {
		if old, there := stored[name]; !there || !sameValue(old, value) {
			set[name] = value
		}
	}
	remove := []string{}
	for _, name := range m.Fields {
		_, keep := wanted[name]
		if _, there := stored[name]; there && !keep && !slices.Contains(serviceFields, name) {
			remove = append(remove, name)
		}
	}
	slices.Sort(remove)
	remove = slices.Compact(remove)
	// A field that had the wanted value already is not written, so it still
	// belongs to somebody else and stays when the settings file drops it.
	written := slices.DeleteFunc(fieldNames(wanted), func(name string) bool {
		_, writes := set[name]
		return !writes && !slices.Contains(m.Fields, name)
	})
	if len(remove) > maxRemovals {
		// The names stay in the mark until a later request removes the fields.
		written = append(written, remove[maxRemovals:]...)
		slices.Sort(written)
		remove = remove[:maxRemovals]
	}
	if !slices.Equal(written, m.Fields) {
		m.Fields = written
		set[markField] = m
	}
	if len(set)+len(remove) == 0 {
		return nil
	}
	return &metadataChange{set: set, remove: remove}
}

func fieldNames(metadata map[string]any) []string {
	return slices.Sorted(maps.Keys(metadata))
}

// String names the fields, but not their values.
func (c *metadataChange) String() string {
	var parts []string
	names := slices.DeleteFunc(fieldNames(c.set), func(name string) bool { return name == markField })
	if len(names) > 0 {
		parts = append(parts, "set "+strings.Join(names, ", "))
	}
	if len(c.remove) > 0 {
		parts = append(parts, "remove "+strings.Join(c.remove, ", "))
	}
	if len(parts) == 0 {
		return "update " + markField
	}
	return strings.Join(parts, "; ")
}

// sameValue compares two values of decoded JSON whose numbers are json.Number.
func sameValue(a, b any) bool {
	switch a := a.(type) {
	case json.Number:
		b, ok := b.(json.Number)
		return ok && sameNumber(a.String(), b.String())
	case map[string]any:
		b, ok := b.(map[string]any)
		return ok && maps.EqualFunc(a, b, sameValue)
	case []any:
		b, ok := b.([]any)
		return ok && slices.EqualFunc(a, b, sameValue)
	}
	return a == b
}

// sameNumber compares by value, because the service returns 1E5 as 100000.
func sameNumber(a, b string) bool {
	return a == b || plainNumber(a) == plainNumber(b)
}

// plainNumber returns the one form of a JSON number without zeros at its ends,
// as digits and an exponent. It does no arithmetic with the number, which can be very large.
func plainNumber(number string) string {
	mantissa, exponent, scientific := strings.Cut(strings.ToLower(number), "e")
	power := 0
	if scientific {
		var err error
		if power, err = strconv.Atoi(exponent); err != nil {
			return number
		}
	}
	mantissa, negative := strings.CutPrefix(mantissa, "-")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	short := strings.TrimRight(digits, "0")
	if short == "" {
		return "0"
	}
	if negative {
		short = "-" + short
		digits = "-" + digits
	}
	return short + "e" + strconv.Itoa(power-len(fraction)+len(digits)-len(short))
}
