package config

import (
	"encoding/json"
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
		"SetProviderAPIKey", "SetRoleModel", "SetRoleOverrides", "UpdateProvider"}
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

// Every string a mutator or NewDocument accepts inside a struct argument is
// refused when it is not valid UTF-8. The struct set comes from the method
// signatures, and every field is classified by kind, so a new options
// struct or field fails here until it is covered (#894).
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
	// Fields read for evaluation only, never stored.
	nonStored := map[string]bool{"SetRoleModelOpts.Requirements": true, "SetRoleOverridesOpts.Requirements": true}

	derived := map[string]bool{"NewDocument." + reflect.TypeOf(NewDocument).In(0).Name(): true}
	docType := reflect.TypeOf((*Document)(nil))
	for _, name := range utf8StringStoringMethods {
		m, _ := docType.MethodByName(name)
		for i := 1; i < m.Type.NumIn(); i++ { // In(0) is the receiver
			if in := m.Type.In(i); in.Kind() == reflect.Struct {
				derived[name+"."+in.Name()] = true
			}
		}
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

// FuzzDocumentSettersUTF8Dichotomy pins the property #894 promises for
// every free-form string a setter or NewDocument accepts: either the call
// refuses it, and then an invalid-UTF-8 value is refused as such without
// echoing it, or it is accepted and survives a save and reload byte for
// byte. There is no third outcome where a value is saved rewritten.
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
		probes := []struct {
			label, candidate string
			run              func() (*Document, error)
			kept             func(*Config, string) bool
		}{
			{"AddProvider name", in, edit(func(d *Document) error {
				return d.AddProvider(in, ProviderSpec{BaseURL: "http://localhost:2"})
			}), func(c *Config, v string) bool { _, ok := c.Providers[v]; return ok }},
			{"AddProvider base_url", in, edit(func(d *Document) error {
				return d.AddProvider("q", ProviderSpec{BaseURL: in})
			}), func(c *Config, v string) bool { return c.Providers["q"].BaseURL == v }},
			{"AddProvider base_url path", url, edit(func(d *Document) error {
				return d.AddProvider("q", ProviderSpec{BaseURL: url})
			}), func(c *Config, v string) bool { return c.Providers["q"].BaseURL == v }},
			{"UpdateProvider base_url", in, edit(func(d *Document) error {
				return d.UpdateProvider("p", ProviderSpec{BaseURL: in})
			}), func(c *Config, v string) bool { return c.Providers["p"].BaseURL == v }},
			{"UpdateProvider base_url path", url, edit(func(d *Document) error {
				return d.UpdateProvider("p", ProviderSpec{BaseURL: url})
			}), func(c *Config, v string) bool { return c.Providers["p"].BaseURL == v }},
			{"SetProviderAPIKey", in, edit(func(d *Document) error { return d.SetProviderAPIKey("p", in) }),
				func(c *Config, v string) bool { return c.Providers["p"].APIKey == v }},
			{"BindUseCase", in, edit(func(d *Document) error { return d.BindUseCase(in, "agent") }),
				func(c *Config, v string) bool { return c.Defaults[v] == "agent" }},
			{"NewDocument provider name", in, spec(func(s *BootstrapSpec) { s.ProviderName = in }),
				func(c *Config, v string) bool { _, ok := c.Providers[v]; return ok }},
			{"NewDocument base_url", in, spec(func(s *BootstrapSpec) { s.Provider.BaseURL = in }),
				func(c *Config, v string) bool { return c.Providers["p"].BaseURL == v }},
			{"NewDocument base_url path", url, spec(func(s *BootstrapSpec) { s.Provider.BaseURL = url }),
				func(c *Config, v string) bool { return c.Providers["p"].BaseURL == v }},
			{"NewDocument role", in, spec(func(s *BootstrapSpec) { s.Role = in }),
				func(c *Config, v string) bool { _, ok := c.Models[v]; return ok && c.Defaults["agent"] == v }},
			{"NewDocument model name", in, spec(func(s *BootstrapSpec) { s.Model.Name = in }),
				func(c *Config, v string) bool { return c.Models["r"].Name == v }},
			{"NewDocument description", in, spec(func(s *BootstrapSpec) { s.Model.Description = in }),
				func(c *Config, v string) bool { return c.Models["r"].Description == v }},
			{"NewDocument parameters", in, spec(func(s *BootstrapSpec) { s.Model.Parameters = in }),
				func(c *Config, v string) bool { return c.Models["r"].Parameters == v }},
			{"NewDocument think_tags open", "<" + in + ">", spec(func(s *BootstrapSpec) { s.Model.ThinkTags.Open = "<" + in + ">" }),
				func(c *Config, v string) bool { return c.Models["r"].ThinkTags.Open == v }},
			{"NewDocument think_tags close", "</" + in + ">", spec(func(s *BootstrapSpec) { s.Model.ThinkTags.Close = "</" + in + ">" }),
				func(c *Config, v string) bool { return c.Models["r"].ThinkTags.Close == v }},
		}
		for _, p := range probes {
			d, err := p.run()
			if !utf8.ValidString(p.candidate) {
				if err == nil {
					t.Fatalf("%s: accepted %q, which is not valid UTF-8", p.label, p.candidate)
				}
				if dg, ok := DiagnosticOf(err); !ok || dg.SubjectKind != SubjectNone || dg.Subject != "" {
					t.Fatalf("%s: refusal diagnostic %+v, want no subject", p.label, dg)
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
