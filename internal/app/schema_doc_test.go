package app

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// schemaDocPath is the published JSON Schema relative to this package directory.
const schemaDocPath = "../../docs/schema/wsstat-output-v1.schema.json"

// TestSchemaDocDrift guards the published JSON Schema against drift from the code: the
// schema's declared version must match JSONSchemaVersion, and the record types it lists must
// match the set the code actually emits. It does not run a full validator (no extra dep); it
// pins the contract surface so a renamed/added record or a version bump can't land silently.
func TestSchemaDocDrift(t *testing.T) {
	doc := loadSchemaDoc(t)

	assert.Equal(t, JSONSchemaVersion, doc["x-schema-version"],
		"schema doc x-schema-version out of sync with JSONSchemaVersion")

	defs, ok := doc["$defs"].(map[string]any)
	require.True(t, ok, "schema doc must have $defs")

	schemaVersionDef, ok := defs["schemaVersion"].(map[string]any)
	require.True(t, ok, "schema doc must define schemaVersion")
	assert.Equal(t, JSONSchemaVersion, schemaVersionDef["const"],
		"schema doc schemaVersion const out of sync with JSONSchemaVersion")

	// The record `type` discriminators the schema declares must match what the code emits.
	got := recordTypeConsts(defs)
	slices.Sort(got)
	want := []string{
		"check_report", "error", "ping_reply", "ping_summary", "response",
		"subscription_error", "subscription_message", "subscription_summary", "timing",
	}
	assert.Equal(t, want, got, "schema doc record types out of sync with emitted records")
}

// TestSchemaDocFieldDrift pins the property sets of the nested objects that grow additively
// against the JSON tags of the structs that emit them, so a new optional field cannot ship
// without being published in the schema doc.
func TestSchemaDocFieldDrift(t *testing.T) {
	defs, ok := loadSchemaDoc(t)["$defs"].(map[string]any)
	require.True(t, ok, "schema doc must have $defs")

	cases := []struct {
		name string
		path []string // keys from $defs down to the object holding "properties"
		typ  reflect.Type
	}{
		{"target.tls", []string{"target", "properties", "tls"}, reflect.TypeFor[timingTLSJSON]()},
		{"subscriptionEntry", []string{"subscriptionEntry"},
			reflect.TypeFor[subscriptionEntryJSON]()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var node any = defs
			for _, key := range tc.path {
				m, ok := node.(map[string]any)
				require.True(t, ok, "schema path %v", tc.path)
				node = m[key]
			}
			obj, ok := node.(map[string]any)
			require.True(t, ok, "schema path %v must be an object", tc.path)
			props, ok := obj["properties"].(map[string]any)
			require.True(t, ok, "schema path %v must have properties", tc.path)

			got := slices.Sorted(maps.Keys(props))
			assert.Equal(t, jsonFieldNames(tc.typ), got)
		})
	}
}

// loadSchemaDoc reads and decodes the published schema document.
func loadSchemaDoc(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(schemaDocPath))
	require.NoError(t, err, "published schema doc must exist")
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	return doc
}

// jsonFieldNames returns the sorted JSON key names of typ's exported fields.
func jsonFieldNames(typ reflect.Type) []string {
	var out []string
	for f := range typ.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// recordTypeConsts extracts the `type` const of every record branch defined in $defs.
func recordTypeConsts(defs map[string]any) []string {
	var out []string
	for _, def := range defs {
		obj, ok := def.(map[string]any)
		if !ok {
			continue
		}
		props, ok := obj["properties"].(map[string]any)
		if !ok {
			continue
		}
		typeProp, ok := props["type"].(map[string]any)
		if !ok {
			continue
		}
		if c, ok := typeProp["const"].(string); ok {
			out = append(out, c)
		}
	}
	return out
}
