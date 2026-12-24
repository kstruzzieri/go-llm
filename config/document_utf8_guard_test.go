package config

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/provider"
)

// The exported *Document methods, by what they do with caller strings. A
// method that stores one must refuse invalid UTF-8, since saving would
// rewrite it (#894), and its struct parameters must be classified in
// TestSpecStructsExhaustiveNonUTF8Refused.
var (
	utf8NoCallerStringMethods = []string{"AuthoredProvider", "CheckWritable", "ClearAllProviderAPIKeys",
		"Config", "Origin", "ReadOnly", "Revision", "SaveNew", "SaveNewAs", "SaveReplace", "SaveReplaceAs"}
	utf8LookupOrDeleteMethods = []string{"ClearProviderAPIKey", "RemoveProvider", "RemoveRole", "UnbindUseCase"}
	utf8StringStoringMethods  = []string{"AddProvider", "AddRoleModel", "BindUseCase", "ForkRoleModel",
		"SetProviderAPIKey", "SetRoleModel", "SetRoleOverrides", "StoreProviderCredential", "UpdateProvider"}
)

// A new, removed or renamed *Document method fails here until it is
// classified, so a new string-storing mutator cannot ship without a UTF-8
// refusal and coverage.
func TestDocumentMethodSetUTF8Classification(t *testing.T) {
	typ := reflect.TypeOf((*Document)(nil))
	got := make([]string, 0, typ.NumMethod())
	for i := range typ.NumMethod() {
		got = append(got, typ.Method(i).Name)
	}
	want := slices.Concat(utf8NoCallerStringMethods, utf8LookupOrDeleteMethods, utf8StringStoringMethods)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("exported *Document methods %v, classified %v: classify each new method; "+
			"one that stores a caller string must refuse invalid UTF-8 and join utf8StringStoringMethods", got, want)
	}
}

// specLeaf is one string-bearing field reachable from a spec struct.
type specLeaf struct {
	index []int  // field indices from the root, through pointers to structs
	label string // e.g. "Model.ThinkTags.Open"
	owner string // declaring struct and field, e.g. "ThinkTagsConfig.Open"
}

func isScalarKind(k reflect.Kind) bool {
	switch k {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

// isStringBearing reports string, *string, []string and *[]string.
func isStringBearing(typ reflect.Type) bool {
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	return typ.Kind() == reflect.String || (typ.Kind() == reflect.Slice && typ.Elem().Kind() == reflect.String)
}

// specLeaves walks typ's exported fields by reflect.Kind, recursing into
// embedded and nested structs and pointers to structs. Fields named in
// nonStored are skipped and recorded in seen; a field of any other shape
// fails the test, so a new kind of input cannot slip past unclassified.
func specLeaves(t *testing.T, typ reflect.Type, index []int, label string, nonStored, seen map[string]bool) []specLeaf {
	t.Helper()
	var out []specLeaf
	for i := range typ.NumField() {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		idx := append(slices.Clone(index), i)
		lbl, owner := utf8JoinPath(label, f.Name), typ.Name()+"."+f.Name
		ft := f.Type
		switch {
		case nonStored[owner]:
			seen[owner] = true
		case isScalarKind(ft.Kind()), ft.Kind() == reflect.Pointer && isScalarKind(ft.Elem().Kind()):
		case ft.Kind() == reflect.Struct:
			out = append(out, specLeaves(t, ft, idx, lbl, nonStored, seen)...)
		case ft.Kind() == reflect.Pointer && ft.Elem().Kind() == reflect.Struct:
			out = append(out, specLeaves(t, ft.Elem(), idx, lbl, nonStored, seen)...)
		case isStringBearing(ft):
			out = append(out, specLeaf{idx, lbl, owner})
		default:
			t.Fatalf("unclassified spec field %s.%s (%s): classify it, and refuse invalid UTF-8 if it is stored",
				typ.Name(), lbl, ft)
		}
	}
	return out
}

// injectSpecLeaf sets leaf in root to bad, allocating nil pointers on the way.
func injectSpecLeaf(root reflect.Value, leaf specLeaf, bad string) {
	v := root
	for _, i := range leaf.index {
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		v = v.Field(i)
	}
	target := v
	if v.Kind() == reflect.Pointer {
		v.Set(reflect.New(v.Type().Elem()))
		target = v.Elem()
	}
	if target.Kind() == reflect.String {
		target.SetString(bad)
		return
	}
	target.Set(reflect.ValueOf([]string{bad}))
}

// classifyParamStructTypes extracts every named struct type reachable from a
// parameter type by unwrapping pointers, slices (variadic included), arrays,
// and maps. Bare top-level strings and scalars (or pure-scalar composites)
// return nil. Unnamed structs, composite string-bearing parameters without a
// struct (e.g. *string, []string, ...string, map[string]string), and other
// non-scalar kinds (e.g. func or interface options) return an error so a new
// option or string carrier cannot slip past the guard unclassified (#903).
func classifyParamStructTypes(entry string, typ reflect.Type) ([]reflect.Type, error) {
	if typ.Kind() == reflect.String || isScalarKind(typ.Kind()) {
		return nil, nil
	}
	var walk func(reflect.Type) (structs []reflect.Type, hasString bool, err error)
	walk = func(cur reflect.Type) ([]reflect.Type, bool, error) {
		switch cur.Kind() {
		case reflect.Struct:
			if cur.Name() == "" {
				return nil, false, fmt.Errorf("%s uses an unnamed struct (%s): name and classify it", entry, cur)
			}
			return []reflect.Type{cur}, false, nil
		case reflect.Pointer, reflect.Slice, reflect.Array:
			return walk(cur.Elem())
		case reflect.Map:
			ks, kStr, err := walk(cur.Key())
			if err != nil {
				return nil, false, err
			}
			vs, vStr, err := walk(cur.Elem())
			if err != nil {
				return nil, false, err
			}
			return append(ks, vs...), kStr || vStr, nil
		case reflect.String:
			return nil, true, nil
		default:
			if isScalarKind(cur.Kind()) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("%s has unclassified parameter type %s: classify it, and refuse invalid UTF-8 if it can carry a stored string",
				entry, cur)
		}
	}
	sts, hasString, err := walk(typ)
	if err != nil {
		return nil, err
	}
	if len(sts) == 0 && hasString {
		return nil, fmt.Errorf("%s has unclassified string-bearing composite parameter type %s: classify it, and refuse invalid UTF-8 if it can carry a stored string",
			entry, typ)
	}
	return sts, nil
}

// paramStructTypes is the fatal-on-error wrapper over classifyParamStructTypes
// used by TestSpecStructsExhaustiveNonUTF8Refused (#903).
func paramStructTypes(t *testing.T, entry string, typ reflect.Type) []reflect.Type {
	t.Helper()
	sts, err := classifyParamStructTypes(entry, typ)
	if err != nil {
		t.Fatal(err)
	}
	return sts
}

// TestParamStructTypesUnwrapsCompositeParams pins that paramStructTypes
// unwraps pointer, slice, variadic, array, and map parameters to their
// underlying struct types and fails closed on unnamed structs, composite
// string-without-struct carriers, and unclassifiable kinds so a future
// refactor cannot silently drop one (#903).
func TestParamStructTypesUnwrapsCompositeParams(t *testing.T) {
	type sampleOpts struct{ Label string }
	type keyStruct struct{ ID string }
	var variadic func(...sampleOpts)
	var variadicPtr func(...*sampleOpts)
	var variadicStr func(...string)

	cases := []struct {
		name string
		typ  reflect.Type
		want []string
	}{
		{"struct", reflect.TypeOf(sampleOpts{}), []string{"sampleOpts"}},
		{"ptr", reflect.TypeOf((*sampleOpts)(nil)), []string{"sampleOpts"}},
		{"double ptr", reflect.TypeOf((**sampleOpts)(nil)), []string{"sampleOpts"}},
		{"slice", reflect.TypeOf([]sampleOpts(nil)), []string{"sampleOpts"}},
		{"variadic", reflect.TypeOf(variadic).In(0), []string{"sampleOpts"}},
		{"variadic ptr", reflect.TypeOf(variadicPtr).In(0), []string{"sampleOpts"}},
		{"array", reflect.TypeOf([2]sampleOpts{}), []string{"sampleOpts"}},
		{"map value", reflect.TypeOf(map[string]sampleOpts(nil)), []string{"sampleOpts"}},
		{"map key and value", reflect.TypeOf(map[keyStruct]*sampleOpts(nil)), []string{"keyStruct", "sampleOpts"}},
		{"string", reflect.TypeOf(""), nil},
		{"scalar", reflect.TypeOf(0), nil},
		{"scalar slice", reflect.TypeOf([]int(nil)), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sts := paramStructTypes(t, "Sample", c.typ)
			var got []string
			for _, st := range sts {
				got = append(got, st.Name())
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("paramStructTypes(%s) = %v, want %v", c.typ, got, c.want)
			}
		})
	}

	refused := []struct {
		name    string
		typ     reflect.Type
		wantErr string
	}{
		{"func option", reflect.TypeOf(func() {}), "unclassified parameter type"},
		{"interface option", reflect.TypeOf((*any)(nil)).Elem(), "unclassified parameter type"},
		{"slice of interface", reflect.TypeOf([]any(nil)), "unclassified parameter type"},
		{"chan", reflect.TypeOf((chan int)(nil)), "unclassified parameter type"},
		{"unnamed struct", reflect.TypeOf(struct{ Label string }{}), "unnamed struct"},
		{"ptr to unnamed struct", reflect.TypeOf((*struct{ Label string })(nil)), "unnamed struct"},
		{"map of unnamed struct", reflect.TypeOf(map[string]struct{ Label string }(nil)), "unnamed struct"},
		{"ptr to string", reflect.TypeOf((*string)(nil)), "string-bearing composite"},
		{"slice of string", reflect.TypeOf([]string(nil)), "string-bearing composite"},
		{"variadic string", reflect.TypeOf(variadicStr).In(0), "string-bearing composite"},
		{"array of string", reflect.TypeOf([2]string{}), "string-bearing composite"},
		{"map string to string", reflect.TypeOf(map[string]string(nil)), "string-bearing composite"},
		{"map string to int", reflect.TypeOf(map[string]int(nil)), "string-bearing composite"},
		{"map int to string", reflect.TypeOf(map[int]string(nil)), "string-bearing composite"},
	}
	for _, c := range refused {
		t.Run("refuse/"+c.name, func(t *testing.T) {
			sts, err := classifyParamStructTypes("Sample", c.typ)
			if err == nil {
				t.Fatalf("classifyParamStructTypes(%s) = %v, want error containing %q", c.typ, sts, c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("error = %q, want substring %q", err, c.wantErr)
			}
		})
	}
}

// Every string a mutator or NewDocument accepts inside a struct argument is
// refused when it is not valid UTF-8. The struct set comes from every
// parameter of NewDocument and the string-storing methods (unwrapping
// pointers, slices, variadics, arrays, and maps), and every field is
// classified by kind, so a new options struct or field fails here until it
// is covered (#894, #903).
func TestSpecStructsExhaustiveNonUTF8Refused(t *testing.T) {
	doc := func(t *testing.T) *Document { return loadTestDoc(t, nonUTF8Fixture) }
	facts := func() ModelFacts {
		return ModelFacts{Key: provider.ModelKey{Provider: "p", Model: "m9"}, Type: "dense"}
	}
	opts := func() SetRoleModelOpts { return SetRoleModelOpts{ConfirmUnknown: true} }
	sel := provider.ModelKey{Provider: "p", Model: "m"}
	entries := []struct {
		method string
		base   func() any
		call   func(t *testing.T, v any) error
	}{
		{"NewDocument", func() any { return nonUTF8BootstrapSpec() }, func(t *testing.T, v any) error {
			_, err := NewDocument(v.(BootstrapSpec), DocumentOptions{})
			return err
		}},
		{"NewDocument", func() any { return DocumentOptions{} }, func(t *testing.T, v any) error {
			_, err := NewDocument(nonUTF8BootstrapSpec(), v.(DocumentOptions))
			return err
		}},
		{"AddProvider", func() any { return ProviderSpec{BaseURL: "http://localhost:2", APIFormat: "openai-compat"} },
			func(t *testing.T, v any) error { return doc(t).AddProvider("q", v.(ProviderSpec)) }},
		{"UpdateProvider", func() any { return ProviderSpec{BaseURL: "http://localhost:2", APIFormat: "openai-compat"} },
			func(t *testing.T, v any) error { return doc(t).UpdateProvider("p", v.(ProviderSpec)) }},
		{"AddRoleModel", func() any { return facts() },
			func(t *testing.T, v any) error { return doc(t).AddRoleModel("x", v.(ModelFacts), opts()) }},
		{"AddRoleModel", func() any { return opts() },
			func(t *testing.T, v any) error { return doc(t).AddRoleModel("x", facts(), v.(SetRoleModelOpts)) }},
		{"SetRoleModel", func() any { return facts() }, func(t *testing.T, v any) error {
			_, err := doc(t).SetRoleModel("agent", v.(ModelFacts), opts())
			return err
		}},
		{"SetRoleModel", func() any { return opts() }, func(t *testing.T, v any) error {
			_, err := doc(t).SetRoleModel("agent", facts(), v.(SetRoleModelOpts))
			return err
		}},
		{"ForkRoleModel", func() any { return facts() }, func(t *testing.T, v any) error {
			return doc(t).ForkRoleModel("agent", "agent-x", v.(ModelFacts), ForkRoleModelOpts{SetRoleModelOpts: opts()})
		}},
		{"ForkRoleModel", func() any { return ForkRoleModelOpts{SetRoleModelOpts: opts()} }, func(t *testing.T, v any) error {
			return doc(t).ForkRoleModel("agent", "agent-x", facts(), v.(ForkRoleModelOpts))
		}},
		{"SetRoleOverrides", func() any { return RoleOverrides{} }, func(t *testing.T, v any) error {
			return doc(t).SetRoleOverrides(sel, v.(RoleOverrides), SetRoleOverridesOpts{ConfirmUnknown: true})
		}},
		{"SetRoleOverrides", func() any { return SetRoleOverridesOpts{ConfirmUnknown: true} }, func(t *testing.T, v any) error {
			return doc(t).SetRoleOverrides(sel, RoleOverrides{}, v.(SetRoleOverridesOpts))
		}},
	}
	// Struct parameters that only select existing entries, never stored.
	lookupOnly := map[string]bool{"SetRoleOverrides.ModelKey": true}
	// Fields the setters validate against a closed vocabulary, whose refusal
	// keeps its vocabulary code and wording. NewDocument renders before it
	// validates, so its closed vocabularies get the full UTF-8 assertion.
	closedVocab := map[string]bool{"ProviderSpec.APIFormat": true, "ModelFacts.Type": true,
		"SetRoleModelOpts.Capabilities": true, "SetRoleModelOpts.ThinkMode": true,
		"ForkRoleModelOpts.ConfirmDrops": true, "RoleOverrides.Capabilities": true, "RoleOverrides.ThinkMode": true}
	// Fields read for evaluation or runtime callbacks only, never stored.
	nonStored := map[string]bool{
		"DocumentOptions.LookupEnv":         true,
		"SetRoleModelOpts.Requirements":     true,
		"SetRoleOverridesOpts.Requirements": true,
	}

	// Non-struct runtime handle parameters (interfaces/callbacks) that carry no
	// stored strings.
	nonStoredParams := map[string]bool{
		"StoreProviderCredential parameter 3": true,
	}

	derived := map[string]bool{}
	addDerived := func(entry string, fn reflect.Type, start int) {
		for i := start; i < fn.NumIn(); i++ {
			paramKey := fmt.Sprintf("%s parameter %d", entry, i)
			if nonStoredParams[paramKey] {
				continue
			}
			for _, st := range paramStructTypes(t, paramKey, fn.In(i)) {
				derived[entry+"."+st.Name()] = true
			}
		}
	}
	addDerived("NewDocument", reflect.TypeOf(NewDocument), 0)
	docType := reflect.TypeOf((*Document)(nil))
	for _, name := range utf8StringStoringMethods {
		m, ok := docType.MethodByName(name)
		if !ok {
			t.Fatalf("utf8StringStoringMethods lists %q, which is not a *Document method", name)
		}
		addDerived(name, m.Type, 1) // In(0) is the receiver
	}
	covered := maps2Keys(lookupOnly)
	for _, e := range entries {
		covered = append(covered, e.method+"."+reflect.TypeOf(e.base()).Name())
	}
	slices.Sort(covered)
	if got := maps2Keys(derived); !slices.Equal(got, slices.Compact(covered)) {
		t.Fatalf("struct parameters of string-storing entry points %v, classified %v: add an entry for each new one", got, covered)
	}

	seenNonStored, seenClosed := map[string]bool{}, map[string]bool{}
	for _, e := range entries {
		typ := reflect.TypeOf(e.base())
		key := e.method + "." + typ.Name()
		if err := e.call(t, e.base()); err != nil {
			t.Fatalf("%s: baseline call refused: %v", key, err)
		}
		for _, leaf := range specLeaves(t, typ, nil, "", nonStored, seenNonStored) {
			t.Run(key+"/"+leaf.label, func(t *testing.T) {
				root := reflect.New(typ).Elem()
				root.Set(reflect.ValueOf(e.base()))
				injectSpecLeaf(root, leaf, "<SYNMARK\xff>")
				err := e.call(t, root.Interface())
				if err == nil {
					t.Fatal("accepted a value that is not valid UTF-8")
				}
				if e.method != "NewDocument" && closedVocab[leaf.owner] {
					seenClosed[leaf.owner] = true
					return
				}
				if !strings.Contains(err.Error(), "not valid UTF-8") {
					t.Fatalf("error = %q, want it to say the value is not valid UTF-8", err)
				}
				assertNoEcho(t, err, "SYNMARK")
			})
		}
	}
	for _, m := range []struct {
		name       string
		want, seen map[string]bool
	}{{"closedVocab", closedVocab, seenClosed}, {"nonStored", nonStored, seenNonStored}} {
		for k := range m.want {
			if !m.seen[k] {
				t.Errorf("%s entry %s was never visited: remove it or fix its name", m.name, k)
			}
		}
	}
}

func maps2Keys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// TestDocumentSettersAcceptValidNonASCII pins the acceptance half of #894:
// every Document setter with a free-form string (SetRoleOverrides only accepts
// closed vocabularies) and every NewDocument free-form field accepts valid
// non-ASCII UTF-8 (accented Latin, 4-byte runes, genuine U+FFFD, and
// absolute URLs carrying them in the path) and preserves the exact bytes
// across canonicalBytes save and ParseDocument reload (#904).
//
// Fixture coupling: validBaseConfigMap() seeds provider "p" and role "agent";
// nonUTF8BootstrapSpec() seeds provider "p", role "r", and think_tags "<t>"/"</t>".
func TestDocumentSettersAcceptValidNonASCII(t *testing.T) {
	noEnv := DocumentOptions{LookupEnv: func(string) (string, bool) { return "", false }}
	base, err := json.Marshal(validBaseConfigMap())
	if err != nil {
		t.Fatal(err)
	}
	open := func(t *testing.T) *Document {
		t.Helper()
		d, err := ParseDocument(base, Origin{Source: OriginExplicit}, noEnv)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	spec := func(mutate func(*BootstrapSpec)) func(*testing.T) (*Document, error) {
		return func(t *testing.T) (*Document, error) {
			t.Helper()
			s := nonUTF8BootstrapSpec()
			mutate(&s)
			return NewDocument(s, noEnv)
		}
	}
	edit := func(fn func(*Document) error) func(*testing.T) (*Document, error) {
		return func(t *testing.T) (*Document, error) {
			t.Helper()
			d := open(t)
			return d, fn(d)
		}
	}

	values := []struct {
		name string
		val  string
	}{
		{"accented_latin", "unicod\u00e9"},
		{"four_byte_rune", "\U0001F701"},
		{"replacement_char", "\uFFFD"},
	}

	for _, tc := range values {
		t.Run(tc.name, func(t *testing.T) {
			v := tc.val
			urlVal := "http://localhost:1/" + v
			openTag := "<" + v + ">"
			closeTag := "</" + v + ">"
			fbRole := "fb-" + v

			cases := []struct {
				name  string
				run   func(*testing.T) (*Document, error)
				check func(*testing.T, *Config)
			}{
				{
					name: "AddProvider/name",
					run: edit(func(d *Document) error {
						return d.AddProvider(v, ProviderSpec{BaseURL: "http://localhost:2"})
					}),
					check: func(t *testing.T, c *Config) {
						if p, ok := c.Providers[v]; !ok || p.BaseURL != "http://localhost:2" {
							t.Fatalf("provider %q: present=%v base_url=%q", v, ok, p.BaseURL)
						}
					},
				},
				{
					name: "AddProvider/base_url",
					run: edit(func(d *Document) error {
						return d.AddProvider("q", ProviderSpec{BaseURL: urlVal})
					}),
					check: func(t *testing.T, c *Config) {
						if got := c.Providers["q"].BaseURL; got != urlVal {
							t.Fatalf("base_url = %q, want %q", got, urlVal)
						}
					},
				},
				{
					name: "UpdateProvider/base_url",
					run: edit(func(d *Document) error {
						return d.UpdateProvider("p", ProviderSpec{BaseURL: urlVal})
					}),
					check: func(t *testing.T, c *Config) {
						if got := c.Providers["p"].BaseURL; got != urlVal {
							t.Fatalf("base_url = %q, want %q", got, urlVal)
						}
					},
				},
				{
					name: "SetProviderAPIKey",
					run: edit(func(d *Document) error {
						return d.SetProviderAPIKey("p", v)
					}),
					check: func(t *testing.T, c *Config) {
						if got := c.Providers["p"].APIKey; got != v {
							t.Fatalf("api_key = %q, want %q", got, v)
						}
					},
				},
				{
					name: "StoreProviderCredential",
					run: edit(func(d *Document) error {
						return d.StoreProviderCredential("p", v, NewMemoryCredentialStore())
					}),
					check: func(t *testing.T, c *Config) {
						if got := c.Providers["p"].APIKey; got != "" {
							t.Fatalf("api_key = %q, want empty after StoreProviderCredential", got)
						}
					},
				},
				{
					name: "BindUseCase",
					run: edit(func(d *Document) error {
						return d.BindUseCase(v, "agent")
					}),
					check: func(t *testing.T, c *Config) {
						if got := c.Defaults[v]; got != "agent" {
							t.Fatalf("defaults[%q] = %q, want %q", v, got, "agent")
						}
					},
				},
				{
					name: "AddRoleModel",
					run: edit(func(d *Document) error {
						if err := d.AddProvider(v, ProviderSpec{BaseURL: urlVal}); err != nil {
							return err
						}
						if err := d.AddRoleModel(fbRole,
							ModelFacts{Key: provider.ModelKey{Provider: v, Model: "fb-" + v}, Type: "dense"},
							SetRoleModelOpts{ConfirmUnknown: true}); err != nil {
							return err
						}
						desc := v
						fbs := []string{fbRole}
						return d.AddRoleModel(v,
							ModelFacts{Key: provider.ModelKey{Provider: v, Model: v}, Type: "dense", Parameters: v},
							SetRoleModelOpts{
								ConfirmUnknown: true,
								Description:    &desc,
								Fallbacks:      &fbs,
								ThinkTags:      &ThinkTagsConfig{Open: openTag, Close: closeTag},
							})
					}),
					check: func(t *testing.T, c *Config) {
						m, ok := c.Models[v]
						if !ok || m.Provider != v || m.Name != v || m.Parameters != v || m.Description != v ||
							!slices.Equal(m.Fallbacks, []string{fbRole}) ||
							m.ThinkTags == nil || m.ThinkTags.Open != openTag || m.ThinkTags.Close != closeTag {
							t.Fatalf("role %q: present=%v got %+v", v, ok, m)
						}
					},
				},
				{
					name: "SetRoleModel",
					run: edit(func(d *Document) error {
						if err := d.AddRoleModel(fbRole,
							ModelFacts{Key: provider.ModelKey{Provider: "p", Model: "fb-" + v}, Type: "dense"},
							SetRoleModelOpts{ConfirmUnknown: true}); err != nil {
							return err
						}
						desc := v
						fbs := []string{fbRole}
						_, err := d.SetRoleModel("agent",
							ModelFacts{Key: provider.ModelKey{Provider: "p", Model: v}, Type: "dense", Parameters: v},
							SetRoleModelOpts{
								ConfirmUnknown: true,
								Description:    &desc,
								Fallbacks:      &fbs,
								ThinkTags:      &ThinkTagsConfig{Open: openTag, Close: closeTag},
							})
						return err
					}),
					check: func(t *testing.T, c *Config) {
						m := c.Models["agent"]
						if m.Name != v || m.Parameters != v || m.Description != v ||
							!slices.Equal(m.Fallbacks, []string{fbRole}) ||
							m.ThinkTags == nil || m.ThinkTags.Open != openTag || m.ThinkTags.Close != closeTag {
							t.Fatalf("role agent: got %+v", m)
						}
					},
				},
				{
					name: "ForkRoleModel",
					run: edit(func(d *Document) error {
						if err := d.AddRoleModel(fbRole,
							ModelFacts{Key: provider.ModelKey{Provider: "p", Model: "fb-" + v}, Type: "dense"},
							SetRoleModelOpts{ConfirmUnknown: true}); err != nil {
							return err
						}
						desc := v
						fbs := []string{fbRole}
						return d.ForkRoleModel("agent", v,
							ModelFacts{Key: provider.ModelKey{Provider: "p", Model: v}, Type: "dense", Parameters: v},
							ForkRoleModelOpts{
								SetRoleModelOpts: SetRoleModelOpts{
									ConfirmUnknown: true,
									Description:    &desc,
									Fallbacks:      &fbs,
									ThinkTags:      &ThinkTagsConfig{Open: openTag, Close: closeTag},
								},
							})
					}),
					check: func(t *testing.T, c *Config) {
						m, ok := c.Models[v]
						if !ok || m.Name != v || m.Parameters != v || m.Description != v ||
							!slices.Equal(m.Fallbacks, []string{fbRole}) ||
							m.ThinkTags == nil || m.ThinkTags.Open != openTag || m.ThinkTags.Close != closeTag {
							t.Fatalf("forked role %q: present=%v got %+v", v, ok, m)
						}
					},
				},
				{
					name: "NewDocument/provider_name",
					run:  spec(func(s *BootstrapSpec) { s.ProviderName = v }),
					check: func(t *testing.T, c *Config) {
						if _, ok := c.Providers[v]; !ok || c.Models["r"].Provider != v {
							t.Fatalf("provider %q: present=%v model.provider=%q", v, ok, c.Models["r"].Provider)
						}
					},
				},
				{
					name: "NewDocument/base_url",
					run:  spec(func(s *BootstrapSpec) { s.Provider.BaseURL = urlVal }),
					check: func(t *testing.T, c *Config) {
						if got := c.Providers["p"].BaseURL; got != urlVal {
							t.Fatalf("base_url = %q, want %q", got, urlVal)
						}
					},
				},
				{
					name: "NewDocument/role",
					run:  spec(func(s *BootstrapSpec) { s.Role = v }),
					check: func(t *testing.T, c *Config) {
						if _, ok := c.Models[v]; !ok || c.Defaults["agent"] != v {
							t.Fatalf("role %q: present=%v agent=%q", v, ok, c.Defaults["agent"])
						}
					},
				},
				{
					name: "NewDocument/model_name",
					run:  spec(func(s *BootstrapSpec) { s.Model.Name = v }),
					check: func(t *testing.T, c *Config) {
						if got := c.Models["r"].Name; got != v {
							t.Fatalf("model name = %q, want %q", got, v)
						}
					},
				},
				{
					name: "NewDocument/description",
					run:  spec(func(s *BootstrapSpec) { s.Model.Description = v }),
					check: func(t *testing.T, c *Config) {
						if got := c.Models["r"].Description; got != v {
							t.Fatalf("description = %q, want %q", got, v)
						}
					},
				},
				{
					name: "NewDocument/parameters",
					run:  spec(func(s *BootstrapSpec) { s.Model.Parameters = v }),
					check: func(t *testing.T, c *Config) {
						if got := c.Models["r"].Parameters; got != v {
							t.Fatalf("parameters = %q, want %q", got, v)
						}
					},
				},
				{
					name: "NewDocument/think_tags_open",
					run:  spec(func(s *BootstrapSpec) { s.Model.ThinkTags.Open = openTag }),
					check: func(t *testing.T, c *Config) {
						if tt := c.Models["r"].ThinkTags; tt == nil || tt.Open != openTag {
							t.Fatalf("think_tags.open = %+v, want %q", tt, openTag)
						}
					},
				},
				{
					name: "NewDocument/think_tags_close",
					run:  spec(func(s *BootstrapSpec) { s.Model.ThinkTags.Close = closeTag }),
					check: func(t *testing.T, c *Config) {
						if tt := c.Models["r"].ThinkTags; tt == nil || tt.Close != closeTag {
							t.Fatalf("think_tags.close = %+v, want %q", tt, closeTag)
						}
					},
				},
			}

			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					d, err := c.run(t)
					if err != nil {
						t.Fatalf("refused valid non-ASCII input %q: %v", v, err)
					}
					out, err := d.canonicalBytes()
					if err != nil {
						t.Fatalf("canonicalBytes after %q: %v", v, err)
					}
					if !utf8.Valid(out) {
						t.Fatalf("canonicalBytes output is not valid UTF-8 for %q", v)
					}
					re, err := ParseDocument(out, Origin{Source: OriginExplicit}, noEnv)
					if err != nil {
						t.Fatalf("ParseDocument reload after %q: %v", v, err)
					}
					c.check(t, re.Config())
				})
			}
		})
	}
}

// FuzzDocumentSettersUTF8Dichotomy pins the property #894 promises for
// every free-form string a Document setter or NewDocument accepts: either the
// call refuses it, and then an invalid-UTF-8 value is refused as such without
// echoing it, or it is accepted and survives a save and reload byte for
// byte. There is no third outcome where a value is saved rewritten. Where
// the remaining validation rules are simple to state, valid UTF-8 inputs
// satisfying them must be accepted (#904).
func FuzzDocumentSettersUTF8Dichotomy(f *testing.F) {
	for _, s := range []string{"", "ascii", "unicod\u00e9", "\U0001F701", "p\uFFFD", "\x80", "\xff",
		"\xc0\x80", "\xed\xa0\x80", "\xf0\x9f\x9c", "SYNMARK\xff", "a/SYNMARK\xff", "${SYN}\xff",
		"http://u:SYNMARK@localhost:1/\xff"} {
		f.Add(s)
	}
	noEnv := DocumentOptions{LookupEnv: func(string) (string, bool) { return "", false }}
	base, err := json.Marshal(validBaseConfigMap())
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, in string) {
		open := func() *Document {
			d, err := ParseDocument(base, Origin{Source: OriginExplicit}, noEnv)
			if err != nil {
				t.Fatal(err)
			}
			return d
		}
		edit := func(fn func(*Document) error) func() (*Document, error) {
			return func() (*Document, error) {
				d := open()
				return d, fn(d)
			}
		}
		spec := func(mutate func(*BootstrapSpec)) func() (*Document, error) {
			return func() (*Document, error) {
				s := nonUTF8BootstrapSpec()
				mutate(&s)
				return NewDocument(s, noEnv)
			}
		}
		url := "http://localhost:1/" + in
		openTag := "<" + in + ">"
		closeTag := "</" + in + ">"
		roleFacts := ModelFacts{Key: provider.ModelKey{Provider: "p", Model: "m9"}, Type: "dense"}
		roleOpts := SetRoleModelOpts{ConfirmUnknown: true}
		// Fixture coupling: validBaseConfigMap() seeds provider "p" and role
		// "agent" (so AddProvider refuses duplicate "p" and AddRoleModel /
		// ForkRoleModel refuse duplicate "agent"); nonUTF8BootstrapSpec()
		// seeds provider "p", role "r", and think_tags "<t>"/"</t>".
		// base_url probes use mustAccept: false because url.ParseRequestURI
		// plus scheme/host validity is not simple to restate here; valid
		// non-ASCII URLs are pinned in TestDocumentSettersAcceptValidNonASCII.
		probes := []struct {
			label, candidate string
			mustAccept       bool   // when candidate is valid UTF-8, no other rule may refuse it
			refusalSubject   string // non-empty when invalid-UTF-8 refusal carries SubjectRole
			run              func() (*Document, error)
			kept             func(*Config, string) bool
		}{
			{"AddProvider name", in, in != "" && !strings.Contains(in, "/") && in != "p", "", edit(func(d *Document) error {
				return d.AddProvider(in, ProviderSpec{BaseURL: "http://localhost:2"})
			}), func(c *Config, v string) bool { _, ok := c.Providers[v]; return ok }},
			{"AddProvider base_url", in, false /* URL grammar; pinned in unit test */, "", edit(func(d *Document) error {
				return d.AddProvider("q", ProviderSpec{BaseURL: in})
			}), func(c *Config, v string) bool { return c.Providers["q"].BaseURL == v }},
			{"AddProvider base_url path", url, false /* URL grammar; pinned in unit test */, "", edit(func(d *Document) error {
				return d.AddProvider("q", ProviderSpec{BaseURL: url})
			}), func(c *Config, v string) bool { return c.Providers["q"].BaseURL == v }},
			{"UpdateProvider base_url", in, false /* URL grammar; pinned in unit test */, "", edit(func(d *Document) error {
				return d.UpdateProvider("p", ProviderSpec{BaseURL: in})
			}), func(c *Config, v string) bool { return c.Providers["p"].BaseURL == v }},
			{"UpdateProvider base_url path", url, false /* URL grammar; pinned in unit test */, "", edit(func(d *Document) error {
				return d.UpdateProvider("p", ProviderSpec{BaseURL: url})
			}), func(c *Config, v string) bool { return c.Providers["p"].BaseURL == v }},
			{"SetProviderAPIKey", in, in != "" && !strings.Contains(in, "${"), "", edit(func(d *Document) error { return d.SetProviderAPIKey("p", in) }),
				func(c *Config, v string) bool { return c.Providers["p"].APIKey == v }},
			{"BindUseCase", in, in != "", "", edit(func(d *Document) error { return d.BindUseCase(in, "agent") }),
				func(c *Config, v string) bool { return c.Defaults[v] == "agent" }},
			{"AddRoleModel role", in, in != "" && in != "agent", "", edit(func(d *Document) error {
				return d.AddRoleModel(in, roleFacts, roleOpts)
			}), func(c *Config, v string) bool { _, ok := c.Models[v]; return ok }},
			{"AddRoleModel provider", in, in != "" && !strings.Contains(in, "/"), "", edit(func(d *Document) error {
				if utf8.ValidString(in) && in != "" && !strings.Contains(in, "/") && in != "p" {
					if err := d.AddProvider(in, ProviderSpec{BaseURL: "http://localhost:2"}); err != nil {
						return err
					}
				}
				return d.AddRoleModel("x", ModelFacts{Key: provider.ModelKey{Provider: in, Model: "m9"}, Type: "dense"}, roleOpts)
			}), func(c *Config, v string) bool { return c.Models["x"].Provider == v }},
			{"AddRoleModel model name", in, in != "", "", edit(func(d *Document) error {
				return d.AddRoleModel("x", ModelFacts{Key: provider.ModelKey{Provider: "p", Model: in}, Type: "dense"}, roleOpts)
			}), func(c *Config, v string) bool { return c.Models["x"].Name == v }},
			{"AddRoleModel parameters", in, true, "", edit(func(d *Document) error {
				f := roleFacts
				f.Parameters = in
				return d.AddRoleModel("x", f, roleOpts)
			}), func(c *Config, v string) bool { return c.Models["x"].Parameters == v }},
			{"AddRoleModel description", in, true, "x", edit(func(d *Document) error {
				desc := in
				o := roleOpts
				o.Description = &desc
				return d.AddRoleModel("x", roleFacts, o)
			}), func(c *Config, v string) bool { return c.Models["x"].Description == v }},
			{"AddRoleModel fallback", in, in != "" && in != "x", "x", edit(func(d *Document) error {
				if utf8.ValidString(in) && in != "" && in != "agent" && in != "x" {
					if err := d.AddRoleModel(in, ModelFacts{Key: provider.ModelKey{Provider: "p", Model: "m8"}, Type: "dense"}, roleOpts); err != nil {
						return err
					}
				}
				fbs := []string{in}
				o := roleOpts
				o.Fallbacks = &fbs
				return d.AddRoleModel("x", roleFacts, o)
			}), func(c *Config, v string) bool { return slices.Equal(c.Models["x"].Fallbacks, []string{v}) }},
			{"AddRoleModel think_tags open", openTag, openTag != "</t>", "x", edit(func(d *Document) error {
				o := roleOpts
				o.ThinkTags = &ThinkTagsConfig{Open: openTag, Close: "</t>"}
				return d.AddRoleModel("x", roleFacts, o)
			}), func(c *Config, v string) bool {
				return c.Models["x"].ThinkTags != nil && c.Models["x"].ThinkTags.Open == v
			}},
			{"AddRoleModel think_tags close", closeTag, true, "x", edit(func(d *Document) error {
				o := roleOpts
				o.ThinkTags = &ThinkTagsConfig{Open: "<t>", Close: closeTag}
				return d.AddRoleModel("x", roleFacts, o)
			}), func(c *Config, v string) bool {
				return c.Models["x"].ThinkTags != nil && c.Models["x"].ThinkTags.Close == v
			}},
			{"SetRoleModel model name", in, in != "", "", edit(func(d *Document) error {
				_, err := d.SetRoleModel("agent", ModelFacts{Key: provider.ModelKey{Provider: "p", Model: in}, Type: "dense"}, roleOpts)
				return err
			}), func(c *Config, v string) bool { return c.Models["agent"].Name == v }},
			{"SetRoleModel parameters", in, true, "", edit(func(d *Document) error {
				f := roleFacts
				f.Parameters = in
				_, err := d.SetRoleModel("agent", f, roleOpts)
				return err
			}), func(c *Config, v string) bool { return c.Models["agent"].Parameters == v }},
			{"SetRoleModel description", in, true, "agent", edit(func(d *Document) error {
				desc := in
				o := roleOpts
				o.Description = &desc
				_, err := d.SetRoleModel("agent", roleFacts, o)
				return err
			}), func(c *Config, v string) bool { return c.Models["agent"].Description == v }},
			{"SetRoleModel fallback", in, in != "" && in != "agent", "agent", edit(func(d *Document) error {
				if utf8.ValidString(in) && in != "" && in != "agent" {
					if err := d.AddRoleModel(in, ModelFacts{Key: provider.ModelKey{Provider: "p", Model: "m8"}, Type: "dense"}, roleOpts); err != nil {
						return err
					}
				}
				fbs := []string{in}
				o := roleOpts
				o.Fallbacks = &fbs
				_, err := d.SetRoleModel("agent", roleFacts, o)
				return err
			}), func(c *Config, v string) bool { return slices.Equal(c.Models["agent"].Fallbacks, []string{v}) }},
			{"SetRoleModel think_tags open", openTag, openTag != "</t>", "agent", edit(func(d *Document) error {
				o := roleOpts
				o.ThinkTags = &ThinkTagsConfig{Open: openTag, Close: "</t>"}
				_, err := d.SetRoleModel("agent", roleFacts, o)
				return err
			}), func(c *Config, v string) bool {
				return c.Models["agent"].ThinkTags != nil && c.Models["agent"].ThinkTags.Open == v
			}},
			{"SetRoleModel think_tags close", closeTag, true, "agent", edit(func(d *Document) error {
				o := roleOpts
				o.ThinkTags = &ThinkTagsConfig{Open: "<t>", Close: closeTag}
				_, err := d.SetRoleModel("agent", roleFacts, o)
				return err
			}), func(c *Config, v string) bool {
				return c.Models["agent"].ThinkTags != nil && c.Models["agent"].ThinkTags.Close == v
			}},
			{"ForkRoleModel role", in, in != "" && in != "agent", "", edit(func(d *Document) error {
				return d.ForkRoleModel("agent", in, roleFacts, ForkRoleModelOpts{SetRoleModelOpts: roleOpts})
			}), func(c *Config, v string) bool { _, ok := c.Models[v]; return ok }},
			{"ForkRoleModel model name", in, in != "", "", edit(func(d *Document) error {
				return d.ForkRoleModel("agent", "agent-x", ModelFacts{Key: provider.ModelKey{Provider: "p", Model: in}, Type: "dense"},
					ForkRoleModelOpts{SetRoleModelOpts: roleOpts})
			}), func(c *Config, v string) bool { return c.Models["agent-x"].Name == v }},
			{"ForkRoleModel parameters", in, true, "", edit(func(d *Document) error {
				f := roleFacts
				f.Parameters = in
				return d.ForkRoleModel("agent", "agent-x", f, ForkRoleModelOpts{SetRoleModelOpts: roleOpts})
			}), func(c *Config, v string) bool { return c.Models["agent-x"].Parameters == v }},
			{"ForkRoleModel description", in, true, "agent-x", edit(func(d *Document) error {
				desc := in
				o := roleOpts
				o.Description = &desc
				return d.ForkRoleModel("agent", "agent-x", roleFacts, ForkRoleModelOpts{SetRoleModelOpts: o})
			}), func(c *Config, v string) bool { return c.Models["agent-x"].Description == v }},
			{"ForkRoleModel fallback", in, in != "" && in != "agent-x", "agent-x", edit(func(d *Document) error {
				if utf8.ValidString(in) && in != "" && in != "agent" && in != "agent-x" {
					if err := d.AddRoleModel(in, ModelFacts{Key: provider.ModelKey{Provider: "p", Model: "m8"}, Type: "dense"}, roleOpts); err != nil {
						return err
					}
				}
				fbs := []string{in}
				o := roleOpts
				o.Fallbacks = &fbs
				return d.ForkRoleModel("agent", "agent-x", roleFacts, ForkRoleModelOpts{SetRoleModelOpts: o})
			}), func(c *Config, v string) bool { return slices.Equal(c.Models["agent-x"].Fallbacks, []string{v}) }},
			{"ForkRoleModel think_tags open", openTag, openTag != "</t>", "agent-x", edit(func(d *Document) error {
				o := roleOpts
				o.ThinkTags = &ThinkTagsConfig{Open: openTag, Close: "</t>"}
				return d.ForkRoleModel("agent", "agent-x", roleFacts, ForkRoleModelOpts{SetRoleModelOpts: o})
			}), func(c *Config, v string) bool {
				return c.Models["agent-x"].ThinkTags != nil && c.Models["agent-x"].ThinkTags.Open == v
			}},
			{"ForkRoleModel think_tags close", closeTag, true, "agent-x", edit(func(d *Document) error {
				o := roleOpts
				o.ThinkTags = &ThinkTagsConfig{Open: "<t>", Close: closeTag}
				return d.ForkRoleModel("agent", "agent-x", roleFacts, ForkRoleModelOpts{SetRoleModelOpts: o})
			}), func(c *Config, v string) bool {
				return c.Models["agent-x"].ThinkTags != nil && c.Models["agent-x"].ThinkTags.Close == v
			}},
			{"NewDocument provider name", in, in != "" && !strings.Contains(in, "/"), "", spec(func(s *BootstrapSpec) { s.ProviderName = in }),
				func(c *Config, v string) bool { _, ok := c.Providers[v]; return ok }},
			{"NewDocument base_url", in, false /* URL grammar; pinned in unit test */, "", spec(func(s *BootstrapSpec) { s.Provider.BaseURL = in }),
				func(c *Config, v string) bool { return c.Providers["p"].BaseURL == v }},
			{"NewDocument base_url path", url, false /* URL grammar; pinned in unit test */, "", spec(func(s *BootstrapSpec) { s.Provider.BaseURL = url }),
				func(c *Config, v string) bool { return c.Providers["p"].BaseURL == v }},
			{"NewDocument role", in, in != "", "", spec(func(s *BootstrapSpec) { s.Role = in }),
				func(c *Config, v string) bool { _, ok := c.Models[v]; return ok && c.Defaults["agent"] == v }},
			{"NewDocument model name", in, in != "", "", spec(func(s *BootstrapSpec) { s.Model.Name = in }),
				func(c *Config, v string) bool { return c.Models["r"].Name == v }},
			{"NewDocument description", in, true, "", spec(func(s *BootstrapSpec) { s.Model.Description = in }),
				func(c *Config, v string) bool { return c.Models["r"].Description == v }},
			{"NewDocument parameters", in, true, "", spec(func(s *BootstrapSpec) { s.Model.Parameters = in }),
				func(c *Config, v string) bool { return c.Models["r"].Parameters == v }},
			{"NewDocument think_tags open", openTag, openTag != "</t>", "", spec(func(s *BootstrapSpec) { s.Model.ThinkTags.Open = openTag }),
				func(c *Config, v string) bool { return c.Models["r"].ThinkTags.Open == v }},
			{"NewDocument think_tags close", closeTag, true, "", spec(func(s *BootstrapSpec) { s.Model.ThinkTags.Close = closeTag }),
				func(c *Config, v string) bool { return c.Models["r"].ThinkTags.Close == v }},
		}
		for _, p := range probes {
			d, err := p.run()
			if !utf8.ValidString(p.candidate) {
				if err == nil {
					t.Fatalf("%s: accepted %q, which is not valid UTF-8", p.label, p.candidate)
				}
				wantKind := SubjectNone
				if p.refusalSubject != "" {
					wantKind = SubjectRole
				}
				if dg, ok := DiagnosticOf(err); !ok || dg.SubjectKind != wantKind || dg.Subject != p.refusalSubject {
					t.Fatalf("%s: refusal diagnostic %+v, want {%v %q}", p.label, dg, wantKind, p.refusalSubject)
				}
				if !strings.Contains(err.Error(), "not valid UTF-8") {
					t.Fatalf("%s: error = %q, want it to say the value is not valid UTF-8", p.label, err)
				}
				if strings.Contains(p.candidate, "SYNMARK") {
					assertNoEcho(t, err, "SYNMARK")
				}
				continue
			}
			if err != nil {
				if p.mustAccept {
					t.Fatalf("%s: refused valid UTF-8 %q: %v", p.label, p.candidate, err)
				}
				continue // refused for another reason: allowed
			}
			out, err := d.canonicalBytes()
			if err != nil {
				t.Fatalf("%s: render after accepting %q: %v", p.label, p.candidate, err)
			}
			re, err := ParseDocument(out, Origin{Source: OriginExplicit}, noEnv)
			if err != nil {
				t.Fatalf("%s: reload after accepting %q: %v", p.label, p.candidate, err)
			}
			if !p.kept(re.Config(), p.candidate) {
				t.Fatalf("%s: %q did not survive save and reload byte for byte", p.label, p.candidate)
			}
		}
	})
}
